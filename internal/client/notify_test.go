package client

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jvinet/hangman/internal/protocol"
)

// notifyScript writes a notify command that appends one line per run to a
// record: its event, then the request's code and status. It returns the
// command and a function that reads the record.
func notifyScript(t *testing.T) ([]string, func() []string) {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "notify")
	record := filepath.Join(dir, "record")
	body := "#!/bin/sh\nprintf '%s %s %s\\n' \"$1\" \"$HANGMAN_REQUEST_CODE\" \"$HANGMAN_REQUEST_STATUS\" >>'" + record + "'\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil { //nolint:gosec // a script the test runs
		t.Fatal(err)
	}
	return []string{script}, func() []string {
		data, err := os.ReadFile(record) //nolint:gosec // the test's own file
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	}
}

// captureFile points *f, os.Stdout or os.Stderr, at a pipe until the
// returned function is called, which puts it back and returns what was
// written.
func captureFile(t *testing.T, f **os.File) func() string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := *f
	*f = w
	got := make(chan string, 1)
	go func() {
		var b bytes.Buffer
		_, _ = b.ReadFrom(r) //nolint:errcheck // the test reads what arrived
		got <- b.String()
	}()
	restored := false
	restore := func() string {
		if restored {
			return ""
		}
		restored = true
		*f = saved
		_ = w.Close() //nolint:errcheck // the reader ends at EOF either way
		return <-got
	}
	t.Cleanup(func() { restore() })
	return restore
}

func sameLines(t *testing.T, what string, got, want []string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%s: notify ran\n%q\nwant\n%q", what, got, want)
	}
}

func TestNotifyFollowsTheWait(t *testing.T) {
	pending := protocol.Response{ID: "x", Status: protocol.StatusPending, Code: "K7QX"}
	running := protocol.Response{ID: "x", Status: protocol.StatusRunning, Code: "K7QX"}
	denied := protocol.Response{ID: "x", Status: protocol.StatusDenied, Code: "K7QX", Reason: "no"}
	refused := protocol.Response{ID: "x", Status: protocol.StatusRefused, Reason: "kubectl2 is not on PATH"}
	cases := []struct {
		name   string
		status int
		submit protocol.Response
		waits  []protocol.Response
		wait   time.Duration
		code   int
		want   []string
	}{
		{
			"approved, and done before the next answer", http.StatusAccepted, pending,
			[]protocol.Response{pending, completed(intp(0), "")},
			time.Minute, 0,
			[]string{"wait K7QX pending", "end K7QX completed"},
		},
		{
			"approved: the wait ends when the command starts, not when it finishes", http.StatusAccepted, pending,
			[]protocol.Response{running, completed(intp(0), "")},
			time.Minute, 0,
			[]string{"wait K7QX pending", "end K7QX running"},
		},
		{
			"denied", http.StatusAccepted, pending,
			[]protocol.Response{denied},
			time.Minute, ExitDenied,
			[]string{"wait K7QX pending", "end K7QX denied"},
		},
		{
			"refused before review: never waited", http.StatusUnprocessableEntity, refused,
			nil, time.Minute, ExitUsage,
			nil,
		},
		{
			"the client gives up while the request is still pending", http.StatusAccepted, pending,
			[]protocol.Response{pending},
			0, ExitPending,
			[]string{"wait K7QX pending", "end K7QX pending"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			argv, record := notifyScript(t)
			c, _ := fakeBroker(t, tc.status, tc.submit, tc.waits...)
			c.notify = argv
			code, stderr := runAgainst(t, c, tc.wait)
			if code != tc.code {
				t.Fatalf("exit %d, want %d; stderr %q", code, tc.code, stderr)
			}
			sameLines(t, tc.name, record(), tc.want)
		})
	}
}

// TestNotifyHangmanWait runs `hangman wait`, which reads the notify command
// from client.toml, as an agent would after exit 75.
func TestNotifyHangmanWait(t *testing.T) {
	pending := protocol.Response{ID: "x", Status: protocol.StatusPending, Code: "K7QX"}
	cases := []struct {
		name  string
		waits []protocol.Response
		want  []string
	}{
		{
			"still pending, then approved",
			[]protocol.Response{pending, completed(intp(0), "")},
			[]string{"wait K7QX pending", "end K7QX completed"},
		},
		// Until the broker answers, the status is unknown: nothing waited.
		{"already finished", []protocol.Response{completed(intp(0), "")}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			argv, record := notifyScript(t)
			c, _ := fakeBroker(t, http.StatusAccepted, pending, tc.waits...)
			t.Setenv("HANGMAN_URL", c.base)
			cfg, err := json.Marshal(argv) // a JSON array of strings is a TOML array too
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", dir)
			if err := os.MkdirAll(filepath.Join(dir, "hangman"), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(
				filepath.Join(dir, "hangman", "client.toml"),
				[]byte("notify = "+string(cfg)+"\n"),
				0o600,
			); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			if code := Wait([]string{"x"}, IO{Stdout: &stdout, Stderr: &stderr}); code != 0 {
				t.Fatalf("exit %d; stderr %q", code, stderr.String())
			}
			sameLines(t, tc.name, record(), tc.want)
		})
	}
}

// An interrupted client ends its wait before it withdraws the request:
// Claude Code sends SIGKILL 1.5 s after SIGTERM, and a withdrawal can take
// longer than that.
func TestNotifyEndsBeforeTheWithdrawal(t *testing.T) {
	argv, record := notifyScript(t)
	polling := make(chan struct{}, 1)
	seenAtDelete := make(chan []string, 1)
	pending := protocol.Response{ID: "x", Status: protocol.StatusPending, Code: "K7QX"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPost:
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(pending)
		case http.MethodGet:
			polling <- struct{}{}
			<-r.Context().Done() // the long-poll lasts until the client goes away
		case http.MethodDelete:
			seenAtDelete <- record()
			_ = json.NewEncoder(w).Encode(protocol.Response{ID: "x", Status: protocol.StatusCanceled})
		}
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	c.notify = argv
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	opts := &runOpts{description: "d", wait: time.Hour}
	req, err := buildRequest(opts, []string{"ls"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	var stderr bytes.Buffer
	go func() { done <- submitAndWait(ctx, c, &req, opts, IO{Stdout: &bytes.Buffer{}, Stderr: &stderr}, nil) }()
	<-polling
	cancel()
	if code := <-done; code != ExitPending {
		t.Fatalf("exit %d; stderr %q", code, stderr.String())
	}
	sameLines(t, "at the withdrawal", <-seenAtDelete, []string{"wait K7QX pending", "end K7QX pending"})
	sameLines(t, "in all", record(), []string{"wait K7QX pending", "end K7QX pending"})
}

// The command gets the request in its environment; what it prints, how it
// exits and how long it takes change nothing about the request.
func TestNotifyCommandCantDisturbTheClient(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "notify")
	envFile := filepath.Join(dir, "env")
	body := "#!/bin/sh\nenv | grep '^HANGMAN_' | sort >'" + envFile + "'\necho LEAK-OUT\necho LEAK-ERR >&2\nexit 3\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil { //nolint:gosec // a script the test runs
		t.Fatal(err)
	}
	pending := protocol.Response{ID: "x", Status: protocol.StatusPending, Code: "K7QX"}
	c, _ := fakeBroker(t, http.StatusAccepted, pending, completed(intp(0), ""))
	c.notify = []string{script}
	var stdout, stderr bytes.Buffer
	opts := &runOpts{description: "d", wait: time.Minute}
	req, err := buildRequest(opts, []string{"ls"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The agent reads the process's own stdout and stderr, so those are
	// captured too, not only the writers the client prints to.
	procOut := captureFile(t, &os.Stdout)
	procErr := captureFile(t, &os.Stderr)
	code := submitAndWait(context.Background(), c, &req, opts, IO{Stdout: &stdout, Stderr: &stderr}, nil)
	leaked := procOut() + procErr() + stdout.String() + stderr.String()
	if code != 0 {
		t.Fatalf("exit %d, want the command's 0; stderr %q", code, stderr.String())
	}
	if strings.Contains(leaked, "LEAK") {
		t.Fatalf("the notify command's output reached the agent: %q", leaked)
	}
	env, err := os.ReadFile(envFile) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"HANGMAN_PID=" + strconv.Itoa(os.Getpid()),
		"HANGMAN_REQUEST_CODE=K7QX",
		"HANGMAN_REQUEST_ID=x",
		"HANGMAN_REQUEST_STATUS=completed",
	} {
		if !strings.Contains(string(env), want+"\n") {
			t.Errorf("the end's environment lacks %s:\n%s", want, env)
		}
	}
}

func TestNotifyCommandIsKilledAtItsTimeout(t *testing.T) {
	old := notifyTimeout
	notifyTimeout = 50 * time.Millisecond
	t.Cleanup(func() { notifyTimeout = old })
	dir := t.TempDir()
	script := filepath.Join(dir, "notify")
	pidFile := filepath.Join(dir, "pid")
	body := "#!/bin/sh\necho $$ >'" + pidFile + "'\nexec sleep 3600\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil { //nolint:gosec // a script the test runs
		t.Fatal(err)
	}
	pending := protocol.Response{ID: "x", Status: protocol.StatusPending, Code: "K7QX"}
	c, _ := fakeBroker(t, http.StatusAccepted, pending, completed(intp(0), ""))
	c.notify = []string{script}
	done := make(chan int, 1)
	go func() {
		code, _ := runAgainst(t, c, time.Minute)
		done <- code
	}()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
	case <-time.After(time.Minute): // only so a broken build fails instead of hanging
		t.Fatal("the client waited on a notify command past its timeout")
	}
	data, err := os.ReadFile(pidFile) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, 0); err == nil {
		t.Fatalf("the notify command (pid %d) is still running", pid)
	}
}

func TestFromEnvReadsNotify(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HANGMAN_URL", "")
	if err := os.MkdirAll(filepath.Join(dir, "hangman"), 0o750); err != nil {
		t.Fatal(err)
	}
	cfg := "url = \"http://broker:7700\"\nnotify = [\"/opt/pigeon/bin/pigeon\", \"hook\", \"hangman\"]\n"
	if err := os.WriteFile(filepath.Join(dir, "hangman", "client.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(c.notify, " ") != "/opt/pigeon/bin/pigeon hook hangman" || c.base != "http://broker:7700" {
		t.Fatalf("notify %q, base %q", c.notify, c.base)
	}
	// HANGMAN_URL names the broker, and the file still names the command.
	t.Setenv("HANGMAN_URL", "http://other:7700")
	if c, err = FromEnv(); err != nil || len(c.notify) != 3 || c.base != "http://other:7700" {
		t.Fatalf("with HANGMAN_URL: notify %q, base %q, err %v", c.notify, c.base, err)
	}
	// No file: no command, and HANGMAN_URL still works.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if c, err = FromEnv(); err != nil || c.notify != nil {
		t.Fatalf("without a file: notify %q, err %v", c.notify, err)
	}
}
