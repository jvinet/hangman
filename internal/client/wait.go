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
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/jvinet/hangman/internal/protocol"
)

const maxPoll = 60 * time.Second

// stopWhenUnread calls stop once nobody can read the client's stderr: the
// harness that ran it is gone, or its terminal closed, without a signal to the
// client. Nobody would get the result of a request approved after that.
func stopWhenUnread(o IO, stop func()) {
	if o.Stderr != io.Writer(os.Stderr) {
		return // a test's
	}
	go func() {
		if !unread(2, -1) {
			return
		}
		// Caught, SIGPIPE no longer kills the client at the next line it
		// writes, so it withdraws the request itself. An ignored one would
		// be the notify command's too.
		signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
		stop()
	}()
}

// unread waits until nobody can read what is written to fd, a pipe, a socket or
// a terminal, and reports whether that came within timeout milliseconds. A
// negative timeout is no limit. A file, and the null device, never get there.
func unread(fd int32, timeout int) bool {
	// Neither needs asking for: POLLERR comes for a pipe, POLLHUP for a socket,
	// and both for a terminal.
	fds := []unix.PollFd{{Fd: fd}}
	for {
		n, err := unix.Poll(fds, timeout)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err == nil && n > 0 && fds[0].Revents&(unix.POLLERR|unix.POLLHUP) != 0
	}
}

// follow long-polls until the request is final or waitFor passes. An
// interrupt cancels a request that is still pending. n sees each response
// the broker sends; last, when it came from the broker, it has seen already.
func follow(
	ctx context.Context,
	c *Client,
	last protocol.Response,
	waitFor time.Duration,
	asJSON bool,
	o IO,
	n *notifier,
) int {
	// However the client stops waiting, a wait it began ends with it.
	defer func() { n.stop(last.Status) }()
	deadline := time.Now().Add(waitFor)
	for !last.Status.Final() {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return finish(&last, waitFor, asJSON, o)
		}
		resp, err := c.Get(ctx, last.ID, min(remaining, maxPoll))
		switch {
		case ctx.Err() != nil:
			// Before the withdrawal, which can take seconds: Claude Code
			// sends SIGKILL 1.5 s after the SIGTERM that got us here.
			n.stop(last.Status)
			return interrupted(ctx, c, &last, waitFor, o)
		case errors.Is(err, errUnreachable):
			if time.Until(deadline) <= time.Second {
				o.say("unreachable: %v; the request may still be pending: run: %s", err, waitCommand(last.ID, waitFor))
				return ExitUnreachable
			}
			time.Sleep(time.Second)
			continue
		case err != nil:
			o.say("failed: %v", err)
			return ExitFailed
		}
		last = resp
		n.observe(&last)
	}
	return finish(&last, waitFor, asJSON, o)
}

// waitCommand is the command that goes on waiting for a request. It repeats a
// --wait longer than the default: an agent runs what the message says, and
// without it each wait would be a short one again.
func waitCommand(id string, waitFor time.Duration) string {
	cmd := "hangman wait " + id
	if waitFor > defaultWait() {
		cmd += " --wait " + shortDuration(waitFor)
	}
	return cmd
}

// shortDuration writes 15m for 15m0s, and 1h for 1h0m0s.
func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// interrupted withdraws a pending request when the agent's command is
// interrupted, so it isn't approved later with nobody waiting.
func interrupted(
	ctx context.Context,
	c *Client,
	last *protocol.Response,
	waitFor time.Duration,
	o IO,
) int {
	if last.Status == protocol.StatusRunning {
		o.say("running: the command continues; run: %s", waitCommand(last.ID, waitFor))
		return ExitPending
	}
	// ctx is already canceled: the withdrawal gets a context of its own.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	resp, err := c.Cancel(ctx, last.ID)
	var he *HTTPError
	if err != nil && (!errors.As(err, &he) || he.Status != 409) {
		o.say("canceled: interrupted, but withdrawing request %s failed: %v", last.ID, err)
		return ExitPending
	}
	if resp.Status == protocol.StatusCanceled {
		o.say("canceled: interrupted; request %s was withdrawn", last.ID)
		return ExitPending
	}
	o.say("%s: interrupted; run: %s", resp.Status, waitCommand(last.ID, waitFor))
	return ExitPending
}

// finish prints a response and returns the exit code for it. waitFor is the
// client's --wait.
func finish(resp *protocol.Response, waitFor time.Duration, asJSON bool, o IO) int {
	code := exitCode(resp)
	if asJSON {
		enc := json.NewEncoder(o.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(resp) //nolint:errcheck // nowhere to report it
		return code
	}
	if resp.Stdout != nil {
		write(o.Stdout, *resp.Stdout)
	}
	if resp.Stderr != nil {
		write(o.Stderr, *resp.Stderr)
	}
	if len(resp.Redactions) > 0 {
		parts := make([]string, 0, len(resp.Redactions))
		for _, r := range resp.Redactions {
			parts = append(parts, fmt.Sprintf("%s in %s (%d)", r.Rule, r.Stream, r.Count))
		}
		o.say("redacted: %s", strings.Join(parts, ", "))
	}
	if resp.Truncated != nil && *resp.Truncated {
		o.say("truncated: the output reached the broker's cap; filter it in the request")
	}
	statusLine(resp, code, waitFor, o)
	return code
}

func statusLine(resp *protocol.Response, code int, waitFor time.Duration, o IO) {
	switch resp.Status {
	case protocol.StatusCompleted:
		switch {
		case resp.Signal != "":
			o.say("signal: %s ended the command", resp.Signal)
		case code == 127:
			o.say("exit 127: a command was not found; see hangman tools")
		}
	case protocol.StatusPending, protocol.StatusRunning:
		o.say("%s: request %s (code %s) is not finished; run: %s",
			resp.Status, resp.ID, resp.Code, waitCommand(resp.ID, waitFor))
	default:
		o.say("%s: %s", resp.Status, resp.Reason)
	}
}

func exitCode(resp *protocol.Response) int {
	switch resp.Status {
	case protocol.StatusCompleted:
		if n, ok := resp.ExitStatus(); ok {
			return n
		}
		if sig := unix.SignalNum(resp.Signal); sig != 0 {
			return 128 + int(sig)
		}
		return ExitFailed
	case protocol.StatusDenied:
		return ExitDenied
	case protocol.StatusRefused:
		return ExitUsage
	case protocol.StatusFailed:
		return ExitFailed
	}
	return ExitPending // pending, running, expired, canceled
}

// waitOpts are hangman wait's flags.
type waitOpts struct {
	wait time.Duration
	json bool
}

// define declares hangman wait's flags. waitHelp explains each one.
func (opts *waitOpts) define(fs *flag.FlagSet) {
	fs.DurationVar(&opts.wait, "wait", defaultWait(), "how long to wait before exiting 75")
	fs.BoolVar(&opts.json, "json", false, "print the whole response as JSON")
}

// Wait is `hangman wait ID [--wait DUR] [--json]`.
func Wait(args []string, o IO) int {
	if _, err := envWait(); err != nil {
		o.say("refused: %v", err)
		return ExitUsage
	}
	var opts waitOpts
	fs := newFlagSet("wait", o)
	opts.define(fs)
	if err := parseInterspersed(fs, args); err != nil {
		return helpOrUsage(err, &waitHelp, o)
	}
	if fs.NArg() != 1 {
		return usageError(&waitHelp, o)
	}
	c, err := FromEnv()
	if err != nil {
		o.say("%v", err)
		return ExitUsage
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	stopWhenUnread(o, stop)
	// The request's status is unknown until the broker's first answer, so
	// the notifier hasn't seen this one.
	id := fs.Arg(0)
	g := startGuard(c, id, o)
	code := follow(ctx, c, protocol.Response{ID: id, Status: protocol.StatusPending}, opts.wait, opts.json, o,
		newNotifier(c.notify, id, g))
	g.done()
	return code
}

// Cancel is `hangman cancel ID`.
func Cancel(args []string, o IO) int {
	fs := newFlagSet("cancel", o)
	if err := parseInterspersed(fs, args); err != nil {
		return helpOrUsage(err, &cancelHelp, o)
	}
	if fs.NArg() != 1 {
		return usageError(&cancelHelp, o)
	}
	id := fs.Arg(0)
	c, err := FromEnv()
	if err != nil {
		o.say("%v", err)
		return ExitUsage
	}
	resp, err := c.Cancel(context.Background(), id)
	var he *HTTPError
	switch {
	case err == nil:
		o.say("canceled: request %s was withdrawn", id)
		return 0
	case errors.As(err, &he) && he.Status == 409:
		o.say("%s: request %s is no longer pending", resp.Status, id)
		return 1
	case errors.As(err, &he):
		o.say("%s", he.Message)
		return ExitUsage
	}
	o.say("unreachable: %v", err)
	return ExitUnreachable
}

// parseInterspersed parses flags that may come before or after positional
// arguments.
func parseInterspersed(fs *flag.FlagSet, args []string) error {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		positional = append(positional, fs.Arg(0))
		args = fs.Args()[1:]
	}
	return fs.Parse(positional)
}
