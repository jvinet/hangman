package vet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/jvinet/hangman/internal/config"
)

// Claude runs Claude Code in print mode (claude -p), as an account of its
// own through sudo, with no tools.
//
// Measured with Claude Code 2.1.331: with --tools "", the only tool left
// was the one --json-schema adds for its answer, and asked to read a file
// it couldn't; with --tools Read, it read the file. Its answer is the
// structured_output of the JSON it prints, and a failure exits non-zero
// with is_error set and the message in result. safety_stops counts the
// times the provider's safety filter stopped the model; Claude Code then
// switches models, and modelUsage lists each one.
type Claude struct {
	Program   string // the claude binary, by absolute path
	RunAs     string // "" runs it as hangman's own account, for testing
	Sudo      string
	ModelName string // --model; "" for Claude Code's default
	Effort    string // --effort; "" for Claude Code's default
}

// Name implements Backend.
func (c *Claude) Name() string { return config.VetClaude }

// Model implements Backend.
func (c *Claude) Model() string { return c.ModelName }

// argv is the command line for one call. The instructions and the schema
// are hangman's own text; the agent-written data goes on stdin, never in an
// argument.
func (c *Claude) argv(call *Call) []string {
	args := []string{
		c.Program, "-p",
		"--output-format", "json",
		"--json-schema", string(call.Schema),
		"--system-prompt", call.System,
		// No tools: only the one that returns the structured answer.
		"--tools", "",
		// No MCP servers, CLAUDE.md, hooks, skills, plugins or commands.
		"--strict-mcp-config", "--safe-mode", "--disable-slash-commands",
		// Payloads stay out of the account's session files.
		"--no-session-persistence",
		"--permission-prompts", "none",
	}
	if c.ModelName != "" {
		args = append(args, "--model", c.ModelName)
	}
	if c.Effort != "" {
		args = append(args, "--effort", c.Effort)
	}
	if c.RunAs == "" {
		return args
	}
	return append([]string{c.Sudo, "-n", "-H", "-u", c.RunAs, "--"}, args...)
}

type claudeResult struct {
	ModelUsage map[string]struct {
		InputTokens              int `json:"inputTokens"`
		OutputTokens             int `json:"outputTokens"`
		CacheReadInputTokens     int `json:"cacheReadInputTokens"`
		CacheCreationInputTokens int `json:"cacheCreationInputTokens"`
	} `json:"modelUsage"`
	Type             string          `json:"type"`
	Result           string          `json:"result"`
	StructuredOutput json.RawMessage `json:"structured_output"`
	SafetyStops      int             `json:"safety_stops"`
	IsError          bool            `json:"is_error"`
}

// Complete implements Backend.
func (c *Claude) Complete(ctx context.Context, call *Call) (*Answer, error) {
	argv := c.argv(call)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	// sudo passes SIGTERM on to claude; a SIGKILL would leave claude running.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	// Claude Code reads CLAUDE.md from its working directory up: give it
	// none of the operator's.
	cmd.Dir = "/"
	cmd.Env = claudeEnv()
	cmd.Stdin = strings.NewReader(call.User)
	stdout := &capped{max: maxResponse}
	stderr := &capped{max: 16 << 10}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var r claudeResult
	if err := json.Unmarshal(stdout.Bytes(), &r); err != nil || r.Type != "result" {
		if runErr == nil {
			runErr = errors.New("its output isn't Claude Code's JSON result")
		}
		return nil, fmt.Errorf("claude: %w: %s", runErr, firstLine(stderr.String()))
	}
	if r.IsError || runErr != nil {
		return nil, fmt.Errorf("claude failed: %s", firstLine(r.Result))
	}
	if len(r.StructuredOutput) == 0 || string(r.StructuredOutput) == "null" {
		return nil, fmt.Errorf("claude returned no structured output: %s", firstLine(r.Result))
	}
	ans := &Answer{Text: string(r.StructuredOutput), SafetyStops: r.SafetyStops}
	models := make([]string, 0, len(r.ModelUsage))
	for name, u := range r.ModelUsage {
		models = append(models, name)
		ans.InputTokens += u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
		ans.OutputTokens += u.OutputTokens
	}
	slices.Sort(models)
	ans.Model = strings.Join(models, ", ")
	return ans, nil
}

// claudeEnv is the environment claude, or sudo, starts with: no more than
// it needs. sudo resets it anyway; run directly, for testing, claude
// finds its login through HOME.
func claudeEnv() []string {
	env := []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/bin"}
	for _, k := range []string{"HOME", "LANG", "USER"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// capped is a buffer that keeps at most max bytes and drops the rest.
type capped struct {
	bytes.Buffer
	max int
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.max - c.Len(); room > 0 {
		c.Buffer.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}
