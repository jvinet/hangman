package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// Runner starts the helper for the broker. With RunAs set, the helper runs
// as that account through `sudo -n -u RunAs -- Binary helper`, which is the
// one command the sudoers rule allows; with RunAs empty it runs as the
// broker's own account, which is for testing only.
type Runner struct {
	RunAs  string
	Binary string
	Sudo   string
}

// Run runs one approved request. Canceling ctx kills it: the helper gets
// SIGTERM, stops the unit and still reports the output so far.
func (r *Runner) Run(ctx context.Context, job *RunJob) (RunResult, error) {
	var res RunResult
	err := r.call(ctx, Job{Op: OpRun, Run: job}, &res)
	return res, err
}

// Probe measures the toolset for the manifest.
func (r *Runner) Probe(ctx context.Context, job *ProbeJob) (ProbeResult, error) {
	var res ProbeResult
	err := r.call(ctx, Job{Op: OpProbe, Probe: job}, &res)
	return res, err
}

// Reap stops units and removes request directories that a previous broker
// left behind.
func (r *Runner) Reap(ctx context.Context, sb *Sandbox) (ReapResult, error) {
	var res ReapResult
	err := r.call(ctx, Job{Op: OpReap, Reap: sb}, &res)
	return res, err
}

// Describe says how commands are started, for the TUI header.
func (r *Runner) Describe() string {
	if r.RunAs == "" {
		return "this account (testing only)"
	}
	return r.RunAs
}

func (r *Runner) command() (*exec.Cmd, error) {
	bin := r.Binary
	if bin == "" {
		self, err := os.Executable()
		if err != nil {
			return nil, err
		}
		bin = self
	}
	if r.RunAs == "" {
		return exec.Command(bin, "helper"), nil //nolint:noctx // stopped with SIGTERM, see call
	}
	sudo := r.Sudo
	if sudo == "" {
		sudo = "sudo"
	}
	return exec.Command(sudo, "-n", "-u", r.RunAs, "--", bin, "helper"), nil //nolint:noctx // as above
}

func (r *Runner) call(ctx context.Context, job Job, out any) error {
	payload, err := json.Marshal(job)
	if err != nil {
		return err
	}
	cmd, err := r.command()
	if err != nil {
		return err
	}
	var stdout bytes.Buffer
	stderr := &capped{max: 64 << 10}
	cmd.Stdin = bytes.NewReader(payload)
	cmd.Stdout = &stdout
	cmd.Stderr = stderr
	// A session of its own: the TUI's terminal must not signal the helper.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.WaitDelay = 30 * time.Second
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting the helper: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var waitErr error
	select {
	case waitErr = <-done:
	case <-ctx.Done():
		// sudo relays SIGTERM to the helper, which stops the unit and
		// still writes its result.
		_ = cmd.Process.Signal(syscall.SIGTERM) //nolint:errcheck // it may have exited already
		waitErr = <-done
	}
	if err := json.Unmarshal(stdout.Bytes(), out); err != nil {
		msg := strings.TrimSpace(string(stderr.Bytes()))
		if waitErr != nil {
			return fmt.Errorf("the helper failed (%w): %s", waitErr, msg)
		}
		return fmt.Errorf("the helper's result is unreadable (%w): %s", err, msg)
	}
	return nil
}
