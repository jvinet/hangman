package client

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"time"

	"github.com/jvinet/hangman/internal/protocol"
)

// notifyTimeout bounds each run of the notify command. One that takes longer
// is killed, so a broken command can't hold up the request.
var notifyTimeout = 5 * time.Second

// notifier runs client.toml's notify command when this client starts waiting
// for the operator's decision, and again when it stops waiting: the operator
// approved or denied the request, it was withdrawn or expired, or the client
// gave up waiting. A tool that shows what an agent is doing, such as a tmux
// tab, uses it to say that the agent now waits on a person.
//
// The command gets "wait" or "end" as one more argument, and the request in
// its environment, beside the client's own:
//
//	HANGMAN_REQUEST_ID      the request's id
//	HANGMAN_REQUEST_CODE    its short code, as the operator's list shows it
//	HANGMAN_REQUEST_STATUS  pending, for wait. For end, the status the request
//	                        moved to, or pending when the client stopped
//	                        waiting first
//	HANGMAN_PID             this client's process id
//
// It runs with no shell, its output thrown away, for at most notifyTimeout,
// and to completion before the client goes on, so an end never overtakes its
// wait. It never changes what the client prints or its exit code.
//
// When the client is killed while its wait is open, its guard runs the end,
// with the client's HANGMAN_PID (see guard.go).
type notifier struct {
	run func(argv, env []string)
	// guard is told when a wait opens and when it ends.
	guard   *guard
	id      string
	code    string
	argv    []string
	pid     int
	waiting bool
}

func newNotifier(argv []string, id string, g *guard) *notifier {
	return &notifier{argv: argv, id: id, pid: os.Getpid(), run: runNotify, guard: g}
}

// observe takes each response the broker sends for the request, the submit's
// included.
func (n *notifier) observe(resp *protocol.Response) {
	if resp.Code != "" {
		n.code = resp.Code
	}
	pending := resp.Status == protocol.StatusPending
	switch {
	case pending && !n.waiting:
		n.waiting = true
		n.send("wait", resp.Status)
	case !pending && n.waiting:
		n.waiting = false
		n.send("end", resp.Status)
	}
}

// stop ends the wait when the client stops waiting while the request is
// still at status: it gave up, the broker failed, or it was interrupted.
func (n *notifier) stop(status protocol.Status) {
	if n.waiting {
		n.waiting = false
		n.send("end", status)
	}
}

func (n *notifier) send(event string, status protocol.Status) {
	if len(n.argv) == 0 {
		return
	}
	// The guard learns of a wait before it runs, so a client killed while
	// it runs leaves the end to the guard, and of an end once it has run.
	if event == "wait" {
		n.guard.tell(guardWaiting)
	}
	argv := append(append([]string(nil), n.argv...), event)
	n.run(argv, []string{
		"HANGMAN_REQUEST_ID=" + n.id,
		"HANGMAN_REQUEST_CODE=" + n.code,
		"HANGMAN_REQUEST_STATUS=" + string(status),
		"HANGMAN_PID=" + strconv.Itoa(n.pid),
	})
	if event == "end" {
		n.guard.tell(guardEnded)
	}
}

// runNotify runs argv with env added to the client's environment. Its stdin,
// stdout and stderr are the null device, so it can hold none of the agent's
// pipes, and nothing it prints reaches the agent.
func runNotify(argv, env []string) {
	ctx, cancel := context.WithTimeout(context.Background(), notifyTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // the user's own config names it
	cmd.Env = append(os.Environ(), env...)
	cmd.WaitDelay = time.Second
	_ = cmd.Run() //nolint:errcheck // a notification that fails changes nothing about the request
}
