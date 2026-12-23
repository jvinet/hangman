package client

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jvinet/hangman/internal/protocol"
)

func intp(n int) *int { return &n }

func strp(s string) *string { return &s }

func completed(code *int, signal string) protocol.Response {
	r := protocol.Response{Status: protocol.StatusCompleted, Signal: signal, Stdout: strp("out\n"), Stderr: strp("err\n")}
	r.SetRetcode(code)
	return r
}

func TestExitCodes(t *testing.T) {
	cases := []struct {
		name string
		resp protocol.Response
		want int
	}{
		{"exit 0", completed(intp(0), ""), 0},
		{"exit 3", completed(intp(3), ""), 3},
		{"SIGKILL", completed(nil, "SIGKILL"), 137},
		{"SIGTERM", completed(nil, "SIGTERM"), 143},
		{"denied", protocol.Response{Status: protocol.StatusDenied, Reason: "no"}, ExitDenied},
		{"refused", protocol.Response{Status: protocol.StatusRefused}, ExitUsage},
		{"failed", protocol.Response{Status: protocol.StatusFailed}, ExitFailed},
		{"expired", protocol.Response{Status: protocol.StatusExpired}, ExitPending},
		{"canceled", protocol.Response{Status: protocol.StatusCanceled}, ExitPending},
		{"pending", protocol.Response{Status: protocol.StatusPending}, ExitPending},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := exitCode(&tc.resp); got != tc.want {
				t.Fatalf("exit code %d, want %d", got, tc.want)
			}
		})
	}
}

func TestFinishOutput(t *testing.T) {
	var stdout, stderr bytes.Buffer
	r := completed(intp(127), "")
	r.Redactions = []protocol.Redaction{{Stream: "stdout", Rule: "eks-token", Count: 2}}
	code := finish(&r, DefaultWait, false, IO{Stdout: &stdout, Stderr: &stderr})
	if code != 127 || stdout.String() != "out\n" {
		t.Fatalf("code %d stdout %q", code, stdout.String())
	}
	for _, want := range []string{"err\n", "hangman: redacted: eks-token in stdout (2)", "see hangman tools"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr.String())
		}
	}
}

// fakeBroker answers a submit with pending, then each wait with the next
// response in turn.
func fakeBroker(t *testing.T, submitStatus int, submitBody any, waits ...protocol.Response) (*Client, *[]string) {
	t.Helper()
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPost:
			w.WriteHeader(submitStatus)
			_ = json.NewEncoder(w).Encode(submitBody)
		case http.MethodDelete:
			_ = json.NewEncoder(w).Encode(protocol.Response{Status: protocol.StatusCanceled})
		default:
			next := waits[0]
			if len(waits) > 1 {
				waits = waits[1:]
			}
			_ = json.NewEncoder(w).Encode(next)
		}
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return c, &calls
}

func runAgainst(t *testing.T, c *Client, wait time.Duration) (int, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	opts := &runOpts{description: "d", wait: wait}
	req, err := buildRequest(opts, []string{"ls"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	code := submitAndWait(context.Background(), c, &req, opts, IO{Stdout: &stdout, Stderr: &stderr}, nil)
	return code, stderr.String()
}

func TestRunFlow(t *testing.T) {
	pending := protocol.Response{ID: "x", Status: protocol.StatusPending, Code: "K7QX"}
	c, calls := fakeBroker(t, http.StatusAccepted, pending, pending, completed(intp(0), ""))
	code, stderr := runAgainst(t, c, time.Minute)
	if code != 0 || !strings.Contains(stderr, "submitted K7QX") {
		t.Fatalf("code %d stderr %q", code, stderr)
	}
	if len(*calls) != 3 {
		t.Fatalf("calls = %v", *calls)
	}
	refused := protocol.Response{ID: "x", Status: protocol.StatusRefused, Reason: "kubectl2 is not on PATH"}
	c, _ = fakeBroker(t, http.StatusUnprocessableEntity, refused)
	if code, stderr := runAgainst(t, c, time.Minute); code != ExitUsage || !strings.Contains(stderr, "refused: kubectl2") {
		t.Fatalf("refused: code %d stderr %q", code, stderr)
	}
	c, _ = fakeBroker(t, http.StatusForbidden, protocol.ErrorBody{Error: "not on the allowlist"})
	if code, _ := runAgainst(t, c, time.Minute); code != ExitUnreachable {
		t.Fatalf("forbidden: code %d", code)
	}
	c, _ = fakeBroker(t, http.StatusAccepted, pending, pending)
	if code, stderr := runAgainst(t, c, 0); code != ExitPending || !strings.Contains(stderr, "hangman wait x") {
		t.Fatalf("still pending: code %d stderr %q", code, stderr)
	}
}

// TestWaitCommand pins that the command that goes on waiting keeps a --wait
// longer than the default, and only that: --wait 0 would never wait.
func TestWaitCommand(t *testing.T) {
	cases := []struct {
		env  string
		wait time.Duration
		want string
	}{
		{"", DefaultWait, "hangman wait x"},
		{"", 0, "hangman wait x"},
		{"", 2 * time.Second, "hangman wait x"},
		{"", 15 * time.Minute, "hangman wait x --wait 15m"},
		{"", 90 * time.Minute, "hangman wait x --wait 1h30m"},
		{"", time.Hour, "hangman wait x --wait 1h"},
		{"", 100 * time.Second, "hangman wait x --wait 1m40s"},
		{"15m", 15 * time.Minute, "hangman wait x"},
		{"15m", 20 * time.Minute, "hangman wait x --wait 20m"},
	}
	for _, tc := range cases {
		t.Setenv("HANGMAN_WAIT", tc.env)
		if got := waitCommand("x", tc.wait); got != tc.want {
			t.Errorf("HANGMAN_WAIT=%q, --wait %s: %q, want %q", tc.env, tc.wait, got, tc.want)
		}
	}
}

// TestMessagesKeepTheWait pins that each message that has the agent run
// hangman wait repeats a --wait longer than the default.
func TestMessagesKeepTheWait(t *testing.T) {
	t.Setenv("HANGMAN_WAIT", "100ms")
	const wait, want = 500 * time.Millisecond, "run: hangman wait x --wait 500ms"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict) // the operator approved it meanwhile
		_ = json.NewEncoder(w).Encode(protocol.Response{ID: "x", Status: protocol.StatusRunning})
	}))
	t.Cleanup(srv.Close)
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	up, err := New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	down, err := New(gone.URL)
	if err != nil {
		t.Fatal(err)
	}
	at := func(s protocol.Status) *protocol.Response { return &protocol.Response{ID: "x", Status: s} }
	ctx := context.Background()
	for name, run := range map[string]func(IO){
		"--wait passed":             func(o IO) { finish(at(protocol.StatusPending), wait, false, o) },
		"interrupted while it ran":  func(o IO) { interrupted(ctx, up, at(protocol.StatusRunning), wait, o) },
		"interrupted once approved": func(o IO) { interrupted(ctx, up, at(protocol.StatusPending), wait, o) },
		"the broker is out of reach": func(o IO) {
			follow(ctx, down, *at(protocol.StatusPending), wait, false, o, newNotifier(nil, "x", nil))
		},
	} {
		var stderr bytes.Buffer
		run(IO{Stdout: io.Discard, Stderr: &stderr})
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("%s: %q lacks %q", name, stderr.String(), want)
		}
	}
}

// A client that has no guard, and is interrupted before the broker answered its
// submit, can't promise a withdrawal: it says how to make one.
func TestCutSubmitWithoutAGuard(t *testing.T) {
	c, _ := fakeBroker(t, http.StatusAccepted, protocol.Response{ID: "x", Status: protocol.StatusPending})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var stderr bytes.Buffer
	o := IO{Stdout: io.Discard, Stderr: &stderr}
	code := submitAndWait(ctx, c, &protocol.Request{ID: "x"}, &runOpts{}, o, nil)
	if code != ExitPending || !strings.Contains(stderr.String(), "it stays pending; run: hangman cancel x") {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
}

func TestUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	c, err := New(url)
	if err != nil {
		t.Fatal(err)
	}
	if code, stderr := runAgainst(t, c, time.Second); code != ExitUnreachable || !strings.Contains(stderr, "unreachable") {
		t.Fatalf("code %d stderr %q", code, stderr)
	}
}

func TestBuildRequest(t *testing.T) {
	if _, err := buildRequest(&runOpts{description: "d", bash: "-"}, []string{"ls"}, strings.NewReader("x")); err == nil {
		t.Fatal("accepted both argv and --bash")
	}
	req, err := buildRequest(
		&runOpts{description: "d", bash: "-", timeout: 1500 * time.Millisecond},
		nil,
		strings.NewReader("echo hi\n"),
	)
	if err != nil || req.Kind != protocol.KindBash || req.Script != "echo hi\n" || req.TimeoutSec != 2 ||
		!protocol.ValidID(req.ID) {
		t.Fatalf("req = %+v, err %v", req, err)
	}
	if _, err := buildRequest(&runOpts{bash: "-"}, nil, strings.NewReader("x")); err == nil {
		t.Fatal("accepted a request with no description")
	}
}
