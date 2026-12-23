package client

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/jvinet/hangman/internal/protocol"
)

// The guard withdraws a request whose client was killed.
//
// A harness stops a command in its own way. Claude Code and hax send
// SIGTERM, then SIGKILL after a grace period; hax sends SIGKILL alone to the
// tasks of a conversation it leaves, and so does Pi's bash tool to a command
// it stops. The client withdraws its request on SIGTERM, but a process killed
// outright runs nothing, so its request stayed pending in the operator's
// console with nobody waiting for the result.
//
// Some stop nothing: when maki's terminal closes, or maki itself is killed, its
// commands live on. The client sees that nobody can read its stderr any more,
// and stops as it does on SIGTERM (stopWhenUnread).
//
// For the rest, hangman run and hangman wait start a guard before they submit: a
// process that holds the read end of a pipe whose write end only the client
// has. The client writes guardDone when it stops on its own terms: the
// request was decided, --wait passed, the broker was out of reach, or the
// client withdrew the request itself. When the pipe closes without it, the
// client is gone, or was interrupted before the broker answered its submit
// (abandon), and the guard withdraws the request as the client would have, and
// runs the notify command's end if the client's wait was open.
//
// The guard has to outlive whatever the harness kills:
//
//   - It runs in a session of its own, so a signal to the command's process
//     group (hax, Pi) or a hangup of its terminal never reaches it.
//   - It is nobody's descendant. Claude Code 2.1.332 signals the command's
//     process group and every process it finds below the command by parent
//     pid, in any session. So the client runs a launcher, which starts the
//     guard and exits at once, and the guard has another parent (init, or
//     the nearest subreaper) before the client submits.
//   - Its stdin, stdout and stderr are the null device, and the launcher
//     marks every other descriptor but the pipe close-on-exec, so the guard
//     holds none of the harness's pipes: a harness that reads a command's
//     output until EOF doesn't wait for it.
//
// It runs as long as the client does, and after the client dies, for at most
// guardDeadline and the notify command's timeout.

// What the client tells its guard, a byte each.
const (
	guardWaiting byte = 'w' // the notify command's wait runs now: end it if the client dies
	guardEnded   byte = 'e' // the wait's end has run
	guardDone    byte = 'd' // the client stops on its own terms: stand down
)

// guardFD is the pipe's descriptor in the launcher and the guard.
const guardFD = 3

// guardLaunchTimeout bounds the launcher, which exits as soon as the guard
// runs.
const guardLaunchTimeout = 10 * time.Second

// guardDeadline bounds the guard's withdrawal, as the client's own is
// bounded (interrupted).
var guardDeadline = 10 * time.Second

// guardExe returns the binary that runs as the launcher and the guard: this
// one. /proc/self/exe is the running binary even after an upgrade has
// replaced its file.
var guardExe = func() (string, error) {
	const self = "/proc/self/exe"
	if _, err := os.Stat(self); err == nil {
		return self, nil
	}
	return os.Executable()
}

// guard is the client's end of the pipe to its guard. A nil *guard is no
// guard, and telling it does nothing.
type guard struct{ w *os.File }

// startGuard starts the guard for request id. When it can't, it says so and
// returns nil, and the request goes ahead without one.
func startGuard(c *Client, id string, o IO) *guard {
	g, err := launchGuard(c, id)
	if err != nil {
		o.say("warning: no guard for request %s, so it stays pending if this client is killed: %v", id, err)
	}
	return g
}

// launchGuard runs the launcher, `hangman guard`, in a session of its own,
// and returns once the launcher has started the guard and exited.
func launchGuard(c *Client, id string) (*guard, error) {
	exe, err := guardExe()
	if err != nil {
		return nil, err
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }() //nolint:errcheck // the launcher has its own copy
	ctx, cancel := context.WithTimeout(context.Background(), guardLaunchTimeout)
	defer cancel()
	args := make([]string, 0, 8+len(c.notify))
	args = append(args, "guard", "--url", c.base, "--id", id, "--pid", strconv.Itoa(os.Getpid()), "--")
	cmd := exec.CommandContext(ctx, exe, append(args, c.notify...)...)
	cmd.Args[0] = "hangman"
	cmd.ExtraFiles = []*os.File{r}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// Only the launcher writes here: the guard's stderr is the null device.
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		_ = w.Close() //nolint:errcheck // nothing reads it
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, fmt.Errorf("%w: %s", err, msg)
		}
		return nil, err
	}
	return &guard{w: w}, nil
}

// tell sends the guard one byte. A guard that is gone can't be told: the
// write fails with EPIPE, not SIGPIPE, since the pipe isn't stdout or stderr.
func (g *guard) tell(b byte) {
	if g != nil {
		_, _ = g.w.Write([]byte{b}) //nolint:errcheck // see above
	}
}

// done stands the guard down: the client stops on its own terms.
func (g *guard) done() {
	if g != nil {
		g.tell(guardDone)
		_ = g.w.Close() //nolint:errcheck // the guard ends at the byte or at EOF
	}
}

// abandon leaves the request to the guard, as the client's death does.
func (g *guard) abandon() {
	if g != nil {
		_ = g.w.Close() //nolint:errcheck // the guard ends at EOF; done then has nothing to tell
	}
}

// GuardMain is `hangman guard`, which only the client runs. Without --watch
// it is the launcher, which starts itself again with --watch, as the guard.
func GuardMain(args []string) int {
	fs := flag.NewFlagSet("guard", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	watch := fs.Bool("watch", false, "be the guard, not its launcher")
	url := fs.String("url", "", "the broker")
	id := fs.String("id", "", "the request")
	pid := fs.Int("pid", 0, "the client's process id")
	if err := fs.Parse(args); err != nil {
		return guardUsage(err)
	}
	c, err := New(*url)
	switch {
	case err != nil:
		return guardUsage(err)
	case *id == "" || *pid <= 0:
		return guardUsage(errors.New("--id and --pid are required"))
	case !isPipe(guardFD):
		return guardUsage(errors.New("descriptor 3 is not a pipe"))
	case !*watch:
		return launch(args)
	}
	pipe := os.NewFile(guardFD, "client")
	done, waiting := watchClient(pipe)
	_ = pipe.Close() //nolint:errcheck // read to the end
	if done {
		return 0
	}
	resp, status := withdraw(c, *id)
	if waiting {
		n := &notifier{argv: fs.Args(), id: *id, code: resp.Code, pid: *pid, run: runNotify, waiting: true}
		n.stop(status)
	}
	return 0
}

func guardUsage(err error) int {
	write(os.Stderr, fmt.Sprintf("hangman guard: %v; only hangman run and hangman wait start it\n", err))
	return ExitUsage
}

func isPipe(fd int) bool {
	var st unix.Stat_t
	return unix.Fstat(fd, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFIFO
}

// launch starts the guard, `hangman guard --watch ARGS`, and returns without
// waiting for it: once the launcher exits, the guard is nobody's child.
func launch(args []string) int {
	exe, err := guardExe()
	if err != nil {
		write(os.Stderr, fmt.Sprintf("hangman guard: %v\n", err))
		return ExitFailed
	}
	closeOnExecAbove(guardFD)
	cmd := exec.CommandContext( //nolint:gosec // this binary, with the arguments the client gave the launcher
		context.Background(), exe, append([]string{"guard", "--watch"}, args...)...,
	)
	cmd.Args[0] = "hangman"
	cmd.ExtraFiles = []*os.File{os.NewFile(guardFD, "client")}
	if err := cmd.Start(); err != nil {
		write(os.Stderr, fmt.Sprintf("hangman guard: %v\n", err))
		return ExitFailed
	}
	return 0
}

// closeOnExecAbove marks every descriptor above fd close-on-exec. A harness
// may leave descriptors open in the commands it runs, and the client passes
// them on to the launcher: the guard must not hold one of the harness's pipes
// open after the client dies.
func closeOnExecAbove(fd int) {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		if entries, err = os.ReadDir("/dev/fd"); err != nil {
			return
		}
	}
	for _, e := range entries {
		if n, err := strconv.Atoi(e.Name()); err == nil && n > fd {
			syscall.CloseOnExec(n)
		}
	}
}

// watchClient reads what the client tells its guard until the client stands
// it down or the pipe closes. It returns whether the client stood it down, and
// whether the notify command's wait is open.
func watchClient(r io.Reader) (done, waiting bool) {
	buf := make([]byte, 64)
	for {
		n, err := r.Read(buf)
		for _, b := range buf[:n] {
			switch b {
			case guardWaiting:
				waiting = true
			case guardEnded:
				waiting = false
			case guardDone:
				return true, waiting
			}
		}
		if err != nil {
			return false, waiting
		}
	}
}

// withdraw cancels the request for a client that died, trying until the
// broker settles it or guardDeadline passes. A request the broker doesn't
// know is tried again too: the client may have died with its submit on the
// way. It returns the broker's answer, and the status for the notify
// command's end: canceled, the status the request had already moved to, or
// pending when the broker never settled it.
func withdraw(c *Client, id string) (protocol.Response, protocol.Status) {
	ctx, cancel := context.WithTimeout(context.Background(), guardDeadline)
	defer cancel()
	delay := 100 * time.Millisecond
	for {
		resp, err := c.Cancel(ctx, id)
		var he *HTTPError
		switch {
		case err == nil:
			return resp, protocol.StatusCanceled
		case errors.As(err, &he) && he.Status == http.StatusConflict:
			return resp, resp.Status
		case errors.As(err, &he) && he.Status < 500 && he.Status != http.StatusNotFound:
			return protocol.Response{}, protocol.StatusPending // refused: asking again won't help
		}
		select {
		case <-ctx.Done():
			return protocol.Response{}, protocol.StatusPending
		case <-time.After(delay):
		}
		delay = min(2*delay, time.Second)
	}
}
