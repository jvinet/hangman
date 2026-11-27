package broker

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jvinet/hangman/internal/analyze"
	"github.com/jvinet/hangman/internal/config"
	"github.com/jvinet/hangman/internal/protocol"
	"github.com/jvinet/hangman/internal/sandbox"
	"github.com/jvinet/hangman/internal/store"
	"github.com/jvinet/hangman/internal/vet"
)

// chanBackend hands each call to the test, and answers with whatever the
// test sends back, or fails when the vet's context ends.
type chanBackend struct {
	calls   chan *vet.Call
	answers chan string
}

func newChanBackend() *chanBackend {
	return &chanBackend{calls: make(chan *vet.Call, 8), answers: make(chan string, 8)}
}

func (b *chanBackend) Name() string  { return "fake" }
func (b *chanBackend) Model() string { return "fake-model" }

func (b *chanBackend) Complete(ctx context.Context, c *vet.Call) (*vet.Answer, error) {
	b.calls <- c
	select {
	case text := <-b.answers:
		return &vet.Answer{Text: text, Model: "fake-model-1"}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

const (
	vetAccount = `{"summary": "VET-MARKER lists files", "effects": [], "decoded": [],
		"warnings": [{"where": "argv", "text": "WARNING-MARKER"}]}`
	vetComparison = `{"mismatches": [], "deny": false, "deny_reason": ""}`
)

// finish answers both passes of the vet that is waiting on b.
func (b *chanBackend) finish(t *testing.T) {
	t.Helper()
	if c := <-b.calls; c.Pass != vet.PassRead {
		t.Fatalf("first call: %s", c.Pass)
	}
	b.answers <- vetAccount
	if c := <-b.calls; c.Pass != vet.PassCompare {
		t.Fatalf("second call: %s", c.Pass)
	}
	b.answers <- vetComparison
}

func newVetEngine(t *testing.T, b vet.Backend, maxRunning int) (*Engine, *fakeExec, *config.Config) {
	t.Helper()
	return newEngineWith(t, "10m", func(cfg *config.Config, opts *Options) {
		cfg.Vetting.MaxRunning = maxRunning
		opts.Vetter = &vet.Vetter{Backend: b, MaxInputBytes: 1 << 20, Timeout: time.Minute}
	})
}

// waitVet waits until the request's vet satisfies done.
func waitVet(t *testing.T, e *Engine, id string, done func(*vet.Result) bool) *vet.Result {
	t.Helper()
	ch := e.Subscribe()
	timeout := time.After(10 * time.Second)
	for {
		if v := view(t, e, id); v.Vet != nil && done(v.Vet) {
			return v.Vet
		}
		select {
		case <-ch:
		case <-timeout:
			t.Fatalf("the vet never got there: %+v", view(t, e, id).Vet)
		}
	}
}

func final(r *vet.Result) bool { return r.State.Final() }

func lsRequest() protocol.Request {
	return protocol.Request{Kind: protocol.KindExec, Argv: []string{"ls"}}
}

func TestApproveWaitsForTheVetter(t *testing.T) {
	b := newChanBackend()
	e, ex, _ := newVetEngine(t, b, 2)
	resp, _ := submit(t, e, lsRequest())
	sha := view(t, e, resp.ID).SHA256
	call := <-b.calls // the read pass is running
	if err := e.Approve(resp.ID, sha); !errors.Is(err, ErrVetPending) {
		t.Fatalf("approve while vetting: %v", err)
	}
	if v := view(t, e, resp.ID); v.Status != protocol.StatusPending || v.Vet.State != vet.Running {
		t.Fatalf("after a refused approval: %s, vet %s", v.Status, v.Vet.State)
	}
	if !strings.Contains(call.User, `[0] "ls"`) {
		t.Fatalf("the vetter didn't get the request's argv:\n%s", call.User)
	}
	b.answers <- vetAccount
	<-b.calls
	b.answers <- vetComparison
	res := waitVet(t, e, resp.ID, final)
	if res.State != vet.Done || res.Account.Summary != "VET-MARKER lists files" || res.Findings() != 1 {
		t.Fatalf("vet: %+v", res)
	}
	if err := e.ApproveUnvetted(resp.ID, sha); !errors.Is(err, ErrVetReported) {
		t.Fatalf("approving unvetted after the report: %v", err)
	}
	if err := e.Approve(resp.ID, sha); err != nil {
		t.Fatal(err)
	}
	<-ex.jobs
	if view(t, e, resp.ID).ApprovedBeforeVet {
		t.Fatal("an approval after the report counted as before it")
	}
}

func TestApproveUnvettedIsRecorded(t *testing.T) {
	b := newChanBackend()
	e, ex, cfg := newVetEngine(t, b, 2)
	resp, _ := submit(t, e, lsRequest())
	<-b.calls
	if err := e.ApproveUnvetted(resp.ID, view(t, e, resp.ID).SHA256); err != nil {
		t.Fatal(err)
	}
	<-ex.jobs
	if v := view(t, e, resp.ID); !v.ApprovedBeforeVet || v.Status != protocol.StatusRunning {
		t.Fatalf("after approving unvetted: %+v", v)
	}
	// The vet goes on to the end, for the record.
	b.answers <- vetAccount
	<-b.calls
	b.answers <- vetComparison
	waitVet(t, e, resp.ID, final)
	st, err := store.Open(cfg.Audit.DB)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	recs, err := st.Recent(context.Background(), 10)
	if err != nil || len(recs) != 1 || recs[0].Vet == nil {
		t.Fatalf("audit log: %+v %v", recs, err)
	}
	if v := recs[0].Vet; !v.ApprovedBefore || v.State != string(vet.Done) || v.SHA256 != view(t, e, resp.ID).SHA256 ||
		v.Model != "fake-model-1" || !strings.Contains(v.Result, "WARNING-MARKER") {
		t.Fatalf("stored vet: %+v", v)
	}
}

// The vetter's report goes to the operator only: an agent that saw it
// could rework its payload until it passed.
func TestVetNeverReachesTheAgent(t *testing.T) {
	b := newChanBackend()
	e, ex, cfg := newVetEngine(t, b, 2)
	resp, _ := submit(t, e, lsRequest())
	b.finish(t)
	waitVet(t, e, resp.ID, final)
	h := NewServer(e, cfg).srv.Handler
	get := func() string {
		req := httptest.NewRequest(http.MethodGet, "/v1/requests/"+resp.ID, nil)
		req.RemoteAddr = "127.0.0.1:5555"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Body.String()
	}
	if err := e.Approve(resp.ID, view(t, e, resp.ID).SHA256); err != nil {
		t.Fatal(err)
	}
	pending := get()
	<-ex.jobs
	ex.results <- sandbox.RunResult{Outcome: sandbox.OutcomeExited}
	waitFinal(t, e, resp.ID)
	for _, body := range []string{pending, get()} {
		if strings.Contains(body, "MARKER") || strings.Contains(body, "fake-model") {
			t.Fatalf("the agent's response carries the vet: %s", body)
		}
	}
}

func TestQueuedVetSkipsDecidedRequests(t *testing.T) {
	b := newChanBackend()
	e, _, _ := newVetEngine(t, b, 1)
	first, _ := submit(t, e, lsRequest())
	<-b.calls // the one slot is taken
	second, _ := submit(t, e, lsRequest())
	if v := view(t, e, second.ID); v.Vet == nil || v.Vet.State != vet.Queued {
		t.Fatalf("second vet: %+v", v.Vet)
	}
	if err := e.Deny(second.ID, "no"); err != nil {
		t.Fatal(err)
	}
	b.answers <- vetAccount
	<-b.calls
	b.answers <- vetComparison
	waitVet(t, e, first.ID, final)
	res := waitVet(t, e, second.ID, final)
	if res.State != vet.NotRun || res.Error != "the request was denied before the vetter started" {
		t.Fatalf("second vet: %+v", res)
	}
	select {
	case c := <-b.calls:
		t.Fatalf("the denied request was vetted: %s pass", c.Pass)
	default:
	}
}

func TestRefusedRequestIsNotVetted(t *testing.T) {
	e, _, _ := newVetEngine(t, newChanBackend(), 2)
	req := lsRequest()
	req.TimeoutSec = 99999
	resp, status := submit(t, e, req)
	if status != http.StatusUnprocessableEntity || view(t, e, resp.ID).Vet != nil {
		t.Fatalf("refused request: %d, vet %+v", status, view(t, e, resp.ID).Vet)
	}
}

// A broker that stops mid-vet leaves a vet nobody will finish: the next one
// settles it as failed, never as reported.
func TestInterruptedVetFailsOnRestart(t *testing.T) {
	b := newChanBackend()
	e, _, cfg := newVetEngine(t, b, 2)
	resp, _ := submit(t, e, lsRequest())
	<-b.calls
	st, err := store.Open(cfg.Audit.DB)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	e2, err := New(
		Options{Config: cfg, Store: st, Exec: newFakeExec(), Redactor: fakeRedactor{}, Analyzer: &analyze.Analyzer{}},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer e2.Shutdown(context.Background())
	if v := view(t, e2, resp.ID).Vet; v == nil || v.State != vet.Failed ||
		v.Error != "the broker stopped before the vetter reported" {
		t.Fatalf("after a restart: %+v", v)
	}
}

func TestShutdownStopsVets(t *testing.T) {
	b := newChanBackend()
	e, _, _ := newVetEngine(t, b, 2)
	resp, _ := submit(t, e, lsRequest())
	<-b.calls
	e.Shutdown(context.Background())
	if v := view(t, e, resp.ID).Vet; v.State != vet.Failed || v.Error != "the read pass failed: the broker stopped" {
		t.Fatalf("after shutdown: %+v", v)
	}
}
