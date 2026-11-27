// Package broker holds hangman's request state machine and its HTTP API.
// Requests arrive over the network; approving, denying and killing exist
// only as methods the TUI calls, never as routes.
package broker

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jvinet/hangman/internal/analyze"
	"github.com/jvinet/hangman/internal/config"
	"github.com/jvinet/hangman/internal/manifest"
	"github.com/jvinet/hangman/internal/protocol"
	"github.com/jvinet/hangman/internal/sandbox"
	"github.com/jvinet/hangman/internal/store"
	"github.com/jvinet/hangman/internal/vet"
)

// historySize is how many past requests the TUI loads at start.
const historySize = 200

// Executor runs commands in vm-ops: the sandbox runner.
type Executor interface {
	Run(ctx context.Context, job *sandbox.RunJob) (sandbox.RunResult, error)
	Probe(ctx context.Context, job *sandbox.ProbeJob) (sandbox.ProbeResult, error)
}

// Redactor removes credentials from output: the scanner.
type Redactor interface {
	Redact(text string) (string, map[string]int)
}

// Options are what the engine needs. Vetter is nil when AI vetting is off.
type Options struct {
	Config   *config.Config
	Store    *store.Store
	Exec     Executor
	Redactor Redactor
	Analyzer *analyze.Analyzer
	Vetter   *vet.Vetter
}

// Engine is the request state machine. It is safe for concurrent use.
type Engine struct {
	exec        Executor
	redactor    Redactor
	vetCtx      context.Context // ends at Shutdown, stopping the vets
	store       *store.Store
	analyzer    *analyze.Analyzer
	vetter      *vet.Vetter
	reqs        map[string]*request
	manifest    *manifest.Built
	sem         chan struct{}
	vetSem      chan struct{}
	vetStop     context.CancelFunc
	cfg         *config.Config
	alert       string
	manifestErr string
	subs        []chan struct{}
	wg          sync.WaitGroup
	rejected    int
	mu          sync.Mutex
	building    bool
	closed      bool
}

// ErrNotFound means no request has that id.
var ErrNotFound = errors.New("no such request")

// New makes an engine, settles requests a previous broker left open, and
// loads recent history.
func New(opts Options) (*Engine, error) {
	ctx := context.Background()
	if _, err := opts.Store.CloseInterrupted(ctx); err != nil {
		return nil, fmt.Errorf("settling interrupted requests: %w", err)
	}
	recent, err := opts.Store.Recent(ctx, historySize)
	if err != nil {
		return nil, fmt.Errorf("loading history: %w", err)
	}
	e := &Engine{
		cfg:      opts.Config,
		store:    opts.Store,
		exec:     opts.Exec,
		redactor: opts.Redactor,
		analyzer: opts.Analyzer,
		vetter:   opts.Vetter,
		reqs:     make(map[string]*request, len(recent)),
		sem:      make(chan struct{}, opts.Config.Requests.MaxRunning),
		vetSem:   make(chan struct{}, max(opts.Config.Vetting.MaxRunning, 1)),
	}
	// The vets outlive the request that started each one.
	e.vetCtx, e.vetStop = context.WithCancel(context.Background())
	for i := range recent {
		r := fromRecord(&recent[i])
		e.reqs[r.id] = r
	}
	return e, nil
}

// Subscribe returns a channel that receives a value whenever anything the
// TUI shows changes.
func (e *Engine) Subscribe() <-chan struct{} {
	ch := make(chan struct{}, 1)
	e.mu.Lock()
	e.subs = append(e.subs, ch)
	e.mu.Unlock()
	return ch
}

// notify wakes subscribers. Call with e.mu held.
func (e *Engine) notify() {
	for _, ch := range e.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// Submit handles a request body from vm-dev. It returns the response and
// the HTTP status to send.
func (e *Engine) Submit(ctx context.Context, raw []byte, remoteIP, host string) (any, int) {
	req, err := protocol.Decode(raw)
	if err == nil && !protocol.ValidID(req.ID) {
		err = errors.New("id must be a lowercase UUIDv7")
	}
	if err != nil {
		return protocol.ErrorBody{Error: err.Error()}, http.StatusBadRequest
	}
	if resp, ok := e.existing(req.ID); ok {
		return resp, http.StatusOK
	}
	reason := e.check(&req)
	r := &request{
		receivedAt: time.Now(), req: req, id: req.ID, host: host, remoteIP: remoteIP,
		raw: append([]byte(nil), raw...), timeoutSec: e.timeoutSec(&req), changed: make(chan struct{}),
		status: protocol.StatusPending, reason: reason,
	}
	sum := sha256.Sum256(raw)
	r.sha256 = hex.EncodeToString(sum[:])
	r.lastSeen = r.receivedAt
	if reason != "" {
		r.status, r.finishedAt = protocol.StatusRefused, r.receivedAt
	} else {
		r.analysis = e.analyzer.Analyze(ctx, &req)
	}
	// The audit write must finish even if the client hangs up.
	return e.admit(context.WithoutCancel(ctx), r)
}

func (e *Engine) existing(id string) (protocol.Response, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r, ok := e.reqs[id]
	if !ok {
		return protocol.Response{}, false
	}
	r.lastSeen = time.Now()
	return r.response(), true
}

// admit stores a new request and starts its TTL.
func (e *Engine) admit(ctx context.Context, r *request) (any, int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return protocol.ErrorBody{Error: "the broker is shutting down"}, http.StatusServiceUnavailable
	}
	if old, ok := e.reqs[r.id]; ok {
		return old.response(), http.StatusOK
	}
	r.code = e.newCode()
	if err := e.store.Insert(ctx, r.record(e.cfg.Audit.OutputRetention, e.cfg.Audit.RetentionCap)); err != nil {
		return protocol.ErrorBody{Error: "the audit log is unavailable"}, http.StatusInternalServerError
	}
	e.reqs[r.id] = r
	e.notify()
	if r.status == protocol.StatusRefused {
		return r.response(), http.StatusUnprocessableEntity
	}
	id := r.id
	// The TTL fires long after this request's context has ended.
	r.ttl = time.AfterFunc(e.cfg.Requests.PendingTTL.Duration, func() { e.expire(id) }) //nolint:contextcheck // see above
	e.startVet(ctx, r)
	return r.response(), http.StatusAccepted
}

// check returns why a request is refused before review, or "".
func (e *Engine) check(req *protocol.Request) string {
	if err := req.Validate(); err != nil {
		return err.Error()
	}
	maxSec := int(e.cfg.Requests.TimeoutMax.Seconds())
	if req.TimeoutSec > maxSec {
		return fmt.Sprintf("timeout_sec %d is above the maximum, %d", req.TimeoutSec, maxSec)
	}
	ex := e.cfg.Execution
	if (req.Kind == protocol.KindBash && len(ex.Bash) == 0) || (req.Kind == protocol.KindPython && len(ex.Python) == 0) {
		return req.Kind + " requests are not enabled; see hangman tools"
	}
	if req.Kind != protocol.KindExec || strings.Contains(req.Argv[0], "/") {
		return ""
	}
	e.mu.Lock()
	b := e.manifest
	e.mu.Unlock()
	// Only bare names are checked, against the list `hangman tools`
	// publishes, so a refusal tells vm-dev nothing the manifest doesn't.
	if b != nil && !b.HasProgram(req.Argv[0]) {
		return fmt.Sprintf("%s is not on a request's PATH (as of the tool manifest built %s); run hangman tools",
			req.Argv[0], b.Manifest.BuiltAt.Format("2006-01-02 15:04 UTC"))
	}
	return ""
}

// codeAlphabet leaves out letters and digits that look alike.
const codeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// newCode returns a short code unused by any open request. Call with e.mu held.
func (e *Engine) newCode() string {
	for {
		var sb strings.Builder
		for range 4 {
			n, err := rand.Int(rand.Reader, big.NewInt(int64(len(codeAlphabet))))
			if err != nil {
				panic(err)
			}
			sb.WriteByte(codeAlphabet[n.Int64()])
		}
		code := sb.String()
		clash := false
		for _, r := range e.reqs {
			if r.code == code && !r.status.Final() {
				clash = true
				break
			}
		}
		if !clash {
			return code
		}
	}
}

// Wait long-polls: it returns when the request reaches a final status, or
// when d passes.
func (e *Engine) Wait(ctx context.Context, id string, d time.Duration) (protocol.Response, error) {
	e.mu.Lock()
	r, ok := e.reqs[id]
	if !ok {
		e.mu.Unlock()
		return protocol.Response{}, ErrNotFound
	}
	r.watchers++
	r.lastSeen = time.Now()
	e.notify()
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		r.watchers--
		r.lastSeen = time.Now()
		e.notify()
		e.mu.Unlock()
	}()
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		e.mu.Lock()
		resp, ch := r.response(), r.changed
		e.mu.Unlock()
		if resp.Status.Final() || d <= 0 {
			return resp, nil
		}
		select {
		case <-ch:
		case <-timer.C:
			return e.current(r), nil
		case <-ctx.Done():
			return e.current(r), nil
		}
	}
}

func (e *Engine) current(r *request) protocol.Response {
	e.mu.Lock()
	defer e.mu.Unlock()
	return r.response()
}

// Cancel cancels a pending request for its client. It returns the HTTP
// status: 409 when the request is no longer pending.
func (e *Engine) Cancel(ctx context.Context, id string) (protocol.Response, int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r, ok := e.reqs[id]
	if !ok {
		return protocol.Response{}, http.StatusNotFound
	}
	if r.status != protocol.StatusPending {
		return r.response(), http.StatusConflict
	}
	e.settle(context.WithoutCancel(ctx), r, protocol.StatusCanceled, "canceled by the client")
	return r.response(), http.StatusOK
}

func (e *Engine) expire(id string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r, ok := e.reqs[id]; ok && r.status == protocol.StatusPending {
		e.settle(context.Background(), r, protocol.StatusExpired,
			fmt.Sprintf("nobody approved it within %s", e.cfg.Requests.PendingTTL.Duration))
	}
}

// settle ends a request that never ran. Call with e.mu held.
func (e *Engine) settle(ctx context.Context, r *request, status protocol.Status, reason string) {
	if r.ttl != nil {
		r.ttl.Stop()
	}
	r.status, r.reason, r.finishedAt = status, reason, time.Now()
	if status == protocol.StatusDenied {
		r.decidedAt = r.finishedAt
	}
	e.persist(ctx, r)
	r.markChanged()
	e.notify()
}

// persist writes the request's state to the audit log. Call with e.mu held.
func (e *Engine) persist(ctx context.Context, r *request) {
	if err := e.store.Update(ctx, r.record(e.cfg.Audit.OutputRetention, e.cfg.Audit.RetentionCap)); err != nil {
		e.alert = "audit log write failed: " + err.Error()
	}
}

// Snapshot copies every request for the TUI: open requests first, oldest
// first, then finished ones, newest first.
func (e *Engine) Snapshot() []View {
	e.mu.Lock()
	now := time.Now()
	out := make([]View, 0, len(e.reqs))
	for _, r := range e.reqs {
		out = append(out, r.view(now))
	}
	e.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Status.Final() != b.Status.Final() {
			return !a.Status.Final()
		}
		if !a.Status.Final() {
			return a.ReceivedAt.Before(b.ReceivedAt)
		}
		return a.ReceivedAt.After(b.ReceivedAt)
	})
	return out
}

// Alerts returns how many connections came from outside the allowlist, and
// the latest thing the operator should know about.
func (e *Engine) Alerts() (int, string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.rejected, e.alert
}

func (e *Engine) reject(ip string) {
	e.mu.Lock()
	e.rejected++
	e.alert = "rejected a connection from " + ip
	e.notify()
	e.mu.Unlock()
}
