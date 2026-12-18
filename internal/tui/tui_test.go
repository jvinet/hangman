package tui

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/jvinet/hangman/internal/analyze"
	"github.com/jvinet/hangman/internal/broker"
	"github.com/jvinet/hangman/internal/config"
	"github.com/jvinet/hangman/internal/escape"
	"github.com/jvinet/hangman/internal/highlight"
	"github.com/jvinet/hangman/internal/protocol"
	"github.com/jvinet/hangman/internal/sandbox"
	"github.com/jvinet/hangman/internal/store"
	"github.com/jvinet/hangman/internal/vet"
)

// blockingExec never finishes a run unless it is killed.
type blockingExec struct{ started chan string }

func (b blockingExec) Run(ctx context.Context, job *sandbox.RunJob) (sandbox.RunResult, error) {
	b.started <- job.ID
	<-ctx.Done()
	return sandbox.RunResult{Outcome: sandbox.OutcomeKilled}, nil
}

func (blockingExec) Probe(context.Context, *sandbox.ProbeJob) (sandbox.ProbeResult, error) {
	return sandbox.ProbeResult{}, nil
}

type noRedact struct{}

func (noRedact) Redact(s string) (string, map[string]int) { return s, nil }

func newApp(t *testing.T) (*App, *broker.Engine, blockingExec) {
	t.Helper()
	return newAppWith(t, Info{RunAs: "ops"})
}

func newAppWith(t *testing.T, info Info) (*App, *broker.Engine, blockingExec) {
	t.Helper()
	return newAppVetted(t, info, nil)
}

// newAppVetted starts the console on an engine whose AI vetter uses b, or
// with vetting off when b is nil.
func newAppVetted(t *testing.T, info Info, b vet.Backend) (*App, *broker.Engine, blockingExec) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "serve.toml")
	cfgText := "listen = \"127.0.0.1:0\"\n[[allow]]\nip = \"127.0.0.1\"\nhost = \"vm-dev\"\n" +
		"[execution]\nrun_as = \"\"\n[audit]\ndb = \"" + filepath.Join(dir, "a.db") + "\"\n"
	if err := os.WriteFile(path, []byte(cfgText), 0o600); err != nil {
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
	ex := blockingExec{started: make(chan string, 4)}
	opts := broker.Options{Config: cfg, Store: st, Exec: ex, Redactor: noRedact{}, Analyzer: &analyze.Analyzer{}}
	if b != nil {
		opts.Vetter = &vet.Vetter{Backend: b, MaxInputBytes: 1 << 20, Timeout: time.Minute}
	}
	e, err := broker.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Shutdown(context.Background()) })
	info.Listen = cfg.Listen
	a := New(e, info)
	a.Update(tea.WindowSizeMsg{Width: 160, Height: 50})
	return a, e, ex
}

func press(a *App, keys ...tea.KeyPressMsg) {
	for _, k := range keys {
		a.Update(k)
	}
}

var (
	enter = tea.KeyPressMsg{Code: tea.KeyEnter}
	tab   = tea.KeyPressMsg{Code: tea.KeyTab}
)

func submitTo(t *testing.T, e *broker.Engine) string {
	t.Helper()
	req := protocol.Request{ID: protocol.NewID(), Kind: protocol.KindExec, Description: "list", Argv: []string{"ls"}}
	raw, _ := json.Marshal(req)
	if _, status := e.Submit(context.Background(), raw, "127.0.0.1", "vm-dev"); status != 202 {
		t.Fatalf("submit: %d", status)
	}
	return req.ID
}

func status(e *broker.Engine, id string) protocol.Status {
	for _, v := range e.Snapshot() {
		if v.ID == id {
			return v.Status
		}
	}
	return ""
}

// Focus never starts on Approve, so a double Enter can't approve a request.
func TestDoubleEnterNeverApproves(t *testing.T) {
	a, e, ex := newApp(t)
	id := submitTo(t, e)
	a.Update(changedMsg{})
	press(a, enter)
	if a.item == nil || a.item.buttons[a.item.focus] != btnClose {
		t.Fatalf("the item view did not open on Close: %+v", a.item)
	}
	press(a, enter)
	if a.item != nil || status(e, id) != protocol.StatusPending {
		t.Fatalf("a double Enter changed the request: %s", status(e, id))
	}
	press(a, enter, tab, tab)
	if a.item.buttons[a.item.focus] != btnApprove {
		t.Fatalf("focus = %s", a.item.buttons[a.item.focus])
	}
	press(a, enter)
	if got := <-ex.started; got != id || status(e, id) != protocol.StatusRunning {
		t.Fatalf("approve did not run the request: %s", status(e, id))
	}
}

// A in a review does what Approve does, and only there: in the request list,
// and on a request that is no longer pending, it does nothing.
func TestAApproves(t *testing.T) {
	a, e, ex := newApp(t)
	id := submitTo(t, e)
	a.Update(changedMsg{})
	press(a, char('A'))
	if status(e, id) != protocol.StatusPending || a.item != nil || a.flash != "" {
		t.Fatalf("A in the list: %s, review open %v, status line %q", status(e, id), a.item != nil, a.flash)
	}
	press(a, enter, char('A'))
	if s := status(e, id); s != protocol.StatusRunning {
		t.Fatalf("A in the review left the request %s", s)
	}
	if got := <-ex.started; got != id {
		t.Fatalf("started %s", got)
	}
	code := a.find(id).Code
	if a.item != nil || a.flash != "approved "+code {
		t.Fatalf("after A: review open %v, status line %q", a.item != nil, a.flash)
	}
	a.Update(changedMsg{})
	a.flash = ""
	press(a, enter, char('A'))
	if a.item == nil || a.modal.Active() || a.flash != "" || status(e, id) != protocol.StatusRunning {
		t.Fatalf("A on a running request: review open %v, question %v, status line %q, %s",
			a.item != nil, a.modal.Active(), a.flash, status(e, id))
	}
}

func TestReviewShowsEscapedPayload(t *testing.T) {
	a, e, _ := newApp(t)
	req := protocol.Request{
		ID:          protocol.NewID(),
		Kind:        protocol.KindBash,
		Description: "fine\x1b[2J",
		Script:      "echo safe\rrm -rf /tmp/x\n",
	}
	raw, _ := json.Marshal(req)
	e.Submit(context.Background(), raw, "127.0.0.1", "vm-dev")
	a.Update(changedMsg{})
	press(a, enter)
	body := a.item.vp.GetContent()
	plain := ansi.Strip(body)
	for _, want := range []string{`fine\x1b[2J`, `echo safe\rrm -rf /tmp/x`, "carriage returns"} {
		if !strings.Contains(plain, want) {
			t.Errorf("review lacks %q", want)
		}
	}
	if strings.Contains(body, "\x1b[2J") || strings.Contains(body, "\r") {
		t.Error("raw control bytes reached the screen")
	}
}

// The machine agents work on can be called anything, so the review says
// where the output went by the host name the allowlist gives the request.
func TestReviewNamesTheRequestsHost(t *testing.T) {
	a, _, _ := newApp(t)
	code := 0
	v := &broker.View{
		Code: "ABCD", Kind: protocol.KindExec, Status: protocol.StatusCompleted, Host: "pp-dev",
		RemoteIP: "127.0.0.1", Argv: []string{"ls"},
		Outcome: &broker.Outcome{Retcode: &code, Stdout: "out\n", Stderr: "err\n"},
	}
	plain := ansi.Strip(a.itemBody(v, 100))
	for _, want := range []string{"STDOUT — as returned to pp-dev", "STDERR — as returned to pp-dev"} {
		if !strings.Contains(plain, want) {
			t.Errorf("review lacks %q", want)
		}
	}
	if strings.Contains(plain, "vm-dev") {
		t.Errorf("the review names vm-dev, which is not this request's host:\n%s", plain)
	}
}

// A command hangman stopped, or never started, has no exit status. The
// OUTCOME row is where the operator looks for one, so it says why there is
// none, not only how long the command ran. The reason can quote an error
// that names the agent's program, so it is escaped there as at the top.
func TestOutcomeSaysWhyThereIsNoExitCode(t *testing.T) {
	a, _, _ := newApp(t)
	start := time.Date(2026, 12, 18, 15, 29, 46, 0, time.UTC)
	code := 3
	for _, c := range []struct {
		name    string
		status  protocol.Status
		reason  string
		outcome broker.Outcome
		ran     time.Duration // 0: it never started
		want    string
	}{
		{
			"exited", protocol.StatusCompleted, "",
			broker.Outcome{Retcode: &code},
			1500 * time.Millisecond, "exit 3 · ran 1.5s",
		},
		{
			"signaled", protocol.StatusCompleted, "",
			broker.Outcome{Signal: "SIGKILL"},
			1500 * time.Millisecond, "ended by SIGKILL · ran 1.5s",
		},
		{
			"timed out", protocol.StatusFailed, "timed out after 5m0s",
			broker.Outcome{Stdout: "partial\n"},
			5*time.Minute + 150*time.Millisecond, "timed out after 5m0s · no exit code · ran 5m0.15s",
		},
		{
			"killed", protocol.StatusFailed, "killed by the operator",
			broker.Outcome{},
			12 * time.Second, "killed by the operator · no exit code · ran 12s",
		},
		{
			"never started", protocol.StatusFailed, "killed by the operator before it started",
			broker.Outcome{},
			0, "killed by the operator before it started · no exit code",
		},
		{
			"escaped", protocol.StatusFailed, "could not run the command: \x1b[2Jboom",
			broker.Outcome{},
			0, `could not run the command: \x1b[2Jboom · no exit code`,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := &broker.View{
				Code: "ABCD", Kind: protocol.KindBash, Status: c.status, Reason: c.reason,
				Host: "host-1", Script: "true\n", Outcome: &c.outcome,
			}
			if c.ran > 0 {
				v.StartedAt, v.FinishedAt = start, start.Add(c.ran)
			}
			body := a.itemBody(v, 100)
			if got := outcomeRow(t, body); got != c.want {
				t.Errorf("OUTCOME row %q, want %q", got, c.want)
			}
			if strings.Contains(body, "\x1b[2J") {
				t.Error("raw control bytes reached the screen")
			}
		})
	}
}

// outcomeRow is the row under the review's OUTCOME heading, without colors.
func outcomeRow(t *testing.T, body string) string {
	t.Helper()
	lines := strings.Split(ansi.Strip(body), "\n")
	for i, l := range lines[:len(lines)-1] {
		if strings.TrimSpace(l) == "OUTCOME" {
			return strings.TrimSpace(lines[i+1])
		}
	}
	t.Fatalf("the review has no OUTCOME heading:\n%s", ansi.Strip(body))
	return ""
}

// The review's status is green while a request runs, the color the list
// gives a running request's row, and a completed one is not.
func TestReviewStatusIsGreenWhileRunning(t *testing.T) {
	a, _, _ := newApp(t)
	green := screenCells(a.st.good.Render("x"))[0].fg
	statusFG := func(s protocol.Status) string {
		v := &broker.View{Code: "ABCD", Kind: protocol.KindExec, Status: s, Host: "pp-dev"}
		line := strings.Split(a.itemBody(v, 100), "\n")[0]
		at := strings.Index(ansi.Strip(line), string(s))
		return screenCells(line)[len([]rune(ansi.Strip(line)[:at]))].fg
	}
	if got := statusFG(protocol.StatusRunning); got != green {
		t.Errorf("a running request's status is %q, want green %q", got, green)
	}
	if got := statusFG(protocol.StatusCompleted); got == green {
		t.Errorf("a completed request's status is green %q too", got)
	}
}

// The review says how long a request may run, the default included, written
// the way hangman tools writes the limits.
func TestReviewShowsTheTimeout(t *testing.T) {
	a, e, _ := newApp(t)
	submitTo(t, e)
	a.Update(changedMsg{})
	press(a, enter)
	if got := timeoutLine(a.item.vp.GetContent()); got != "TIMEOUT    5m  (the default)" {
		t.Errorf("a request with no timeout of its own: %q", got)
	}
	for _, c := range []struct {
		want string
		v    broker.View
	}{
		{"TIMEOUT    1m30s", broker.View{TimeoutSec: 90}},
		{"TIMEOUT    1h", broker.View{TimeoutSec: 3600}},
		{"TIMEOUT    an earlier broker's default  (not recorded)", broker.View{TimeoutIsDefault: true}},
	} {
		v := c.v
		v.Code, v.Kind, v.Status, v.Argv = "ABCD", protocol.KindExec, protocol.StatusDenied, []string{"ls"}
		if got := timeoutLine(a.itemBody(&v, 100)); got != c.want {
			t.Errorf("got %q, want %q", got, c.want)
		}
	}
}

// The review starts with the request's own facts, under its status and with
// no heading: where it came from, the session, the timeout and the SHA-256
// the approval binds to. The first rule comes after them, then DESCRIPTION.
// What the status line needs said, the warning or the reason, stays right
// under it.
func TestReviewStartsWithTheRequestsFacts(t *testing.T) {
	a, _, _ := newApp(t)
	for _, c := range []struct {
		status protocol.Status
		reason string
		want   []string
	}{
		{protocol.StatusPending, "", []string{"ABCD", "⚠", "FROM", "SESSION", "TIMEOUT", "SHA-256"}},
		{protocol.StatusDenied, "not now", []string{"ABCD", "REASON", "FROM", "SESSION", "TIMEOUT", "SHA-256"}},
	} {
		v := &broker.View{
			Code: "ABCD", Kind: protocol.KindExec, Status: c.status, Reason: c.reason, Argv: []string{"ls"},
			Host: "pp-dev", RemoteIP: "100.64.0.2", SHA256: strings.Repeat("e7", 32), TimeoutSec: 300,
			Session: &protocol.Session{Name: "work", Harness: "claude-code", ID: "s1"}, Description: "list",
		}
		lines := strings.Split(ansi.Strip(a.itemBody(v, 120)), "\n")
		var top []string
		rule := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "─") })
		if rule < 0 {
			t.Fatalf("%s: the review has no rule:\n%s", c.status, strings.Join(lines, "\n"))
		}
		for _, l := range lines[:rule] {
			if f := strings.Fields(l); len(f) > 0 {
				top = append(top, f[0])
			}
		}
		if !slices.Equal(top, c.want) {
			t.Errorf("%s: above the first rule, rows start %q, want %q", c.status, top, c.want)
		}
		if rule+2 >= len(lines) || !strings.HasPrefix(lines[rule+2], "DESCRIPTION") {
			t.Errorf("%s: DESCRIPTION doesn't follow the first rule:\n%s", c.status, strings.Join(lines, "\n"))
		}
	}
}

func timeoutLine(body string) string {
	for _, l := range strings.Split(ansi.Strip(body), "\n") {
		if strings.HasPrefix(l, "TIMEOUT") {
			return strings.TrimRight(l, " ")
		}
	}
	return ""
}

// :clear takes off the list what it shows as finished, and nothing else: a
// request that ended since the last redraw stays until the operator has
// seen how it ended. The broker keeps every request, so an agent can still
// fetch a cleared one's result.
func TestClearTakesOffWhatTheListShowsFinished(t *testing.T) {
	a, e, ex := newApp(t)
	pending, denied, running := submitTo(t, e), submitTo(t, e), submitTo(t, e)
	if err := e.Deny(denied, "no"); err != nil {
		t.Fatal(err)
	}
	for _, v := range e.Snapshot() {
		if v.ID == running {
			if err := e.Approve(running, v.SHA256); err != nil {
				t.Fatal(err)
			}
		}
	}
	<-ex.started
	a.Update(changedMsg{})
	press(a, char('G'), enter) // finished requests come last: this is the denied one
	if a.item == nil || a.item.id != denied {
		t.Fatal("the review didn't open on the denied request")
	}
	// The running request ends, and the list hasn't redrawn since.
	if err := e.Kill(running); err != nil {
		t.Fatal(err)
	}
	if resp, err := e.Wait(context.Background(), running, 10*time.Second); err != nil || !resp.Status.Final() {
		t.Fatalf("the killed request didn't end: %+v %v", resp, err)
	}

	command(t, a, commandClear)
	if got, want := listed(a), sorted(pending, running); !slices.Equal(got, want) {
		t.Errorf("after :clear the list holds %v, want %v", got, want)
	}
	if !strings.Contains(a.flash, "cleared 1 finished") {
		t.Errorf("flash = %q", a.flash)
	}
	if a.item != nil {
		t.Error("the review of a cleared request is still open")
	}
	if resp, err := e.Wait(context.Background(), denied, 0); err != nil || resp.Status != protocol.StatusDenied {
		t.Errorf("an agent asking for the cleared request got %+v %v", resp, err)
	}

	command(t, a, commandClear)
	if got := listed(a); !slices.Equal(got, []string{pending}) {
		t.Errorf("the second :clear left %v, want the pending request alone", got)
	}
	if f := frame(a); !strings.Contains(f, "requests[1]") {
		t.Errorf("the list's title doesn't count 1 request:\n%s", f)
	}
	command(t, a, commandClear)
	if !strings.Contains(a.flash, "nothing to clear") {
		t.Errorf("a :clear with nothing finished flashed %q", a.flash)
	}

	if err := e.Deny(pending, "no"); err != nil {
		t.Fatal(err)
	}
	a.Update(changedMsg{})
	command(t, a, commandClear)
	if f := frame(a); !strings.Contains(f, "no open requests: waiting for agents") {
		t.Errorf("an empty list after :clear doesn't say that none are open:\n%s", f)
	}
}

func listed(a *App) []string {
	ids := make([]string, len(a.rows))
	for i, r := range a.rows {
		ids[i] = r.ID
	}
	return sorted(ids...)
}

func sorted(ids ...string) []string {
	slices.Sort(ids)
	return ids
}

// An aux file's name comes from vm-dev and is escaped like everything else.
func TestReviewEscapesAuxFileNames(t *testing.T) {
	a, e, _ := newApp(t)
	req := protocol.Request{
		ID: protocol.NewID(), Kind: protocol.KindBash, Description: "name", Script: "true\n",
		AuxFiles: []protocol.AuxFile{{Name: "a\x1b[2Jb\u202e.sql", Body: "SELECT 1;\n"}},
	}
	raw, _ := json.Marshal(req)
	if _, status := e.Submit(context.Background(), raw, "127.0.0.1", "vm-dev"); status != 202 {
		t.Fatalf("submit: %d", status)
	}
	a.Update(changedMsg{})
	press(a, enter)
	body := a.item.vp.GetContent()
	if strings.Contains(body, "\x1b[2J") || strings.Contains(body, "\u202e") {
		t.Fatal("raw control characters in an aux file name reached the screen")
	}
	if plain := ansi.Strip(body); !strings.Contains(plain, `AUX FILE a\x1b[2Jb<U+202E>.sql`) {
		t.Fatal("the review doesn't show the aux file name escaped")
	}
}

// The description is prose, so it wraps after a space: a word that doesn't
// fit starts the next row whole. An argument is the payload, so it wraps by
// the cell, each row full before the next starts, as a script's lines do.
func TestReviewWrapsTheDescriptionAtSpaces(t *testing.T) {
	a, _, _ := newApp(t)
	desc := "Exec into the running etl pod (ingestion) and run a read-only Python check with the pod's " +
		"own settings: ONE token request and ONE page of size 1. Prints only the key size, the token's " +
		"scopes, lifetime and audience, and the page's status and count; never the key, client id or " +
		"token; writes nothing. Skips itself if the container has under 512Mi of memory headroom."
	v := &broker.View{
		Code: "ABCD", Kind: protocol.KindExec, Status: protocol.StatusPending, Host: "pp-dev",
		Description: desc, Argv: []string{"echo", strings.Repeat("abc ", 30)},
	}
	const width = 60
	lines := strings.Split(ansi.Strip(a.itemBody(v, width)), "\n")
	// The description is quoted: its rows sit beside the bar, 4 cells in.
	rows := rowsUnder(t, lines, "DESCRIPTION", "  ┃ ")
	if len(rows) < 3 {
		t.Fatalf("the description fills %d rows, want it wrapped onto 3 or more: %q", len(rows), rows)
	}
	if got := strings.Join(rows, ""); got != desc {
		t.Fatalf("the description's rows join to\n%q, want\n%q", got, desc)
	}
	for i, row := range rows {
		if w := ansi.StringWidth(row); w > width-4 {
			t.Errorf("row %d is %d cells, wider than %d: %q", i, w, width-4, row)
		}
		if i == len(rows)-1 {
			break
		}
		if !strings.HasSuffix(row, " ") {
			t.Errorf("row %d breaks inside a word: %q, then %q", i, row, rows[i+1])
		}
		if next, _, _ := strings.Cut(rows[i+1], " "); ansi.StringWidth(row)+len(next) < width-4 {
			t.Errorf("row %d ends early: %q, and %q fits on it", i, row, next)
		}
	}
	args := rowsUnder(t, lines, "COMMAND", "  ")
	if len(args) < 2 || ansi.StringWidth(args[1]) != width-2 {
		t.Errorf("an argument's first row isn't full, %d cells wide: %q", width-2, args)
	}
}

// rowsUnder returns the rows below the heading that starts with heading, up
// to the next blank line, each without the margin it must start with.
func rowsUnder(t *testing.T, lines []string, heading, margin string) []string {
	t.Helper()
	for i, l := range lines {
		if !strings.HasPrefix(l, heading) {
			continue
		}
		var rows []string
		for _, row := range lines[i+1:] {
			if row == "" {
				break
			}
			text, ok := strings.CutPrefix(row, margin)
			if !ok {
				t.Fatalf("a row under %s doesn't start with %q: %q", heading, margin, row)
			}
			rows = append(rows, text)
		}
		return rows
	}
	t.Fatalf("no %s heading in the review:\n%s", heading, strings.Join(lines, "\n"))
	return nil
}

func TestWrapRunsKeepsMarkers(t *testing.T) {
	segs, _ := escape.Line("abcdefgh\x1bijkl")
	rows := wrapRuns(runs(segs, highlight.Plain), 8)
	if len(rows) != 2 || !rows[1][0].escaped || rows[1][0].text != `\x1b` {
		t.Fatalf("rows = %+v", rows)
	}
}

// The review's "received … ago" counts up while it stays open, with no
// vetter or running command to redraw it; it used to stay at the age the
// review opened with.
func TestReviewAgeCountsUp(t *testing.T) {
	a, e, _ := newApp(t)
	id := submitTo(t, e)
	received := viewOf(t, e, id).ReceivedAt
	now := received.Add(time.Second)
	a.now = func() time.Time { return now }
	a.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	a.Update(changedMsg{})
	press(a, enter)
	ago := func() string {
		first, _, _ := strings.Cut(ansi.Strip(a.item.vp.GetContent()), "\n")
		_, rest, _ := strings.Cut(first, "(")
		return rest
	}
	for _, step := range []struct {
		after time.Duration
		want  string
	}{{time.Second, "1s ago)"}, {35 * time.Second, "35s ago)"}, {3 * time.Minute, "3m ago)"}} {
		now = received.Add(step.after)
		a.Update(tickMsg(now))
		if got := ago(); got != step.want {
			t.Fatalf("%s after it arrived, the review says %q, want %q", step.after, got, step.want)
		}
	}
	if !strings.Contains(frame(a), "(3m ago)") {
		t.Fatalf("the screen doesn't show the new age:\n%s", frame(a))
	}
}

// The review takes the request list's place, in a box the list's size, so
// none of the list shows beside it. It used to sit three cells inside the
// list's box, which left the first character of each request's code in a
// column beside a script's line numbers, and the … of each cut description
// in a column on the right.
func TestReviewTakesTheListsPlace(t *testing.T) {
	a, e, _ := newApp(t)
	for range 8 {
		submitTo(t, e)
	}
	a.Update(changedMsg{})
	a.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	press(a, enter)
	_, h := a.contentSize()
	rows := strings.Split(ansi.Strip(a.content()), "\n")
	if len(rows) != h+2 {
		t.Fatalf("the review is %d rows, and the content box %d", len(rows), h+2)
	}
	// The review's own top border spans the box, with its title and no
	// other box's corner: every cell under it, to its bottom border, is the
	// review's.
	if top := rows[0]; !strings.Contains(top, "review "+a.item.code) || strings.Count(top, "╭") != 1 {
		t.Errorf("the top row isn't the review's border alone: %q", top)
	}
	for i, row := range rows {
		edges := "││"
		switch i {
		case 0:
			edges = "╭╮"
		case len(rows) - 1:
			edges = "╰╯"
		}
		r := []rune(row)
		if ansi.StringWidth(row) != a.width || string(r[0])+string(r[len(r)-1]) != edges {
			t.Errorf("row %d isn't the review's, edge to edge: %q", i, row)
		}
	}
}

// While a review is open, [*] leads its title whenever another request is
// pending, the asterisk in the pending yellow: the review hides the list,
// whose title counts them, and ctrl-e hides the header, which counts them
// too. The request under review doesn't count, pending or not.
func TestReviewTitleMarksOtherPendingRequests(t *testing.T) {
	a, e, _ := newApp(t)
	first := submitTo(t, e)
	a.Update(changedMsg{})
	a.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	press(a, enter, ctrlE)
	if a.item == nil || a.item.id != first || !a.chrome.HeaderHidden {
		t.Fatal("the first request's review isn't open with the header hidden")
	}
	title := "requests › review " + a.item.code
	yellow := screenCells(a.st.warn.Render("*"))[0].fg
	check := func(when string, want bool) {
		t.Helper()
		a.Update(changedMsg{})
		f := frame(a)
		if !strings.Contains(f, title) {
			t.Fatalf("%s: the screen has no title %q:\n%s", when, title, f)
		}
		if got := strings.Contains(f, "[*] "+title); got != want {
			t.Errorf("%s: [*] leads the title: %v, want %v:\n%s", when, got, want, f)
		}
		top := screenCells(strings.Split(a.content(), "\n")[0])
		if i := slices.IndexFunc(top, func(c screenCell) bool { return c.text == "*" }); i >= 0 && top[i].fg != yellow {
			t.Errorf("%s: the asterisk is %q, not the pending yellow %q", when, top[i].fg, yellow)
		}
	}
	check("with only the request under review pending", false)
	second := submitTo(t, e)
	check("once a second request arrives", true)
	if err := e.Deny(first, "no"); err != nil {
		t.Fatal(err)
	}
	check("once the request under review is denied", true)
	if err := e.Deny(second, "no"); err != nil {
		t.Fatal(err)
	}
	check("once the second is denied too", false)
}
