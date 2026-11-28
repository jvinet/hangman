package client

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/jvinet/hangman/internal/protocol"
)

// TestMain lets this test binary stand in for the hangman binary: as the
// client a harness runs (run), and as the launcher and the guard the client
// starts from /proc/self/exe (guard).
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		o := IO{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}
		switch os.Args[1] {
		case "run":
			os.Exit(Run(os.Args[2:], o))
		case "guard":
			os.Exit(GuardMain(os.Args[2:]))
		}
	}
	// Under -race, a binary sleeps a second as it exits (GORACE's
	// atexit_sleep_ms), and this one exits as each client and launcher.
	_ = os.Setenv("GORACE", strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
	os.Exit(m.Run())
}

// safety bounds every wait below, only so that a broken build fails instead
// of hanging: each waits for a state, which comes long before.
const safety = time.Minute

func within[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(safety):
		t.Fatalf("no %s within %s", what, safety)
	}
	var zero T
	return zero
}

func TestWatchClient(t *testing.T) {
	cases := []struct {
		said          string
		done, waiting bool
	}{
		{"", false, false},   // killed before its wait
		{"w", false, true},   // killed while it waited
		{"we", false, false}, // killed after its end ran: while it withdrew the request
		{"wed", true, false},
		{"d", true, false},
		{"dw", true, false}, // nothing after done counts
	}
	for _, tc := range cases {
		done, waiting := watchClient(strings.NewReader(tc.said))
		if done != tc.done || waiting != tc.waiting {
			t.Errorf("%q: done %v waiting %v, want %v %v", tc.said, done, waiting, tc.done, tc.waiting)
		}
	}
}

// TestWithdraw answers the guard's withdrawal with each status in turn.
func TestWithdraw(t *testing.T) {
	cases := []struct {
		name    string
		answers []int // the last one repeats
		calls   int32
		want    protocol.Status
	}{
		{"withdrawn", []int{http.StatusOK}, 1, protocol.StatusCanceled},
		{"already decided", []int{http.StatusConflict}, 1, protocol.StatusDenied},
		{
			"a submit still on the way",
			[]int{http.StatusNotFound, http.StatusNotFound, http.StatusOK},
			3,
			protocol.StatusCanceled,
		},
		{"a broker error, then withdrawn", []int{http.StatusBadGateway, http.StatusOK}, 2, protocol.StatusCanceled},
		{"refused: asked once", []int{http.StatusForbidden}, 1, protocol.StatusPending},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				n := int(calls.Add(1))
				status := tc.answers[min(n, len(tc.answers))-1]
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				switch status {
				case http.StatusOK:
					_ = json.NewEncoder(w).Encode(protocol.Response{ID: "x", Status: protocol.StatusCanceled, Code: "K7QX"})
				case http.StatusConflict:
					_ = json.NewEncoder(w).Encode(protocol.Response{ID: "x", Status: protocol.StatusDenied, Code: "K7QX"})
				default:
					_ = json.NewEncoder(w).Encode(protocol.ErrorBody{Error: http.StatusText(status)})
				}
			}))
			t.Cleanup(srv.Close)
			c, err := New(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			resp, status := withdraw(c, "x")
			if status != tc.want || calls.Load() != tc.calls {
				t.Fatalf("status %s after %d calls, want %s after %d", status, calls.Load(), tc.want, tc.calls)
			}
			if tc.want != protocol.StatusPending && resp.Code != "K7QX" {
				t.Fatalf("the response's code is %q", resp.Code)
			}
		})
	}
}

// A broker that never settles the request is given up on at the deadline.
func TestWithdrawGivesUp(t *testing.T) {
	old := guardDeadline
	guardDeadline = 300 * time.Millisecond
	t.Cleanup(func() { guardDeadline = old })
	unknown := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(protocol.ErrorBody{Error: "no such request"})
	}))
	t.Cleanup(unknown.Close)
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	for _, url := range []string{unknown.URL, closed.URL} {
		c, err := New(url)
		if err != nil {
			t.Fatal(err)
		}
		if _, status := withdraw(c, "x"); status != protocol.StatusPending {
			t.Fatalf("%s: status %s", url, status)
		}
	}
}

// A client that can't start its guard says so, and the request goes ahead.
func TestNoGuardIsSaid(t *testing.T) {
	old := guardExe
	guardExe = func() (string, error) { return "/nonexistent/hangman", nil }
	t.Cleanup(func() { guardExe = old })
	pending := protocol.Response{ID: "x", Status: protocol.StatusPending, Code: "K7QX"}
	c, _ := fakeBroker(t, http.StatusAccepted, pending, completed(intp(0), ""))
	t.Setenv("HANGMAN_URL", c.base)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var stdout, stderr bytes.Buffer
	code := Run([]string{"-d", "d", "--", "ls"}, IO{Stdin: strings.NewReader(""), Stdout: &stdout, Stderr: &stderr})
	if code != 0 || !strings.Contains(stderr.String(), "hangman: warning: no guard for request ") ||
		!strings.Contains(stderr.String(), "it stays pending if this client is killed") {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
}

// opsBroker is a fake broker for a client run as a process of its own. Its
// hooks answer each call; a nil one gives the default.
type opsBroker struct {
	posted  chan string // each submitted request's id
	polled  chan struct{}
	deletes chan string // each withdrawal's id, as it arrives
	url     string
}

type opsHooks struct {
	// post answers a submit after it is posted; nil answers pending.
	post func(w http.ResponseWriter, r *http.Request, id string)
	// get answers a long-poll after it is polled; nil holds it until the
	// client hangs up, leaving the request pending.
	get func(w http.ResponseWriter, r *http.Request)
	// del answers the nth withdrawal (from 1); nil answers canceled.
	del func(w http.ResponseWriter, r *http.Request, n int)
}

func newOpsBroker(t *testing.T, h opsHooks) *opsBroker {
	t.Helper()
	b := &opsBroker{
		posted:  make(chan string, 8),
		polled:  make(chan struct{}, 64),
		deletes: make(chan string, 64),
	}
	var dels atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/requests", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("submit: %v", err)
			return
		}
		b.posted <- req.ID
		if h.post != nil {
			h.post(w, r, req.ID)
			return
		}
		answer(w, http.StatusAccepted, protocol.Response{ID: req.ID, Status: protocol.StatusPending, Code: "K7QX"})
	})
	mux.HandleFunc("GET /v1/requests/{id}", func(w http.ResponseWriter, r *http.Request) {
		// Never blocks: a harness observable mustn't hold up the client.
		select {
		case b.polled <- struct{}{}:
		default:
		}
		if h.get != nil {
			h.get(w, r)
			return
		}
		<-r.Context().Done()
	})
	mux.HandleFunc("DELETE /v1/requests/{id}", func(w http.ResponseWriter, r *http.Request) {
		b.deletes <- r.PathValue("id")
		n := int(dels.Add(1))
		if h.del != nil {
			h.del(w, r, n)
			return
		}
		answer(w, http.StatusOK, protocol.Response{ID: r.PathValue("id"), Status: protocol.StatusCanceled, Code: "K7QX"})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	b.url = srv.URL
	return b
}

func answer(w http.ResponseWriter, status int, body any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// clientProc is a client run as its own process, in a process group of its
// own, as a harness runs a command.
type clientProc struct {
	cmd *exec.Cmd
	// closed is closed once its stdout, its stderr, and a descriptor the
	// harness left open in it, reach EOF: once no process holds them.
	closed chan struct{}
	stderr *bytes.Buffer
	exited chan error
	record func() []string
	pid    int
}

// startClient runs `hangman run` (this binary, see TestMain) against url,
// with a notify command that records each run, and ARGS after -d.
func startClient(t *testing.T, url string, args ...string) *clientProc {
	t.Helper()
	dir := t.TempDir()
	notify := filepath.Join(dir, "notify")
	record := filepath.Join(dir, "record")
	body := "#!/bin/sh\nprintf '%s %s %s %s\\n' \"$1\" \"$HANGMAN_REQUEST_CODE\" \"$HANGMAN_REQUEST_STATUS\" \"$HANGMAN_PID\" >>'" +
		record + "'\n"
	if err := os.WriteFile(notify, []byte(body), 0o700); err != nil { //nolint:gosec // a script the test runs
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "hangman"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(dir, "hangman", "client.toml"),
		[]byte("notify = [\""+notify+"\"]\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if len(args) == 0 {
		args = []string{"--", "kubectl", "--context", "prod", "get", "pods"}
	}
	cmd := exec.Command(self, append([]string{"run", "-d", "guard test"}, args...)...)
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "HANGMAN_") {
			env = append(env, kv)
		}
	}
	cmd.Env = append(env, "HANGMAN_URL="+url, "XDG_CONFIG_HOME="+dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	p := &clientProc{cmd: cmd, closed: make(chan struct{}), stderr: &bytes.Buffer{}, exited: make(chan error, 1)}
	p.record = func() []string {
		data, readErr := os.ReadFile(record) //nolint:gosec // the test's own file
		if readErr != nil {
			return nil
		}
		return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	}
	var readers sync.WaitGroup
	ends := make([]*os.File, 0, 3)
	for range 3 {
		r, w, pipeErr := os.Pipe()
		if pipeErr != nil {
			t.Fatal(pipeErr)
		}
		ends = append(ends, w)
		dst := io.Discard
		if len(ends) == 2 {
			dst = p.stderr
		}
		readers.Go(func() { _, _ = io.Copy(dst, r); _ = r.Close() })
	}
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	// The third pipe is a descriptor the harness left open: the client gets
	// it as 4, above the 3 where it hands the launcher its guard's pipe.
	cmd.Stdout, cmd.Stderr, cmd.ExtraFiles = ends[0], ends[1], []*os.File{devnull, ends[2]}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for _, f := range append(ends, devnull) {
		_ = f.Close()
	}
	p.pid = cmd.Process.Pid
	go func() { readers.Wait(); close(p.closed) }()
	go func() { p.exited <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = syscall.Kill(-p.pid, syscall.SIGKILL)
		<-p.closed
	})
	return p
}

// errText is what the client wrote to stderr, once no process holds it.
func (p *clientProc) errText() string {
	select {
	case <-p.closed:
		return p.stderr.String()
	case <-time.After(safety):
		return "(still open)"
	}
}

// procStat reads a process's parent and session.
func procStat(pid int) (ppid, sid int, err error) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, 0, err
	}
	// pid (comm) state ppid pgrp session ...; comm may hold anything.
	f := strings.Fields(string(data[bytes.LastIndexByte(data, ')')+1:]))
	if len(f) < 4 {
		return 0, 0, fmt.Errorf("short stat for %d", pid)
	}
	ppid, _ = strconv.Atoi(f[1])
	sid, _ = strconv.Atoi(f[3])
	return ppid, sid, nil
}

func pids(t *testing.T) []int {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatal(err)
	}
	var out []int
	for _, e := range entries {
		if pid, err := strconv.Atoi(e.Name()); err == nil {
			out = append(out, pid)
		}
	}
	return out
}

// killTree stops a command the way Claude Code 2.1.332 stops one, but with
// SIGKILL: a signal to its process group, and to every process it finds below
// the command by parent pid, whatever their session or group.
func killTree(t *testing.T, root int) {
	t.Helper()
	children := map[int][]int{}
	for _, pid := range pids(t) {
		if ppid, _, err := procStat(pid); err == nil {
			children[ppid] = append(children[ppid], pid)
		}
	}
	var below []int
	for queue := []int{root}; len(queue) > 0; queue = queue[1:] {
		for _, kid := range children[queue[0]] {
			below = append(below, kid)
			queue = append(queue, kid)
		}
	}
	_ = syscall.Kill(-root, syscall.SIGKILL)
	for _, pid := range below {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

// guardOf finds the guard watching request id, and returns its pid and a
// pidfd for it. The guard starts before the submit, so it runs by the time
// the broker has the request.
func guardOf(t *testing.T, id string) (int, int) {
	t.Helper()
	for _, pid := range pids(t) {
		cmdline, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline") //nolint:gosec // procfs
		if err != nil || !bytes.Contains(cmdline, []byte("\x00guard\x00--watch\x00")) ||
			!bytes.Contains(cmdline, []byte("\x00--id\x00"+id+"\x00")) {
			continue
		}
		fd, err := unix.PidfdOpen(pid, 0)
		if err != nil {
			t.Fatalf("pidfd for the guard %d: %v", pid, err)
		}
		t.Cleanup(func() {
			_ = unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0)
			_ = unix.Close(fd)
		})
		return pid, fd
	}
	t.Fatalf("no guard runs for request %s", id)
	return 0, 0
}

// waitExit waits for the guard behind pidfd to exit.
func waitExit(t *testing.T, pidfd int) {
	t.Helper()
	for {
		n, err := unix.Poll([]unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}}, int(safety/time.Millisecond))
		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case err != nil:
			t.Fatal(err)
		case n == 0:
			t.Fatalf("the guard still runs after %s", safety)
		}
		return
	}
}

// noMore says whether ch holds nothing. Call it once the guard has exited:
// it has made every call it will.
func noMore(ch <-chan string) bool {
	select {
	case <-ch:
		return false
	default:
		return true
	}
}

// exited says whether the process behind pidfd has exited, without waiting.
func exited(t *testing.T, pidfd int) bool {
	t.Helper()
	n, err := unix.Poll([]unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	return n == 1
}

// TestGuardWithdrawsForAKilledClient kills a client waiting on a pending
// request outright, as each harness can. The guard, which runs in another
// session and is no descendant of the client, withdraws the request and ends
// the notify command's wait; and the client's pipes close while it runs, so
// it holds none of them.
func TestGuardWithdrawsForAKilledClient(t *testing.T) {
	kills := []struct {
		name string
		kill func(t *testing.T, pid int)
	}{
		{"its process group, as hax and Pi do", func(_ *testing.T, pid int) { _ = syscall.Kill(-pid, syscall.SIGKILL) }},
		{"its process tree, as Claude Code does", killTree},
	}
	for _, k := range kills {
		t.Run(k.name, func(t *testing.T) {
			// The withdrawal is answered only once the test has seen the
			// client's pipes close, so the guard runs until then.
			release := make(chan struct{})
			b := newOpsBroker(t, opsHooks{del: func(w http.ResponseWriter, r *http.Request, _ int) {
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				answer(w, http.StatusOK, protocol.Response{ID: r.PathValue("id"), Status: protocol.StatusCanceled, Code: "K7QX"})
			}})
			p := startClient(t, b.url)
			id := within(t, b.posted, "submit")
			guard, pidfd := guardOf(t, id)
			within(t, b.polled, "long-poll")
			ppid, sid, err := procStat(guard)
			if err != nil {
				t.Fatal(err)
			}
			if _, clientSID, _ := procStat(p.pid); ppid == p.pid || sid == clientSID {
				t.Fatalf("the guard's parent is %d and its session %d; the client is %d in session %d",
					ppid, sid, p.pid, clientSID)
			}
			k.kill(t, p.pid)
			if err := within(t, p.exited, "exit of the client"); err == nil || !strings.Contains(err.Error(), "killed") {
				t.Fatalf("the client: %v", err)
			}
			within(t, p.closed, "EOF on the client's pipes")
			if exited(t, pidfd) {
				t.Fatal("the client's pipes closed only once its guard had exited: the guard held one")
			}
			close(release)
			if got := within(t, b.deletes, "withdrawal"); got != id {
				t.Fatalf("withdrew %q, want %q", got, id)
			}
			waitExit(t, pidfd)
			pid := strconv.Itoa(p.pid)
			sameLines(t, "the notify command", p.record(), []string{"wait K7QX pending " + pid, "end K7QX canceled " + pid})
			if !noMore(b.deletes) {
				t.Fatal("withdrew twice")
			}
		})
	}
}

// TestGuardStandsDown: a client that stops on its own terms leaves its
// request alone, and its guard exits without a call.
func TestGuardStandsDown(t *testing.T) {
	cases := []struct {
		name  string
		hooks func(found <-chan struct{}) opsHooks
		args  []string
		stop  func(p *clientProc, b *opsBroker) // after the guard is found
		code  int
		want  []string // the notify command's runs, without the pid
		dels  int
	}{
		{
			name: "the request is decided",
			hooks: func(<-chan struct{}) opsHooks {
				return opsHooks{get: func(w http.ResponseWriter, _ *http.Request) {
					r := completed(intp(0), "")
					r.ID, r.Code = "x", "K7QX"
					answer(w, http.StatusOK, r)
				}}
			},
			code: 0, want: []string{"wait K7QX pending", "end K7QX completed"},
		},
		{
			name: "--wait passes, leaving the request pending",
			args: []string{"--wait", "0", "--", "ls"},
			code: ExitPending, want: []string{"wait K7QX pending", "end K7QX pending"},
		},
		{
			name: "the request is refused before review",
			hooks: func(<-chan struct{}) opsHooks {
				return opsHooks{post: func(w http.ResponseWriter, _ *http.Request, id string) {
					answer(w, http.StatusUnprocessableEntity, protocol.Response{ID: id, Status: protocol.StatusRefused, Reason: "no"})
				}}
			},
			code: ExitUsage,
		},
		{
			name: "SIGTERM: the client withdraws the request itself",
			stop: func(p *clientProc, b *opsBroker) {
				<-b.polled
				_ = syscall.Kill(-p.pid, syscall.SIGTERM)
			},
			code: ExitPending, want: []string{"wait K7QX pending", "end K7QX pending"}, dels: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The submit is answered only once the test has found the guard,
			// which may stand down as soon as the answer comes.
			found := make(chan struct{})
			h := opsHooks{}
			if tc.hooks != nil {
				h = tc.hooks(found)
			}
			post := h.post
			h.post = func(w http.ResponseWriter, r *http.Request, id string) {
				<-found
				if post != nil {
					post(w, r, id)
					return
				}
				answer(w, http.StatusAccepted, protocol.Response{ID: id, Status: protocol.StatusPending, Code: "K7QX"})
			}
			b := newOpsBroker(t, h)
			p := startClient(t, b.url, tc.args...)
			_, pidfd := guardOf(t, within(t, b.posted, "submit"))
			close(found)
			if tc.stop != nil {
				tc.stop(p, b)
			}
			code := 0
			if err := within(t, p.exited, "exit of the client"); err != nil {
				var exit *exec.ExitError
				if !errors.As(err, &exit) {
					t.Fatal(err)
				}
				code = exit.ExitCode()
			}
			if code != tc.code {
				t.Fatalf("the client exited %d, want %d; stderr %q", code, tc.code, p.errText())
			}
			waitExit(t, pidfd)
			if got := len(b.deletes); got != tc.dels {
				t.Fatalf("%d withdrawals, want %d", got, tc.dels)
			}
			var runs []string
			for _, line := range p.record() {
				runs = append(runs, strings.TrimSuffix(line, " "+strconv.Itoa(p.pid)))
			}
			sameLines(t, "the notify command", runs, tc.want)
		})
	}
}

// Claude Code sends SIGKILL 1.5 s after SIGTERM, and the client's own
// withdrawal can take longer: the guard finishes it, and doesn't end the
// notify command's wait a second time.
func TestGuardFinishesAWithdrawalCutShort(t *testing.T) {
	cut := make(chan struct{})
	b := newOpsBroker(t, opsHooks{del: func(w http.ResponseWriter, r *http.Request, n int) {
		if n == 1 { // the client's: it dies waiting for the answer
			close(cut)
			<-r.Context().Done()
			return
		}
		answer(w, http.StatusOK, protocol.Response{ID: r.PathValue("id"), Status: protocol.StatusCanceled, Code: "K7QX"})
	}})
	p := startClient(t, b.url)
	id := within(t, b.posted, "submit")
	_, pidfd := guardOf(t, id)
	within(t, b.polled, "long-poll")
	_ = syscall.Kill(-p.pid, syscall.SIGTERM)
	within(t, cut, "withdrawal by the client")
	_ = syscall.Kill(-p.pid, syscall.SIGKILL)
	within(t, b.deletes, "withdrawal by the client")
	if got := within(t, b.deletes, "withdrawal by the guard"); got != id {
		t.Fatalf("withdrew %q, want %q", got, id)
	}
	waitExit(t, pidfd)
	pid := strconv.Itoa(p.pid)
	sameLines(t, "the notify command", p.record(), []string{"wait K7QX pending " + pid, "end K7QX pending " + pid})
}

// A client killed with its submit on the way: the broker may get the request
// after the guard's first try, so a request it doesn't know yet is tried
// again.
func TestGuardWaitsForASubmitOnTheWay(t *testing.T) {
	var landed atomic.Bool
	answered := make(chan protocol.Status, 8)
	b := newOpsBroker(t, opsHooks{
		post: func(_ http.ResponseWriter, r *http.Request, _ string) {
			<-r.Context().Done() // the client dies first
		},
		del: func(w http.ResponseWriter, r *http.Request, _ int) {
			if !landed.Swap(true) { // the submit lands just after the first try
				answered <- "unknown"
				answer(w, http.StatusNotFound, protocol.ErrorBody{Error: "no such request"})
				return
			}
			answered <- protocol.StatusCanceled
			answer(w, http.StatusOK, protocol.Response{ID: r.PathValue("id"), Status: protocol.StatusCanceled})
		},
	})
	p := startClient(t, b.url)
	id := within(t, b.posted, "submit")
	_, pidfd := guardOf(t, id)
	_ = syscall.Kill(-p.pid, syscall.SIGKILL)
	for _, want := range []protocol.Status{"unknown", protocol.StatusCanceled} {
		if got := within(t, answered, "withdrawal"); got != want {
			t.Fatalf("answered %s, want %s", got, want)
		}
	}
	waitExit(t, pidfd)
	if len(p.record()) != 0 {
		t.Fatalf("the notify command ran with no wait open: %q", p.record())
	}
}
