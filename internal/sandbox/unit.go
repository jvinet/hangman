package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// stopGrace is how long systemd waits after SIGTERM before it sends
// SIGKILL, when a command is killed or times out.
const stopGrace = 5 * time.Second

// unitSpec is one command to run as a transient unit.
type unitSpec struct {
	unit    string
	reqDir  string // the unit may write here, and nowhere else it is not told
	cwd     string
	program string   // absolute path
	argv    []string // argv[0] as the agent wrote it, then the arguments
	sandbox Sandbox
	timeout time.Duration
}

// shimStatus is what the shim writes when the command ends.
type shimStatus struct {
	Signal     string `json:"signal,omitempty"`
	Error      string `json:"error,omitempty"`
	ExitCode   int    `json:"exit_code"`
	FinishedAt int64  `json:"finished_at"` // unix nanoseconds
}

func (s *unitSpec) statusPath() string { return filepath.Join(s.reqDir, "status.json") }

// systemdRunArgs builds the systemd-run command line. --expand-environment=no
// matters: without it systemd substitutes $VAR in the command's arguments,
// so the command that ran would not be the one approved. So does
// RestrictAddressFamilies=~AF_UNIX: the user manager starts any unit its
// account asks for, with none of these limits, so a command that could open
// a Unix socket could ask it for a unit outside the sandbox.
func (s *unitSpec) systemdRunArgs(self string) []string {
	runtimeMax := int((s.timeout + time.Minute).Seconds())
	args := []string{
		"--user", "--wait", "--pipe", "--collect", "--quiet", "--expand-environment=no",
		"--unit=" + s.unit,
		"-p", "ProtectSystem=strict",
		"-p", "ProtectHome=read-only",
		"-p", "ReadWritePaths=" + s.reqDir,
		"-p", "WorkingDirectory=" + s.cwd,
		"-p", "NoNewPrivileges=yes",
		"-p", "RestrictAddressFamilies=~AF_UNIX",
		"-p", fmt.Sprintf("TimeoutStopSec=%ds", int(stopGrace.Seconds())),
		"-p", fmt.Sprintf("RuntimeMaxSec=%ds", runtimeMax),
		"-E", "PATH=" + s.sandbox.Path,
		"-E", "TMPDIR=" + filepath.Join(s.reqDir, "tmp"),
	}
	for _, p := range s.sandbox.WritablePaths {
		args = append(args, "-p", "ReadWritePaths=-"+p) // "-": skip a path that doesn't exist
	}
	keys := make([]string, 0, len(s.sandbox.Env))
	for k := range s.sandbox.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "-E", k+"="+s.sandbox.Env[k])
	}
	args = append(args, "--", self, "shim", s.statusPath(), s.program)
	return append(args, s.argv...)
}

// runUnit runs the command and waits for it. Canceling ctx stops the unit
// and reports the command as killed.
func runUnit(ctx context.Context, s *unitSpec) RunResult {
	self, err := os.Executable()
	if err != nil {
		return errorResult("finding the hangman binary: " + err.Error())
	}
	stdout := &capped{max: s.sandbox.OutputCap}
	stderr := &capped{max: s.sandbox.OutputCap}
	cmd := exec.Command("systemd-run", s.systemdRunArgs(self)...) //nolint:noctx // stopped through systemctl, not a signal
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = stopGrace + 10*time.Second
	if err := cmd.Start(); err != nil {
		return errorResult("starting systemd-run: " + err.Error())
	}
	// Stopping must work after ctx is canceled: that is what a kill is.
	stopCtx := context.WithoutCancel(ctx)
	stop := &stopper{unit: s.unit}
	timer := time.AfterFunc(s.timeout, func() { stop.do(stopCtx, OutcomeTimeout) })
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			stop.do(stopCtx, OutcomeKilled)
		case <-done:
		}
	}()
	waitErr := cmd.Wait()
	timer.Stop()
	close(done)
	stop.wait()
	res := s.result(stop, waitErr)
	res.Program = s.program
	res.Stdout, res.StdoutTruncated = stdout.Bytes(), stdout.truncated
	res.Stderr, res.StderrTruncated = stderr.Bytes(), stderr.truncated
	return res
}

func (s *unitSpec) result(stop *stopper, waitErr error) RunResult {
	st, statusErr := readStatus(s.statusPath())
	reason, stoppedAt := stop.state()
	if reason != "" && (statusErr != nil || st.FinishedAt >= stoppedAt.UnixNano()) {
		return RunResult{Outcome: reason}
	}
	if statusErr != nil {
		msg := "the command left no exit status"
		if waitErr != nil {
			msg += " (systemd-run: " + waitErr.Error() + ")"
		}
		return errorResult(msg)
	}
	if st.Signal != "" {
		return RunResult{Outcome: OutcomeSignaled, Signal: st.Signal}
	}
	return RunResult{Outcome: OutcomeExited, ExitCode: st.ExitCode}
}

func readStatus(path string) (shimStatus, error) {
	var st shimStatus
	b, err := os.ReadFile(path) //nolint:gosec // the helper's own request directory
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return st, err
	}
	if st.FinishedAt == 0 {
		return st, errors.New("status has no finish time")
	}
	return st, nil
}

func errorResult(msg string) RunResult {
	return RunResult{Outcome: OutcomeError, Error: msg}
}

// stopper stops a unit once, and remembers why and when.
type stopper struct {
	at     time.Time
	unit   string
	reason string
	wg     sync.WaitGroup
	mu     sync.Mutex
}

func (s *stopper) do(ctx context.Context, reason string) {
	s.mu.Lock()
	if s.reason != "" {
		s.mu.Unlock()
		return
	}
	s.reason, s.at = reason, time.Now()
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		stopCtx, cancel := context.WithTimeout(ctx, stopGrace+10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(stopCtx, "systemctl", "--user", "stop", s.unit)
		_ = cmd.Run() //nolint:errcheck // it may be gone already
	}()
}

func (s *stopper) wait() { s.wg.Wait() }

func (s *stopper) state() (string, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reason, s.at
}

// capped keeps the first max bytes written to it and drops the rest, so a
// command that floods its output can't exhaust memory.
type capped struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (c *capped) Write(p []byte) (int, error) {
	room := c.max - c.buf.Len()
	if room >= len(p) {
		return c.buf.Write(p)
	}
	if room > 0 {
		c.buf.Write(p[:room])
	}
	c.truncated = true
	return len(p), nil
}

func (c *capped) Bytes() []byte { return c.buf.Bytes() }

// lookPath finds a bare program name in the sandbox's PATH, the way execvp
// would. systemd-run would look it up in its caller's PATH instead.
func lookPath(name, pathList string) (string, bool) {
	for _, dir := range filepath.SplitList(pathList) {
		p := filepath.Join(dir, name)
		if isExecutable(p) {
			return p, true
		}
	}
	return "", false
}

func isExecutable(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0
}

// listPrograms returns every executable name on the PATH, each once.
func listPrograms(pathList string) []string {
	seen := map[string]bool{}
	var out []string
	for _, dir := range filepath.SplitList(pathList) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			name := e.Name()
			if seen[name] || strings.HasPrefix(name, ".") {
				continue
			}
			if isExecutable(filepath.Join(dir, name)) {
				seen[name] = true
				out = append(out, name)
			}
		}
	}
	sort.Strings(out)
	return out
}
