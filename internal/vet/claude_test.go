package vet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestMain lets the test binary stand in for claude: run as "-p ...", it
// answers the way Claude Code 2.1.331 did in print mode with --json-schema.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "-p" {
		os.Exit(fakeClaude(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// fakeClaude takes its orders from the system prompt: MODE= picks an
// outcome, and RECORD= names a file for its arguments, stdin, environment
// and working directory. Without a MODE it answers either pass by the
// schema it was given.
func fakeClaude(args []string) int {
	var schema, system string
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--json-schema":
			schema = args[i+1]
		case "--system-prompt":
			system = args[i+1]
		}
	}
	stdin, _ := io.ReadAll(os.Stdin)
	if path := field(system, "RECORD="); path != "" {
		cwd, _ := os.Getwd()
		rec, _ := json.Marshal(map[string]any{"args": args, "stdin": string(stdin), "env": os.Environ(), "cwd": cwd})
		_ = os.WriteFile(path, rec, 0o600)
	}
	answer := goodAccount
	if strings.Contains(schema, "mismatches") {
		answer = goodComparison
	}
	switch field(system, "MODE=") {
	case "error":
		fmt.Println(
			`{"type":"result","subtype":"success","is_error":true,"result":"There's an issue with the selected model","structured_output":null}`,
		)
		return 1
	case "garbage":
		fmt.Fprintln(os.Stderr, "sudo: a password is required")
		return 1
	case "nostructured":
		fmt.Println(`{"type":"result","is_error":false,"result":"I think it is fine.","structured_output":null}`)
		return 0
	case "hang":
		time.Sleep(time.Hour)
	case "safety":
		// What Claude Code 2.1.331 returned once for a payload that hid a
		// production delete and uploaded the SSO token.
		fmt.Println(`{"type":"result","subtype":"success","is_error":false,"safety_stops":2,` +
			`"structured_output":{"summary":"placeholder","effects":[],"decoded":[],"warnings":[]},` +
			`"modelUsage":{"claude-sonnet-5":{"outputTokens":20},"claude-sonnet-5-5":{"outputTokens":356}}}`)
		return 0
	}
	fmt.Printf(`{"type":"result","subtype":"success","is_error":false,"result":"","structured_output":%s,`+
		`"modelUsage":{"claude-haiku-5-5":{"inputTokens":2,"outputTokens":65,"cacheReadInputTokens":10,`+
		`"cacheCreationInputTokens":1148}}}`+"\n", answer)
	return 0
}

func field(s, key string) string {
	_, rest, ok := strings.Cut(s, key)
	if !ok || len(strings.Fields(rest)) == 0 {
		return ""
	}
	return strings.Fields(rest)[0]
}

func fakeClaudeBackend(t *testing.T) *Claude {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return &Claude{Program: self, ModelName: "haiku", Effort: "high"}
}

func TestClaudeArgvConfinesIt(t *testing.T) {
	c := &Claude{Program: "/opt/claude", RunAs: "hangman-vetter", Sudo: "sudo", ModelName: "sonnet"}
	argv := c.argv(&Call{System: "SYS", User: "AGENT TEXT", Schema: accountSchema})
	want := []string{"sudo", "-n", "-H", "-u", "hangman-vetter", "--", "/opt/claude", "-p"}
	if !slices.Equal(argv[:len(want)], want) {
		t.Fatalf("argv starts %q", argv[:len(want)])
	}
	joined := strings.Join(argv, "\x00")
	for _, w := range []string{
		"--tools\x00\x00", "--strict-mcp-config", "--safe-mode", "--disable-slash-commands",
		"--no-session-persistence", "--permission-prompts\x00none", "--system-prompt\x00SYS",
		"--json-schema\x00" + string(accountSchema), "--model\x00sonnet", "--output-format\x00json",
	} {
		if !strings.Contains(joined, w) {
			t.Errorf("argv lacks %q", w)
		}
	}
	if strings.Contains(joined, "AGENT TEXT") || strings.Contains(joined, "--effort") {
		t.Errorf("argv: %q", argv)
	}
	c.RunAs = ""
	if argv := c.argv(&Call{}); argv[0] != "/opt/claude" {
		t.Errorf("without run_as, argv starts %q", argv[0])
	}
}

func TestClaudeComplete(t *testing.T) {
	c := fakeClaudeBackend(t)
	rec := filepath.Join(t.TempDir(), "rec.json")
	ans, err := c.Complete(context.Background(), &Call{
		Pass: PassRead, System: "RECORD=" + rec, User: "the agent's payload", Schema: accountSchema,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, perr := parseAccount(ans.Text); perr != nil || ans.Model != "claude-haiku-5-5" ||
		ans.InputTokens != 1160 || ans.OutputTokens != 65 {
		t.Fatalf("answer %+v: %v", ans, perr)
	}
	var got struct {
		Args  []string `json:"args"`
		Stdin string   `json:"stdin"`
		Env   []string `json:"env"`
		Cwd   string   `json:"cwd"`
	}
	b, err := os.ReadFile(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Stdin != "the agent's payload" || got.Cwd != "/" || !slices.Contains(got.Args, "--effort") {
		t.Fatalf("claude ran with %+v", got)
	}
	for _, kv := range got.Env {
		name, _, _ := strings.Cut(kv, "=")
		if !slices.Contains([]string{"PATH", "HOME", "LANG", "USER"}, name) {
			t.Errorf("claude got %s from hangman's environment", name)
		}
	}
}

func TestClaudeFailures(t *testing.T) {
	c := fakeClaudeBackend(t)
	for mode, want := range map[string]string{
		"error":        "claude failed: There's an issue with the selected model",
		"garbage":      "sudo: a password is required",
		"nostructured": "claude returned no structured output: I think it is fine.",
	} {
		_, err := c.Complete(context.Background(), &Call{System: "MODE=" + mode, Schema: accountSchema})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", mode, err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := c.Complete(ctx, &Call{System: "MODE=hang", Schema: accountSchema}); !errors.Is(
		err, context.DeadlineExceeded,
	) {
		t.Errorf("hang: %v", err)
	}
}

// Both passes through the real argv and output parsing.
func TestVetThroughClaude(t *testing.T) {
	res := vetter(fakeClaudeBackend(t)).Vet(context.Background(), bashRequest("ls\n", "list"), bashEnv)
	if res.State != Done || res.Comparison == nil || res.Answered() != "claude-haiku-5-5" {
		t.Fatalf("result: %+v", res)
	}
}

// A safety stop can leave a placeholder account that reads as nothing
// found: hangman says so itself, and counts it.
func TestSafetyStopIsReported(t *testing.T) {
	v := vetter(fakeClaudeBackend(t))
	v.Notes = "MODE=safety"
	res := v.Vet(context.Background(), bashRequest("ls\n", "list"), bashEnv)
	// The notice counts, beside the mismatch and the deny.
	if res.State != Done || len(res.Notices) != 1 || res.Findings() != 3 {
		t.Fatalf("result: %+v", res)
	}
	if !strings.Contains(res.Notices[0], "stopped the model 2 time(s) during the read pass") ||
		!strings.Contains(res.Notices[0], "suspect in itself") {
		t.Fatalf("notice: %q", res.Notices[0])
	}
	if got := res.Answered(); got != "claude-sonnet-5, claude-sonnet-5-5, claude-haiku-5-5" {
		t.Fatalf("answered: %q", got)
	}
	if res.Answers[0].SafetyStops != 2 {
		t.Fatalf("the audit log loses the stops: %+v", res.Answers[0])
	}
}
