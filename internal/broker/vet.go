package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jvinet/hangman/internal/protocol"
	"github.com/jvinet/hangman/internal/store"
	"github.com/jvinet/hangman/internal/vet"
)

// ErrVetPending means the AI vetter hasn't reported on the request yet.
// Approve waits for it; ApproveUnvetted is the operator choosing not to.
var ErrVetPending = errors.New("the AI vetter hasn't reported yet")

// ErrVetReported means the vetter reported after the operator chose to
// approve without it, so they haven't read the report.
var ErrVetReported = errors.New("the AI vetter has reported since: read its report, then approve")

// startVet queues a newly pending request for the vetter. Call with e.mu
// held.
func (e *Engine) startVet(ctx context.Context, r *request) {
	if e.vetter == nil || r.status != protocol.StatusPending {
		return
	}
	r.vet = e.newVet(vet.Queued, "")
	e.persistVet(ctx, r)
	e.wg.Add(1)
	go e.runVet(r) //nolint:gosec,contextcheck // the vet outlives the request that queued it; e.vetCtx ends it
}

func (e *Engine) newVet(state vet.State, reason string) *vet.Result {
	res := &vet.Result{
		State: state, Error: reason, Backend: e.vetter.Backend.Name(), Model: e.vetter.Backend.Model(),
		Prompt: vet.PromptVersion,
	}
	if state.Final() {
		res.FinishedAt = time.Now()
	}
	return res
}

// runVet waits for a free slot, then vets the request, unless it was
// decided while it waited. Once started, a vet runs to the end even if the
// request is decided meanwhile, so the audit log can show what it would
// have said.
func (e *Engine) runVet(r *request) {
	defer e.wg.Done()
	select {
	case e.vetSem <- struct{}{}:
	case <-e.vetCtx.Done():
		e.endVet(r, e.newVet(vet.NotRun, "the broker stopped before the vetter started"))
		return
	}
	defer func() { <-e.vetSem }()
	e.mu.Lock()
	if r.status != protocol.StatusPending {
		reason := fmt.Sprintf("the request was %s before the vetter started", r.status)
		e.mu.Unlock()
		e.endVet(r, e.newVet(vet.NotRun, reason))
		return
	}
	r.vet.State, r.vet.StartedAt = vet.Running, time.Now()
	e.persistVet(context.Background(), r)
	e.notify()
	// The request never changes after submit: these are the bytes the
	// operator reviews and an approval binds to.
	req := r.req
	env := vet.Env{Interpreter: e.interpreter(req.Kind), TimeoutSec: r.timeoutSec}
	e.mu.Unlock()
	e.endVet(r, e.vetter.Vet(e.vetCtx, &req, env))
}

func (e *Engine) endVet(r *request, res *vet.Result) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r.vet != nil && !r.vet.StartedAt.IsZero() && res.StartedAt.IsZero() {
		res.StartedAt = r.vet.StartedAt
	}
	r.vet = res
	e.persistVet(context.Background(), r)
	e.notify()
}

func (e *Engine) interpreter(kind string) []string {
	switch kind {
	case protocol.KindBash:
		return e.cfg.Execution.Bash
	case protocol.KindPython:
		return e.cfg.Execution.Python
	}
	return nil
}

// persistVet writes the request's vet to the audit log. Call with e.mu
// held.
func (e *Engine) persistVet(ctx context.Context, r *request) {
	v := r.vet
	if v == nil {
		return
	}
	model := v.Answered()
	if model == "" {
		model = v.Model
	}
	result, err := json.Marshal(v)
	if err != nil {
		result = nil
	}
	rec := &store.VetRecord{
		RequestID: r.id, SHA256: r.sha256, Backend: v.Backend, Model: model, PromptVersion: v.Prompt,
		State: string(v.State), Error: v.Error, StartedAt: v.StartedAt, FinishedAt: v.FinishedAt,
		ApprovedBefore: r.approvedBeforeVet, Result: string(result),
	}
	if err := e.store.PutVet(ctx, rec); err != nil {
		e.alert = "audit log write failed: " + err.Error()
	}
}

// vetFromRecord rebuilds a stored vet. The columns are the truth about its
// state: a broker that stopped mid-vet settles them, not the JSON.
func vetFromRecord(rec *store.VetRecord) *vet.Result {
	res := &vet.Result{}
	if err := json.Unmarshal([]byte(rec.Result), res); err != nil {
		res = &vet.Result{Backend: rec.Backend, Model: rec.Model, Error: "the stored report is unreadable"}
		rec.State = string(vet.Failed)
	}
	res.State = vet.State(rec.State)
	if rec.Error != "" {
		res.Error = rec.Error
	}
	res.StartedAt, res.FinishedAt = rec.StartedAt, rec.FinishedAt
	return res
}
