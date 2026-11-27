package broker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jvinet/hangman/internal/protocol"
	"github.com/jvinet/hangman/internal/sandbox"
)

// Approve runs a pending request. The approval binds to the SHA-256 the
// operator reviewed, and the broker runs exactly the bytes it received.
// While the AI vetter is still reading the request, it returns
// ErrVetPending.
func (e *Engine) Approve(id, reviewedSHA256 string) error {
	return e.approve(id, reviewedSHA256, false)
}

// ApproveUnvetted approves a request the AI vetter hasn't reported on yet:
// the operator chose not to wait. The vet still runs to the end, and the
// audit log records that the approval came first. Once the vetter has
// reported, it returns ErrVetReported, since the operator hasn't read the
// report.
func (e *Engine) ApproveUnvetted(id, reviewedSHA256 string) error {
	return e.approve(id, reviewedSHA256, true)
}

func (e *Engine) approve(id, reviewedSHA256 string, unvetted bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	r, ok := e.reqs[id]
	if !ok {
		return ErrNotFound
	}
	if r.status != protocol.StatusPending {
		return fmt.Errorf("the request is %s, not pending", r.status)
	}
	sum := sha256.Sum256(r.raw)
	if got := hex.EncodeToString(sum[:]); got != reviewedSHA256 || got != r.sha256 {
		return errors.New("the request's bytes do not match the SHA-256 you reviewed")
	}
	vetting := r.vet != nil && !r.vet.State.Final()
	switch {
	case vetting && !unvetted:
		return ErrVetPending
	case !vetting && unvetted && r.vet != nil:
		return ErrVetReported
	}
	if r.ttl != nil {
		r.ttl.Stop()
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.status, r.decidedAt, r.cancel, r.approved = protocol.StatusRunning, time.Now(), cancel, true
	e.persist(context.Background(), r)
	if vetting {
		r.approvedBeforeVet = true
		e.persistVet(context.Background(), r)
	}
	r.markChanged()
	e.notify()
	e.wg.Add(1)
	go e.execute(ctx, r)
	return nil
}

// Deny ends a pending request. The reason goes back to the agent.
func (e *Engine) Deny(id, reason string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	r, ok := e.reqs[id]
	if !ok {
		return ErrNotFound
	}
	if r.status != protocol.StatusPending {
		return fmt.Errorf("the request is %s, not pending", r.status)
	}
	if strings.TrimSpace(reason) == "" {
		reason = "denied by the operator"
	}
	e.settle(context.Background(), r, protocol.StatusDenied, reason)
	return nil
}

// Kill stops a running request. Its unit is stopped, so every process it
// started ends.
func (e *Engine) Kill(id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	r, ok := e.reqs[id]
	if !ok {
		return ErrNotFound
	}
	if r.status != protocol.StatusRunning || r.cancel == nil {
		return fmt.Errorf("the request is %s, not running", r.status)
	}
	r.cancel()
	return nil
}

func (e *Engine) execute(ctx context.Context, r *request) {
	defer e.wg.Done()
	// Killing cancels ctx; the audit writes must still happen.
	audit := context.WithoutCancel(ctx)
	select {
	case e.sem <- struct{}{}:
	case <-ctx.Done():
		e.finish(audit, r, protocol.StatusFailed, "killed by the operator before it started", &Outcome{})
		return
	}
	defer func() { <-e.sem }()
	e.mu.Lock()
	r.startedAt = time.Now()
	e.persist(audit, r)
	e.notify()
	e.mu.Unlock()
	job, err := e.job(r)
	if err != nil {
		e.finish(audit, r, protocol.StatusFailed, err.Error(), &Outcome{})
		return
	}
	res, err := e.exec.Run(ctx, job)
	if err != nil {
		e.finish(audit, r, protocol.StatusFailed, "the helper failed: "+err.Error(), &Outcome{})
		return
	}
	status, reason := e.classify(&res, job.TimeoutSec)
	e.finish(audit, r, status, reason, e.outcome(&res))
}

// job builds the helper's job from the stored bytes, the ones approved.
func (e *Engine) job(r *request) (*sandbox.RunJob, error) {
	req, err := protocol.Decode(r.raw)
	if err != nil {
		return nil, err
	}
	job := &sandbox.RunJob{
		Sandbox: e.sandbox(), ID: req.ID, Kind: req.Kind, Script: req.Script,
		Argv: req.Argv, AuxFiles: req.AuxFiles, TimeoutSec: e.timeoutSec(&req),
	}
	switch req.Kind {
	case protocol.KindBash:
		job.Interpreter = e.cfg.Execution.Bash
	case protocol.KindPython:
		job.Interpreter = e.cfg.Execution.Python
	}
	return job, nil
}

// timeoutSec is how long a request may run once it starts: its own
// timeout_sec, or the configured default. The review shows the same value.
func (e *Engine) timeoutSec(req *protocol.Request) int {
	if req.TimeoutSec > 0 {
		return req.TimeoutSec
	}
	return int(e.cfg.Requests.TimeoutDefault.Seconds())
}

func (e *Engine) sandbox() sandbox.Sandbox {
	ex := e.cfg.Execution
	return sandbox.Sandbox{
		Env: ex.Env, Path: ex.Path, WorkDir: ex.WorkDir,
		WritablePaths: ex.WritablePaths, OutputCap: ex.OutputCap,
	}
}

// classify maps the helper's result to a final status and reason.
func (e *Engine) classify(res *sandbox.RunResult, timeoutSec int) (protocol.Status, string) {
	switch res.Outcome {
	case sandbox.OutcomeExited, sandbox.OutcomeSignaled:
		return protocol.StatusCompleted, ""
	case sandbox.OutcomeTimeout:
		return protocol.StatusFailed, fmt.Sprintf("timed out after %s", time.Duration(timeoutSec)*time.Second)
	case sandbox.OutcomeKilled:
		return protocol.StatusFailed, "killed by the operator"
	}
	return protocol.StatusFailed, "could not run the command: " + res.Error
}

// outcome scans the output for credentials. It runs outside e.mu: scanning
// a megabyte takes a while.
func (e *Engine) outcome(res *sandbox.RunResult) *Outcome {
	o := &Outcome{Signal: res.Signal, Truncated: res.StdoutTruncated || res.StderrTruncated}
	if res.Outcome == sandbox.OutcomeExited {
		code := res.ExitCode
		o.Retcode = &code
	}
	var counts map[string]int
	o.Stdout, counts = e.redactor.Redact(strings.ToValidUTF8(string(res.Stdout), "�"))
	o.Redactions = appendRedactions(o.Redactions, "stdout", counts)
	o.Stderr, counts = e.redactor.Redact(strings.ToValidUTF8(string(res.Stderr), "�"))
	o.Redactions = appendRedactions(o.Redactions, "stderr", counts)
	return o
}

func appendRedactions(list []protocol.Redaction, stream string, counts map[string]int) []protocol.Redaction {
	rules := make([]string, 0, len(counts))
	for rule := range counts {
		rules = append(rules, rule)
	}
	sort.Strings(rules)
	for _, rule := range rules {
		list = append(list, protocol.Redaction{Stream: stream, Rule: rule, Count: counts[rule]})
	}
	return list
}

func (e *Engine) finish(ctx context.Context, r *request, status protocol.Status, reason string, o *Outcome) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r.status, r.reason, r.outcome, r.finishedAt = status, reason, o, time.Now()
	r.cancel = nil
	e.persist(ctx, r)
	r.markChanged()
	e.notify()
}

// Shutdown stops taking requests, expires pending ones, kills running ones
// and waits for them to report, until ctx ends.
func (e *Engine) Shutdown(ctx context.Context) {
	e.mu.Lock()
	e.closed = true
	e.vetStop()
	for _, r := range e.reqs {
		switch r.status {
		case protocol.StatusPending:
			e.settle(context.WithoutCancel(ctx), r, protocol.StatusExpired, "the broker stopped before anyone approved it")
		case protocol.StatusRunning:
			if r.cancel != nil {
				r.cancel()
			}
		}
	}
	e.mu.Unlock()
	done := make(chan struct{})
	go func() {
		e.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}
