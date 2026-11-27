package broker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jvinet/hangman/internal/analyze"
	"github.com/jvinet/hangman/internal/config"
	"github.com/jvinet/hangman/internal/protocol"
	"github.com/jvinet/hangman/internal/sandbox"
	"github.com/jvinet/hangman/internal/store"
)

// fakeExec holds each run until the test releases it, or until the run is
// killed.
type fakeExec struct {
	jobs    chan *sandbox.RunJob
	results chan sandbox.RunResult
}

func newFakeExec() *fakeExec {
	return &fakeExec{jobs: make(chan *sandbox.RunJob, 8), results: make(chan sandbox.RunResult, 8)}
}

func (f *fakeExec) Run(ctx context.Context, job *sandbox.RunJob) (sandbox.RunResult, error) {
	f.jobs <- job
	select {
	case r := <-f.results:
		return r, nil
	case <-ctx.Done():
		return sandbox.RunResult{Outcome: sandbox.OutcomeKilled}, nil
	}
}

func (f *fakeExec) Probe(context.Context, *sandbox.ProbeJob) (sandbox.ProbeResult, error) {
	return sandbox.ProbeResult{
		Programs: []string{"kubectl", "ls"},
		Paths:    map[string]string{"kubectl": "/usr/bin/kubectl"},
		Results: []sandbox.RunResult{
			{Outcome: sandbox.OutcomeExited, Stdout: []byte("Client Version: v1.37.2\n")},
			{Outcome: sandbox.OutcomeExited, Stdout: []byte("GNU bash, version 5.3\n")},
		},
	}, nil
}

type fakeRedactor struct{}

func (fakeRedactor) Redact(s string) (string, map[string]int) {
	n := strings.Count(s, "SECRET")
	if n == 0 {
		return s, nil
	}
	return strings.ReplaceAll(s, "SECRET", "[REDACTED:test]"), map[string]int{"test": n}
}

const testConfig = `
listen = "127.0.0.1:0"
[[allow]]
ip = "127.0.0.1"
host = "vm-dev"
[requests]
pending_ttl = "%TTL%"
timeout_max = "10m"
[execution]
run_as = ""
python = []
[[tools.featured]]
name = "kubectl"
version = ["kubectl", "version", "--client"]
`

func newEngine(t *testing.T, ttl string) (*Engine, *fakeExec, *config.Config) {
	t.Helper()
	return newEngineWith(t, ttl, nil)
}

// newEngineWith lets a test change the config and the options before the
// engine starts.
func newEngineWith(t *testing.T, ttl string, edit func(*config.Config, *Options)) (*Engine, *fakeExec, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "serve.toml")
	body := strings.ReplaceAll(testConfig, "%TTL%", ttl) + "[audit]\ndb = \"" + filepath.Join(dir, "audit.db") + "\"\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(cfg.Audit.DB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ex := newFakeExec()
	opts := Options{Config: cfg, Store: st, Exec: ex, Redactor: fakeRedactor{}, Analyzer: &analyze.Analyzer{}}
	if edit != nil {
		edit(cfg, &opts)
	}
	e, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Shutdown(context.Background()) })
	return e, ex, cfg
}

func submit(t *testing.T, e *Engine, req protocol.Request) (protocol.Response, int) {
	t.Helper()
	if req.ID == "" {
		req.ID = protocol.NewID()
	}
	if req.Description == "" {
		req.Description = "test"
	}
	raw, _ := json.Marshal(req)
	out, status := e.Submit(context.Background(), raw, "127.0.0.1", "vm-dev")
	resp, ok := out.(protocol.Response)
	if !ok {
		t.Fatalf("submit returned %#v (%d)", out, status)
	}
	return resp, status
}

func view(t *testing.T, e *Engine, id string) View {
	t.Helper()
	for _, v := range e.Snapshot() {
		if v.ID == id {
			return v
		}
	}
	t.Fatalf("no request %s", id)
	return View{}
}

func waitFinal(t *testing.T, e *Engine, id string) protocol.Response {
	t.Helper()
	resp, err := e.Wait(context.Background(), id, 10*time.Second)
	if err != nil || !resp.Status.Final() {
		t.Fatalf("not final: %+v %v", resp, err)
	}
	return resp
}

func TestApproveRunsTheReviewedBytes(t *testing.T) {
	e, ex, _ := newEngine(t, "10m")
	resp, status := submit(t, e, protocol.Request{Kind: protocol.KindExec, Argv: []string{"ls", "-la", "$HOME"}})
	if status != http.StatusAccepted || resp.Status != protocol.StatusPending || len(resp.Code) != 4 {
		t.Fatalf("got %+v %d", resp, status)
	}
	if err := e.Approve(resp.ID, strings.Repeat("0", 64)); err == nil {
		t.Fatal("approved with the wrong SHA-256")
	}
	v := view(t, e, resp.ID)
	if err := e.Approve(resp.ID, v.SHA256); err != nil {
		t.Fatal(err)
	}
	job := <-ex.jobs
	if strings.Join(job.Argv, " ") != "ls -la $HOME" || job.TimeoutSec != 300 {
		t.Fatalf("job = %+v", job)
	}
	ex.results <- sandbox.RunResult{Outcome: sandbox.OutcomeExited, ExitCode: 3, Stdout: []byte("a SECRET\n"), Stderr: []byte("e")}
	final := waitFinal(t, e, resp.ID)
	if n, ok := final.ExitStatus(); !ok || n != 3 || *final.Stdout != "a [REDACTED:test]\n" || len(final.Redactions) != 1 {
		t.Fatalf("final = %+v", final)
	}
	if err := e.Approve(resp.ID, v.SHA256); err == nil {
		t.Fatal("approved a finished request")
	}
}

// The review shows the timeout the job gets, the default included. After a
// restart it claims none for a request that gave no timeout of its own: the
// earlier broker's default isn't recorded, and this one's may differ.
func TestViewShowsTheTimeoutTheJobGets(t *testing.T) {
	e, ex, cfg := newEngine(t, "10m")
	byDefault, _ := submit(t, e, protocol.Request{Kind: protocol.KindExec, Argv: []string{"ls"}})
	own, _ := submit(t, e, protocol.Request{Kind: protocol.KindExec, Argv: []string{"ls"}, TimeoutSec: 90})
	for _, c := range []struct {
		id        string
		sec       int
		isDefault bool
	}{{byDefault.ID, 300, true}, {own.ID, 90, false}} {
		v := view(t, e, c.id)
		if v.TimeoutSec != c.sec || v.TimeoutIsDefault != c.isDefault {
			t.Fatalf("view: %ds, default %v; want %ds, %v", v.TimeoutSec, v.TimeoutIsDefault, c.sec, c.isDefault)
		}
		if err := e.Approve(c.id, v.SHA256); err != nil {
			t.Fatal(err)
		}
		if job := <-ex.jobs; job.TimeoutSec != v.TimeoutSec {
			t.Fatalf("the review showed %ds, the job got %ds", v.TimeoutSec, job.TimeoutSec)
		}
		ex.results <- sandbox.RunResult{Outcome: sandbox.OutcomeExited}
		waitFinal(t, e, c.id)
	}
	e.Shutdown(context.Background())
	st, err := store.Open(cfg.Audit.DB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	later, err := New(
		Options{Config: cfg, Store: st, Exec: newFakeExec(), Redactor: fakeRedactor{}, Analyzer: &analyze.Analyzer{}},
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { later.Shutdown(context.Background()) })
	if v := view(t, later, byDefault.ID); v.TimeoutSec != 0 || !v.TimeoutIsDefault {
		t.Errorf("after a restart, a request with no timeout shows %ds, default %v", v.TimeoutSec, v.TimeoutIsDefault)
	}
	if v := view(t, later, own.ID); v.TimeoutSec != 90 || v.TimeoutIsDefault {
		t.Errorf("after a restart, a request's own timeout shows as %ds, default %v", v.TimeoutSec, v.TimeoutIsDefault)
	}
}

func TestSignalLeavesRetcodeNull(t *testing.T) {
	e, ex, _ := newEngine(t, "10m")
	resp, _ := submit(t, e, protocol.Request{Kind: protocol.KindBash, Script: "kill -9 $$"})
	if err := e.Approve(resp.ID, view(t, e, resp.ID).SHA256); err != nil {
		t.Fatal(err)
	}
	<-ex.jobs
	ex.results <- sandbox.RunResult{Outcome: sandbox.OutcomeSignaled, Signal: "SIGKILL"}
	final := waitFinal(t, e, resp.ID)
	b, _ := json.Marshal(final)
	if !strings.Contains(string(b), `"retcode":null`) || final.Signal != "SIGKILL" {
		t.Fatalf("final = %s", b)
	}
}

func TestDenyCancelAndConflicts(t *testing.T) {
	e, _, _ := newEngine(t, "10m")
	a, _ := submit(t, e, protocol.Request{Kind: protocol.KindExec, Argv: []string{"ls"}})
	if err := e.Deny(a.ID, "check first"); err != nil {
		t.Fatal(err)
	}
	if r := waitFinal(t, e, a.ID); r.Status != protocol.StatusDenied || r.Reason != "check first" {
		t.Fatalf("got %+v", r)
	}
	if _, status := e.Cancel(context.Background(), a.ID); status != http.StatusConflict {
		t.Fatalf("cancel of a denied request: %d", status)
	}
	b, _ := submit(t, e, protocol.Request{Kind: protocol.KindExec, Argv: []string{"ls"}})
	if r, status := e.Cancel(context.Background(), b.ID); status != http.StatusOK || r.Status != protocol.StatusCanceled {
		t.Fatalf("cancel: %+v %d", r, status)
	}
	if err := e.Deny(b.ID, ""); err == nil {
		t.Fatal("denied a canceled request")
	}
}

func TestResubmitReturnsTheSameRequest(t *testing.T) {
	e, _, _ := newEngine(t, "10m")
	req := protocol.Request{ID: protocol.NewID(), Kind: protocol.KindExec, Argv: []string{"ls"}, Description: "x"}
	first, _ := submit(t, e, req)
	again, status := submit(t, e, req)
	if status != http.StatusOK || again.Code != first.Code || len(e.Snapshot()) != 1 {
		t.Fatalf("resubmit: %+v %d", again, status)
	}
}

func TestRefusedBeforeReview(t *testing.T) {
	e, _, _ := newEngine(t, "10m")
	built := e.Subscribe()
	e.RebuildManifest()
	for e.Manifest().Built == nil {
		<-built // a state: the build finished
	}
	cases := []struct {
		name string
		req  protocol.Request
		want string
	}{
		{"unknown program", protocol.Request{Kind: protocol.KindExec, Argv: []string{"kubectl2"}}, "not on a request's PATH"},
		{"timeout", protocol.Request{Kind: protocol.KindExec, Argv: []string{"ls"}, TimeoutSec: 3600}, "above the maximum"},
		{"python disabled", protocol.Request{Kind: protocol.KindPython, Script: "print(1)"}, "not enabled"},
		{
			"reserved aux name",
			protocol.Request{Kind: protocol.KindBash, Script: "ls", AuxFiles: []protocol.AuxFile{{Name: "script.sh"}}},
			"reserved",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, status := submit(t, e, tc.req)
			if status != http.StatusUnprocessableEntity || resp.Status != protocol.StatusRefused ||
				!strings.Contains(resp.Reason, tc.want) {
				t.Fatalf("got %+v %d", resp, status)
			}
		})
	}
	// A path is never checked: checking it would reveal which files exist.
	if resp, status := submit(
		t,
		e,
		protocol.Request{Kind: protocol.KindExec, Argv: []string{"/no/such/tool"}},
	); status != http.StatusAccepted {
		t.Fatalf("a path was refused: %+v", resp)
	}
}

func TestKillAndExpire(t *testing.T) {
	e, ex, _ := newEngine(t, "20ms")
	a, _ := submit(t, e, protocol.Request{Kind: protocol.KindExec, Argv: []string{"sleep", "60"}})
	if r := waitFinal(t, e, a.ID); r.Status != protocol.StatusExpired {
		t.Fatalf("got %+v, want expired", r)
	}
	e2, ex2, _ := newEngine(t, "10m")
	b, _ := submit(t, e2, protocol.Request{Kind: protocol.KindExec, Argv: []string{"sleep", "60"}})
	if err := e2.Approve(b.ID, view(t, e2, b.ID).SHA256); err != nil {
		t.Fatal(err)
	}
	<-ex2.jobs // running
	if err := e2.Kill(b.ID); err != nil {
		t.Fatal(err)
	}
	if r := waitFinal(t, e2, b.ID); r.Status != protocol.StatusFailed || r.Reason != "killed by the operator" {
		t.Fatalf("got %+v", r)
	}
	_ = ex
}

func TestHTTPAllowlistAndLimits(t *testing.T) {
	e, _, cfg := newEngine(t, "10m")
	h := NewServer(e, cfg).srv.Handler
	do := func(method, path, from, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.RemoteAddr = from
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := do("GET", "/v1/tools", "100.64.0.9:5555", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("outsider got %d", rec.Code)
	}
	if n, _ := e.Alerts(); n != 1 {
		t.Fatalf("rejected = %d", n)
	}
	big := `{"id":"` + protocol.NewID() + `","kind":"bash","description":"x","script":"` + strings.Repeat(
		"a",
		2<<20,
	) + `"}`
	if rec := do("POST", "/v1/requests", "127.0.0.1:5555", big); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("big body got %d", rec.Code)
	}
	if rec := do("POST", "/v1/requests", "127.0.0.1:5555", `{"id":1}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad body got %d", rec.Code)
	}
	if rec := do("POST", "/v1/approve", "127.0.0.1:5555", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("an approve route answered %d", rec.Code)
	}
}
