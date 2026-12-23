package client

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/jvinet/hangman/internal/protocol"
)

// DefaultWait is under the 2-minute default timeout of Claude Code's bash
// tool, so the agent gets an answer within one tool call, even from a
// harness that stops a command at its timeout. HANGMAN_WAIT replaces it,
// for a harness whose bash tool has no timeout, or moves a command that
// reaches it to the background, as Claude Code 2.1.331 does.
const DefaultWait = 90 * time.Second

// envWait returns the default for --wait: HANGMAN_WAIT, or DefaultWait.
func envWait() (time.Duration, error) {
	v := os.Getenv("HANGMAN_WAIT")
	if v == "" {
		return DefaultWait, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		return DefaultWait, fmt.Errorf("HANGMAN_WAIT=%q is not a duration such as 90s or 15m", v)
	}
	return d, nil
}

// defaultWait is envWait without its error, which Run and Wait report
// before their flags are parsed.
func defaultWait() time.Duration {
	d, _ := envWait() //nolint:errcheck // reported by the command
	return d
}

// IO is where a command reads and writes.
type IO struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

func (o IO) say(format string, args ...any) {
	write(o.Stderr, "hangman: "+fmt.Sprintf(format, args...)+"\n")
}

// write prints to the agent's terminal. A write that fails has nowhere to be
// reported, so it is dropped.
func write(w io.Writer, s string) {
	_, _ = io.WriteString(w, s) //nolint:errcheck // nowhere to report it
}

type auxFlag []string

func (a *auxFlag) String() string     { return strings.Join(*a, ",") }
func (a *auxFlag) Set(v string) error { *a = append(*a, v); return nil }

type runOpts struct {
	description string
	bash        string
	python      string
	aux         auxFlag
	timeout     time.Duration
	wait        time.Duration
	json        bool
}

// define declares hangman run's flags. runHelp explains each one.
func (opts *runOpts) define(fs *flag.FlagSet) {
	fs.StringVar(&opts.description, "d", "", "what the command is for (required)")
	fs.StringVar(&opts.description, "description", "", "same as -d")
	fs.Var(&opts.aux, "aux", "a file to send along, written into the request's directory (repeatable)")
	fs.DurationVar(&opts.timeout, "timeout", 0, "how long the command may run (default: the broker's)")
	fs.DurationVar(&opts.wait, "wait", defaultWait(), "how long to wait for the result before exiting 75")
	fs.StringVar(&opts.bash, "bash", "", "run this bash script (- for stdin)")
	fs.StringVar(&opts.python, "python", "", "run this python script (- for stdin)")
	fs.BoolVar(&opts.json, "json", false, "print the whole response as JSON")
}

// Run is `hangman run`.
func Run(args []string, o IO) int {
	if _, err := envWait(); err != nil {
		o.say("refused: %v", err)
		return ExitUsage
	}
	var opts runOpts
	fs := newFlagSet("run", o)
	opts.define(fs)
	if err := fs.Parse(args); err != nil {
		return helpOrUsage(err, &runHelp, o)
	}
	req, err := buildRequest(&opts, fs.Args(), o.Stdin)
	if err != nil {
		o.say("refused: %v", err)
		return ExitUsage
	}
	c, err := FromEnv()
	if err != nil {
		o.say("%v", err)
		return ExitUsage
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	stopWhenUnread(o, stop)
	// The guard starts before the submit, so no request of this client's
	// goes unguarded, and stands down only on a return: a client that
	// panics leaves the request to it, as one killed does.
	g := startGuard(c, req.ID, o)
	code := submitAndWait(ctx, c, &req, &opts, o, g)
	g.done()
	return code
}

func buildRequest(opts *runOpts, argv []string, stdin io.Reader) (protocol.Request, error) {
	req := protocol.Request{ID: protocol.NewID(), Description: opts.description, Session: session()}
	modes := 0
	for _, set := range []bool{len(argv) > 0, opts.bash != "", opts.python != ""} {
		if set {
			modes++
		}
	}
	if modes != 1 {
		return req, errors.New("give exactly one of: -- CMD [ARG]..., --bash FILE, --python FILE")
	}
	switch {
	case len(argv) > 0:
		req.Kind, req.Argv = protocol.KindExec, argv
	case opts.bash != "":
		req.Kind = protocol.KindBash
	default:
		req.Kind = protocol.KindPython
	}
	if src := opts.bash + opts.python; src != "" {
		script, err := readSource(src, stdin)
		if err != nil {
			return req, err
		}
		req.Script = script
	}
	for _, path := range opts.aux {
		body, err := os.ReadFile(path) //nolint:gosec // the agent names its own files
		if err != nil {
			return req, err
		}
		req.AuxFiles = append(req.AuxFiles, protocol.AuxFile{Name: filepath.Base(path), Body: string(body)})
	}
	if opts.timeout > 0 {
		req.TimeoutSec = int((opts.timeout + time.Second - 1) / time.Second)
	}
	err := req.Validate()
	return req, err
}

func readSource(src string, stdin io.Reader) (string, error) {
	if src == "-" {
		b, err := io.ReadAll(stdin)
		return string(b), err
	}
	b, err := os.ReadFile(src) //nolint:gosec // the agent names its own script
	return string(b), err
}

// harnesses are the session ids agent harnesses export to their bash
// tools, in the order they are tried.
var harnesses = []struct{ env, name string }{
	{"CLAUDE_CODE_SESSION_ID", "claude-code"},
	{"PI_SESSION_ID", "pi"},
	{"OPENCODE_SESSION_ID", "opencode"},
}

// session describes where the request came from, for display only.
func session() *protocol.Session {
	s := &protocol.Session{Harness: os.Getenv("HANGMAN_HARNESS"), ID: os.Getenv("HANGMAN_SESSION")}
	for _, h := range harnesses {
		id := os.Getenv(h.env)
		if id == "" {
			continue
		}
		if s.ID == "" {
			s.ID = id
		}
		if s.Harness == "" {
			s.Harness = h.name
		}
		break
	}
	s.Name = os.Getenv("HANGMAN_SESSION_NAME")
	if s.Name == "" {
		if wd, err := os.Getwd(); err == nil {
			s.Name = filepath.Base(wd)
		}
	}
	return s
}

func submitAndWait(ctx context.Context, c *Client, req *protocol.Request, opts *runOpts, o IO, g *guard) int {
	body, err := json.Marshal(req)
	if err != nil {
		o.say("failed: %v", err)
		return ExitFailed
	}
	resp, err := submit(ctx, c, body)
	if err != nil && ctx.Err() != nil {
		// The broker may have the request, or get it yet. The guard tries
		// again when the broker doesn't know it.
		g.abandon()
		if g == nil {
			o.say("canceled: interrupted; if the broker has request %s, it stays pending; run: hangman cancel %s",
				req.ID, req.ID)
			return ExitPending
		}
		o.say("canceled: interrupted; request %s is withdrawn if the broker has it", req.ID)
		return ExitPending
	}
	if code, done := submitError(err, &resp, o); done {
		return code
	}
	if resp.Status == protocol.StatusRefused {
		return finish(&resp, opts.wait, opts.json, o)
	}
	o.say("submitted %s (request %s); waiting for the operator's approval", resp.Code, resp.ID)
	n := newNotifier(c.notify, resp.ID, g)
	n.observe(&resp)
	return follow(ctx, c, resp, opts.wait, opts.json, o, n)
}

// submit posts the request, retrying network errors with the same id: the
// broker returns the existing request for a repeated id.
func submit(ctx context.Context, c *Client, body []byte) (protocol.Response, error) {
	var resp protocol.Response
	var err error
	for attempt := range 3 {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return resp, err
			case <-time.After(time.Duration(attempt) * time.Second):
			}
		}
		resp, err = c.Submit(ctx, body)
		if !errors.Is(err, errUnreachable) {
			return resp, err
		}
	}
	return resp, err
}

func submitError(err error, resp *protocol.Response, o IO) (int, bool) {
	if err == nil {
		return 0, false
	}
	var he *HTTPError
	switch {
	case errors.As(err, &he) && resp.Status == protocol.StatusRefused:
		return 0, false
	case errors.As(err, &he) && he.Status == 403:
		o.say("unreachable: %s", he.Message)
		return ExitUnreachable, true
	case errors.As(err, &he) && he.Status < 500:
		o.say("refused: %s", he.Message)
		return ExitUsage, true
	case errors.As(err, &he):
		o.say("failed: %s", he.Message)
		return ExitFailed, true
	}
	o.say("unreachable: %v", err)
	return ExitUnreachable, true
}
