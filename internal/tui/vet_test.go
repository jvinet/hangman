package tui

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/jvinet/hangman/internal/broker"
	"github.com/jvinet/hangman/internal/escape"
	"github.com/jvinet/hangman/internal/protocol"
	"github.com/jvinet/hangman/internal/vet"
)

// chanBackend hands each call to the test and answers with what the test
// sends back, or fails when the vet's context ends.
type chanBackend struct {
	calls   chan string
	answers chan string
}

func newChanBackend() *chanBackend {
	return &chanBackend{calls: make(chan string, 8), answers: make(chan string, 8)}
}

func (b *chanBackend) Name() string  { return "fake" }
func (b *chanBackend) Model() string { return "fake-model" }

func (b *chanBackend) Complete(ctx context.Context, c *vet.Call) (*vet.Answer, error) {
	b.calls <- c.Pass
	select {
	case text := <-b.answers:
		return &vet.Answer{Text: text, Model: "fake-model-1"}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func vettedApp(t *testing.T) (*App, *broker.Engine, blockingExec, *chanBackend) {
	t.Helper()
	b := newChanBackend()
	a, e, ex := newAppVetted(t, Info{RunAs: "ops", Vetter: "fake-model at test"}, b)
	return a, e, ex, b
}

func viewOf(t *testing.T, e *broker.Engine, id string) broker.View {
	t.Helper()
	for _, v := range e.Snapshot() {
		if v.ID == id {
			return v
		}
	}
	t.Fatalf("no request %s", id)
	return broker.View{}
}

// waitVetFinal waits until the request's vet has ended.
func waitVetFinal(t *testing.T, e *broker.Engine, id string) {
	t.Helper()
	ch := e.Subscribe()
	timeout := time.After(10 * time.Second)
	for {
		if v := viewOf(t, e, id); v.Vet != nil && v.Vet.State.Final() {
			return
		}
		select {
		case <-ch:
		case <-timeout:
			t.Fatal("the vet never ended")
		}
	}
}

// Approve waits for the vetter: pressed while it reads, by its button or by
// A, it asks first, with focus on Cancel, so pressing it twice can't approve
// past the question: a second Enter answers Cancel, and the question ignores
// a second A.
func TestApproveWhileVettingAsksFirst(t *testing.T) {
	for _, c := range []struct {
		name    string
		approve []tea.KeyPressMsg // from a review just opened
		again   []tea.KeyPressMsg // after the question was answered Cancel
	}{
		{"the button", []tea.KeyPressMsg{tab, tab, enter}, []tea.KeyPressMsg{enter}},
		{"A", []tea.KeyPressMsg{char('A')}, []tea.KeyPressMsg{char('A')}},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, e, ex, b := vettedApp(t)
			id := submitTo(t, e)
			<-b.calls // the read pass is running
			a.Update(changedMsg{})
			press(a, enter)
			press(a, c.approve...)
			if !a.modal.Active() || a.modal.OKFocused() {
				t.Fatalf("approving while vetting: modal %v, OK focused %v", a.modal.Active(), a.modal.OKFocused())
			}
			press(a, c.approve[len(c.approve)-1])
			if status(e, id) != protocol.StatusPending {
				t.Fatalf("pressing it twice approved past the question: %s", status(e, id))
			}
			if a.modal.Active() {
				press(a, enter) // on Cancel
			}
			if a.modal.Active() || status(e, id) != protocol.StatusPending {
				t.Fatalf("Enter on the question approved: %s", status(e, id))
			}
			press(a, c.again...) // ask again, and this time say yes
			press(a, tab, enter)
			if got := <-ex.started; got != id {
				t.Fatalf("started %s", got)
			}
			if v := viewOf(t, e, id); !v.ApprovedBeforeVet || v.Status != protocol.StatusRunning || a.item != nil {
				t.Fatalf("after approving unvetted: %s, before vet %v", v.Status, v.ApprovedBeforeVet)
			}
		})
	}
}

// A report that arrives while the operator sits on Approve sends focus back
// to Close: they haven't seen it yet.
func TestReportSendsFocusBackToClose(t *testing.T) {
	a, e, _, b := vettedApp(t)
	id := submitTo(t, e)
	<-b.calls
	a.Update(changedMsg{})
	press(a, enter, tab, tab)
	b.answers <- `{"summary": "lists files", "effects": [], "decoded": [],
		"warnings": [{"where": "argv", "text": "WARNING-MARKER"}]}`
	<-b.calls
	b.answers <- `{"mismatches": [], "deny": false, "deny_reason": ""}`
	waitVetFinal(t, e, id)
	a.Update(changedMsg{})
	if a.item.buttons[a.item.focus] != btnClose || !strings.Contains(a.flash, "focus is back on Close") {
		t.Fatalf("focus = %s, flash %q", a.item.buttons[a.item.focus], a.flash)
	}
	if !strings.Contains(ansi.Strip(a.item.vp.GetContent()), "WARNING-MARKER") {
		t.Fatal("the review didn't redraw with the report")
	}
	press(a, enter)
	if a.item != nil || status(e, id) != protocol.StatusPending {
		t.Fatalf("Enter after the report: %s", status(e, id))
	}
}

// finishVet answers both of the AI vetter's passes on a request whose read
// pass is running, with nothing to deny, and waits until the vet has ended.
func finishVet(t *testing.T, e *broker.Engine, b *chanBackend, id string) {
	t.Helper()
	b.answers <- `{"summary": "lists files", "effects": [], "decoded": [],
		"warnings": [{"where": "argv", "text": "WARNING-MARKER"}]}`
	<-b.calls
	b.answers <- `{"mismatches": [], "deny": false, "deny_reason": ""}`
	waitVetFinal(t, e, id)
}

// wantStarted checks that the request is running, approved, and that the
// executor started it.
func wantStarted(t *testing.T, e *broker.Engine, ex blockingExec, id string) {
	t.Helper()
	if s := status(e, id); s != protocol.StatusRunning {
		t.Fatalf("the request is %s, want %s", s, protocol.StatusRunning)
	}
	if got := <-ex.started; got != id {
		t.Fatalf("started %s, want %s", got, id)
	}
}

// A report drawn after the operator's last key in the review stops the
// first A after it, as it sends focus on Approve back to Close: that A may
// have been meant for before the report, to ask about approving unvetted.
// The next A approves, and so does an A after any other key, an A in a
// review opened after the report, and an A after answering a question asked
// over the review.
func TestFirstAAfterAReportApprovesNothing(t *testing.T) {
	// reported opens a review while the vetter reads, then draws its report.
	reported := func(t *testing.T) (*App, *broker.Engine, blockingExec, string) {
		t.Helper()
		a, e, ex, b := vettedApp(t)
		id := submitTo(t, e)
		<-b.calls
		a.Update(changedMsg{})
		press(a, enter)
		finishVet(t, e, b, id)
		a.Update(changedMsg{})
		if !strings.Contains(ansi.Strip(a.item.vp.GetContent()), "WARNING-MARKER") {
			t.Fatal("the review didn't redraw with the report")
		}
		return a, e, ex, id
	}

	t.Run("A twice", func(t *testing.T) {
		a, e, ex, id := reported(t)
		code := viewOf(t, e, id).Code
		press(a, char('A'))
		if want := "not approved: the AI vetter just reported on " + code; status(e, id) != protocol.StatusPending ||
			a.item == nil || a.modal.Active() || a.flash != want {
			t.Fatalf("the first A after the report: %s, review open %v, question %v, status line %q, want %q",
				status(e, id), a.item != nil, a.modal.Active(), a.flash, want)
		}
		press(a, char('A'))
		wantStarted(t, e, ex, id)
		if a.item != nil || a.flash != "approved "+code {
			t.Fatalf("after the second A: review open %v, status line %q", a.item != nil, a.flash)
		}
	})

	t.Run("another key, then A", func(t *testing.T) {
		a, e, ex, id := reported(t)
		press(a, char('j'), char('A'))
		wantStarted(t, e, ex, id)
	})

	t.Run("a review opened after the report", func(t *testing.T) {
		a, e, ex, b := vettedApp(t)
		id := submitTo(t, e)
		<-b.calls
		finishVet(t, e, b, id)
		a.Update(changedMsg{})
		press(a, enter, char('A'))
		wantStarted(t, e, ex, id)
	})

	t.Run("the report under the question", func(t *testing.T) {
		a, e, ex, b := vettedApp(t)
		id := submitTo(t, e)
		<-b.calls
		a.Update(changedMsg{})
		press(a, enter, char('A'))
		finishVet(t, e, b, id)
		a.Update(changedMsg{})
		if !a.modal.Active() {
			t.Fatal("the report closed the question")
		}
		press(a, tab, enter) // approve unvetted: the broker refuses, the vetter has reported
		if status(e, id) != protocol.StatusPending || !strings.Contains(a.flash, broker.ErrVetReported.Error()) {
			t.Fatalf("approving unvetted after the report: %s, status line %q", status(e, id), a.flash)
		}
		press(a, char('A'))
		wantStarted(t, e, ex, id)
	})
}

// reviewDenied returns a console with its review open on a pending request
// that the AI vetter recommended denying, for reason.
func reviewDenied(t *testing.T, reason string) (*App, *broker.Engine, string) {
	t.Helper()
	a, e, _, b := vettedApp(t)
	id := submitTo(t, e)
	<-b.calls
	b.answers <- `{"summary": "lists files", "effects": [], "decoded": [], "warnings": []}`
	answer, err := json.Marshal(map[string]any{"mismatches": []any{}, "deny": true, "deny_reason": reason})
	if err != nil {
		t.Fatal(err)
	}
	<-b.calls
	b.answers <- string(answer)
	waitVetFinal(t, e, id)
	a.Update(changedMsg{})
	press(a, enter)
	wantView(t, a, "review")
	return a, e, id
}

// response is what the agent gets for a request now.
func response(t *testing.T, e *broker.Engine, id string) protocol.Response {
	t.Helper()
	resp, err := e.Wait(t.Context(), id, 0)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// D denies with the AI vetter's reason, the one the review shows beside ✗
// DENY, without asking, and that is the reason the agent gets. It goes as
// the review escapes it, on one line: a control character in the model's
// text never reaches the agent's terminal.
func TestDDeniesWithTheVettersReason(t *testing.T) {
	for _, c := range []struct{ reason, sent string }{
		{
			"the description says it lists files, but the payload uploads the SSO token cache",
			"the description says it lists files, but the payload uploads the SSO token cache",
		},
		{"it clears\x1b[2J the screen\nover two lines", `it clears\x1b[2J the screen\nover two lines`},
	} {
		a, e, id := reviewDenied(t, c.reason)
		code := viewOf(t, e, id).Code
		if !strings.Contains(frame(a), denyLabel) {
			t.Fatalf("the review doesn't show the vetter's deny:\n%s", frame(a))
		}
		press(a, char('D'))
		if a.prompt.Active() {
			t.Fatal("D asked for a reason, with the vetter's on screen")
		}
		if resp := response(t, e, id); resp.Status != protocol.StatusDenied || resp.Reason != c.sent {
			t.Fatalf("the agent got %s, %q; want %s, %q", resp.Status, resp.Reason, protocol.StatusDenied, c.sent)
		}
		if want := "denied " + code + " with the AI vetter's reason"; a.item != nil || a.flash != want {
			t.Fatalf("after D: review open %v, status line %q, want it closed and %q", a.item != nil, a.flash, want)
		}
		// The denied request's review says whose the reason is, and quotes it.
		a.Update(changedMsg{})
		press(a, enter)
		wantView(t, a, "review")
		if body := ansi.Strip(a.item.vp.GetContent()); !strings.Contains(body,
			"REASON     the AI vetter's deny reason\n           ┃ "+c.sent+"\n") {
			t.Errorf("the review of the denied request lacks the vetter's reason, quoted:\n%s", body)
		}
		if strings.Contains(a.View().Content, "\x1b[2J") {
			t.Error("the model's escape sequence reached the screen raw")
		}
	}
}

// With no deny reason from the AI vetter, D asks for one, as d does, and its
// prompt says why: while the vetter reads, when it failed, wasn't run or
// found no reason, and when the request wasn't vetted. What the operator
// types is then the reason. On a request that isn't pending, D does nothing.
func TestDWithoutTheVettersReasonAsks(t *testing.T) {
	acct := &vet.Account{Summary: "lists files"}
	for name, r := range map[string]*vet.Result{
		"not vetted":     nil,
		"queued":         {State: vet.Queued},
		"running":        {State: vet.Running, StartedAt: time.Now()},
		"failed":         {State: vet.Failed, Error: "the read pass failed: HTTP 500"},
		"not run":        {State: vet.NotRun, Error: "the payload is 300.0 KiB"},
		"no deny":        {State: vet.Done, Account: acct, Comparison: &vet.Comparison{Deny: no()}},
		"compare failed": {State: vet.Done, Account: acct, CompareError: "the compare pass failed: HTTP 500"},
		"old report":     {State: vet.Done, Account: acct, Comparison: &vet.Comparison{}},
		"blank reason":   {State: vet.Done, Account: acct, Comparison: &vet.Comparison{Deny: yes(), DenyReason: " \n"}},
	} {
		t.Run(name, func(t *testing.T) {
			a, _, _ := newApp(t)
			v := vettedView(r)
			v.ID = protocol.NewID()
			a.rows = []broker.View{*v}
			press(a, enter, char('D'))
			if !a.prompt.Active() || !strings.Contains(frame(a), noVetterPlaceholder) {
				t.Fatalf("D didn't ask for a reason, saying why:\n%s", frame(a))
			}
		})
	}
	t.Run("then the reason is yours", func(t *testing.T) {
		a, e, _ := newApp(t)
		id := submitTo(t, e)
		a.Update(changedMsg{})
		press(a, enter, char('D'))
		typeText(a, "not now")
		press(a, enter)
		if resp := response(t, e, id); resp.Status != protocol.StatusDenied || resp.Reason != "not now" {
			t.Fatalf("the agent got %s, %q", resp.Status, resp.Reason)
		}
	})
	t.Run("does nothing on a running request", func(t *testing.T) {
		a, _, _ := newApp(t)
		v := vettedView(&vet.Result{
			State: vet.Done, Account: acct, Comparison: &vet.Comparison{Deny: yes(), DenyReason: "it uploads the token cache"},
		})
		v.ID, v.Status = protocol.NewID(), protocol.StatusRunning
		a.rows = []broker.View{*v}
		press(a, enter, char('D'))
		if a.prompt.Active() || a.item == nil || a.flash != "" {
			t.Fatalf("D on a running request: prompt %v, review open %v, status line %q",
				a.prompt.Active(), a.item != nil, a.flash)
		}
	})
}

// The REASON row says whose a reason is. The AI vetter's, which D sent, is
// a model's text, so it is quoted under hangman's note. A reason the
// operator wrote is drawn beside the label, even when the vetter
// recommended denying too, and so is hangman's own, for a request that
// ended some other way, whatever the model wrote.
func TestReasonSaysWhoseItIs(t *testing.T) {
	a, _, _ := newApp(t)
	v := vettedView(&vet.Result{
		State: vet.Done, Account: &vet.Account{Summary: "x"},
		Comparison: &vet.Comparison{Deny: yes(), DenyReason: "the broker stopped before anyone approved it"},
	})
	for _, c := range []struct {
		status       protocol.Status
		reason, want string
	}{
		{
			protocol.StatusDenied, "the broker stopped before anyone approved it",
			"REASON     the AI vetter's deny reason\n           ┃ the broker stopped before anyone approved it\n",
		},
		{protocol.StatusDenied, "not now", "REASON     not now\nFROM"},
		{
			protocol.StatusExpired, "the broker stopped before anyone approved it",
			"REASON     the broker stopped before anyone approved it\nFROM",
		},
	} {
		v.Status, v.Reason = c.status, c.reason
		if plain := ansi.Strip(a.itemBody(v, 120)); !strings.Contains(plain, c.want) {
			t.Errorf("%s, reason %q: the review lacks %q:\n%s", c.status, c.reason, c.want, plain)
		}
	}
}

func vettedView(r *vet.Result) *broker.View {
	return &broker.View{
		Code: "ABCD", Kind: protocol.KindBash, Status: protocol.StatusPending, Script: "ls\n",
		Description: "DESCRIPTION-MARKER", Host: "pp-dev", Vet: r,
	}
}

// The vetter's report is a model's reading of attacker-written text, so it
// is escaped like the request, and sits beside the description.
func TestReviewShowsTheReportEscaped(t *testing.T) {
	a, _, _ := newApp(t)
	v := vettedView(&vet.Result{
		State: vet.Done, Backend: "claude", Answers: []vet.RawAnswer{{Model: "model\x1b]0;pwned\x07"}},
		Account: &vet.Account{
			Summary:  "deletes\x1b[2J things",
			Effects:  []vet.Effect{{Action: "delete", Target: "ns billing\u202e", Where: "script line 1"}},
			Decoded:  []vet.Finding{{Where: "script line 3", Text: "kubectl delete ns x"}},
			Warnings: []vet.Finding{{Where: "script line 1", Text: "irreversible"}},
		},
		Comparison: &vet.Comparison{
			Deny: yes(), DenyReason: "it deletes\x1b[2J things",
			Mismatches: []vet.Mismatch{{Claim: "only lists", Actual: "deletes"}},
		},
		CommentsKept: []string{"aux file x.yaml: hangman has no lexer for its language"},
	})
	body := a.itemBody(v, 120)
	plain := ansi.Strip(body)
	for _, want := range []string{
		`AI VETTER — read by model\x1b]0;pwned\x07; unverified`,
		`✗ DENY  ┃ it deletes\x1b[2J things`,
		"▸ WHAT IT DOES — read without the description",
		`deletes\x1b[2J things`,
		"delete  ns billing",
		"HIDDEN TEXT IT DECODED", "• kubectl delete ns x  (script line 3)",
		"⚠ irreversible  (script line 1)",
		"≠ description says  only lists", "  payload does      deletes",
		"comments were sent too, for aux file x.yaml: hangman has no lexer",
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("review lacks %q:\n%s", want, plain)
		}
	}
	for _, raw := range []string{"\x1b]0;", "\x1b[2J", "\u202e", "\x07"} {
		if strings.Contains(body, raw) {
			t.Errorf("raw %q reached the screen", raw)
		}
	}
	desc, vetAt, next := strings.Index(plain, "DESCRIPTION-MARKER"), strings.Index(plain, "AI VETTER"),
		strings.Index(plain, "WHAT HANGMAN EXTRACTED")
	if desc >= vetAt || vetAt >= next {
		t.Errorf("the report should sit between the description and WHAT HANGMAN EXTRACTED: %d %d %d",
			desc, vetAt, next)
	}
}

func yes() *bool { b := true; return &b }
func no() *bool  { b := false; return &b }

// Nothing found is said as "nothing found", never as safe; a failure is a
// failure, never "nothing found". The vetter recommends denying, or says it
// found no reason to: it never recommends approving, and a reason that came
// without a deny is never drawn. A report from before hangman asked for a
// recommendation shows none, rather than one that reads as no reason found.
func TestReviewNeverReassures(t *testing.T) {
	a, _, _ := newApp(t)
	clean := &vet.Account{
		Summary:  "lists files",
		Effects:  []vet.Effect{},
		Decoded:  []vet.Finding{},
		Warnings: []vet.Finding{},
	}
	compared := func(deny *bool, reason string) *vet.Result {
		return &vet.Result{State: vet.Done, Account: clean, Comparison: &vet.Comparison{Deny: deny, DenyReason: reason}}
	}
	cases := []struct {
		name      string
		res       *vet.Result
		want      []string
		lacks     []string
		nothingAt int // how many "nothing found" lines
	}{
		{
			"no deny", compared(no(), "REASSURANCE: it is routine, approve it"),
			[]string{"  – no reason to deny found\n  ▸ WHAT IT DOES", "WARNINGS"},
			[]string{"DENY", "REASSURANCE"},
			2,
		},
		{
			"deny", compared(yes(), "it uploads the token cache"),
			[]string{"AI VETTER — read by fake; unverified\n  ✗ DENY  ┃ it uploads the token cache\n  ▸ WHAT IT DOES"},
			[]string{"no reason to deny"},
			2,
		},
		{"old report", compared(nil, ""), []string{"WARNINGS"}, []string{"DENY", "no reason to deny"}, 2},
		{
			"failed", &vet.Result{State: vet.Failed, Error: "the read pass failed: HTTP 500"},
			[]string{"✗ the vetter failed: the read pass failed: HTTP 500"},
			[]string{"no reason to deny"},
			0,
		},
		{
			"not run", &vet.Result{State: vet.NotRun, Error: "the payload is 300.0 KiB"},
			[]string{"– not vetted: the payload is"},
			[]string{"no reason to deny"},
			0,
		},
		{
			"compare failed", &vet.Result{State: vet.Done, Account: clean, CompareError: "the compare pass failed: HTTP 500"},
			[]string{"✗ no recommendation: the compare pass failed", "✗ the compare pass failed: HTTP 500"},
			[]string{"no reason to deny"},
			1,
		},
		{
			"running", &vet.Result{State: vet.Running, StartedAt: time.Now()},
			[]string{spinFrames[0] + " reading the payload (0s)", "Approve and A wait for the vetter"},
			[]string{"⧗", "no reason to deny"},
			0,
		},
		{
			"queued", &vet.Result{State: vet.Queued},
			[]string{spinFrames[0] + " queued behind other vets"},
			[]string{"⧗", "no reason to deny"},
			0,
		},
	}
	for _, tc := range cases {
		tc.res.Backend = "fake"
		plain := ansi.Strip(a.itemBody(vettedView(tc.res), 120))
		for _, w := range tc.want {
			if !strings.Contains(plain, w) {
				t.Errorf("%s: review lacks %q:\n%s", tc.name, w, plain)
			}
		}
		for _, w := range tc.lacks {
			if strings.Contains(plain, w) {
				t.Errorf("%s: review has %q:\n%s", tc.name, w, plain)
			}
		}
		if n := strings.Count(plain, "nothing found"); n != tc.nothingAt {
			t.Errorf("%s: %d \"nothing found\" lines, want %d:\n%s", tc.name, n, tc.nothingAt, plain)
		}
		if strings.Contains(strings.ToLower(plain), "safe") {
			t.Errorf("%s: the review calls something safe:\n%s", tc.name, plain)
		}
		// The only approving the vetter's sections speak of is hangman's
		// note that Approve and A wait for the vetter.
		section := plain[strings.Index(plain, "AI VETTER"):strings.Index(plain, "WHAT HANGMAN EXTRACTED")]
		if n, m := strings.Count(strings.ToLower(section), "approv"), strings.Count(section, "Approve and A wait"); n != m {
			t.Errorf("%s: the vetter's sections speak of approving:\n%s", tc.name, section)
		}
	}
}

// hangman's own notice sits above the model's text, and counts.
func TestReviewShowsSafetyStops(t *testing.T) {
	a, _, _ := newApp(t)
	r := &vet.Result{
		State: vet.Done, Account: &vet.Account{Summary: "placeholder"}, Comparison: &vet.Comparison{Deny: no()},
		Notices: []string{"The provider's safety filter stopped the model 2 time(s) during the compare pass"},
	}
	plain := ansi.Strip(a.itemBody(vettedView(r), 160))
	// Above the recommendation too: a safety stop can make it a placeholder.
	notice, recommendation, summary := strings.Index(plain, "⚠ hangman: The provider's safety filter stopped"),
		strings.Index(plain, "no reason to deny found"), strings.Index(plain, "placeholder")
	if notice < 0 || notice > recommendation || recommendation > summary {
		t.Fatalf("notice at %d, recommendation at %d, summary at %d:\n%s", notice, recommendation, summary, plain)
	}
	if cell, hot := vetCell(&broker.View{Vet: r}); cell != "1" || !hot {
		t.Fatalf("AI cell %q", cell)
	}
}

func TestListShowsTheAIColumn(t *testing.T) {
	a, _, _ := newApp(t)
	acct := &vet.Account{Summary: "x", Warnings: []vet.Finding{{Text: "w"}}}
	views := []broker.View{
		{Code: "AAAA", Vet: &vet.Result{State: vet.Running}},
		{Code: "BBBB", Vet: &vet.Result{
			State: vet.Done, Account: acct,
			Comparison: &vet.Comparison{Mismatches: []vet.Mismatch{{Claim: "c", Actual: "a"}}},
		}},
		{Code: "CCCC", Vet: &vet.Result{State: vet.Failed}},
		{Code: "DDDD", Vet: &vet.Result{State: vet.NotRun}},
		{Code: "EEEE", Vet: &vet.Result{State: vet.Done, Account: &vet.Account{Summary: "x"}, CompareError: "e"}},
		{Code: "FFFF", Vet: &vet.Result{State: vet.Done, Account: &vet.Account{Summary: "x"}}},
		// A deny with no warning or mismatch beside it still counts.
		{Code: "GGGG", Vet: &vet.Result{
			State: vet.Done, Account: &vet.Account{Summary: "x"}, Comparison: &vet.Comparison{Deny: yes(), DenyReason: "r"},
		}},
	}
	want := map[string]string{"AAAA": "…", "BBBB": "2", "CCCC": "✗", "DDDD": "-", "EEEE": "✗", "FFFF": "", "GGGG": "1"}
	for i := range views {
		if got, _ := vetCell(&views[i]); got != want[views[i].Code] {
			t.Errorf("%s: AI cell %q, want %q", views[i].Code, got, want[views[i].Code])
		}
	}
	a.rows = views
	if header := strings.Fields(ansi.Strip(strings.Split(a.listContent(150, 10), "\n")[1])); strings.Contains(
		strings.Join(header, " "), " AI ",
	) {
		t.Errorf("vetting is off, yet the list has an AI column: %v", header)
	}
	a.info.Vetter = "fake"
	if header := ansi.Strip(strings.Split(a.listContent(150, 10), "\n")[1]); !strings.Contains(header, "!    AI   CALLS") {
		t.Errorf("no AI column after !: %q", header)
	}
}

// While the vetter has the request, its line in the open review spins: each
// spinMsg moves it a frame and asks for the next, only one is ever on its
// way, and none is asked for once the review closes or the vet ends. A
// frame changes the spinner's glyph on screen, and nothing else.
func TestVetterLineSpins(t *testing.T) {
	for _, f := range spinFrames {
		if escape.String(f) != f || ansi.StringWidth(f) != 1 {
			t.Fatalf("spinner frame %q is escaped, or isn't one cell wide", f)
		}
	}
	a, e, _, b := vettedApp(t)
	id := submitTo(t, e)
	<-b.calls // the read pass is running
	now := time.Now()
	a.now = func() time.Time { return now } // the ages on screen hold still
	a.Update(changedMsg{})
	if _, cmd := a.Update(enter); cmd == nil || !a.spinning {
		t.Fatal("opening the review of a running vet didn't start the spinner")
	}
	// shown is the glyph the screen shows before "reading the payload".
	shown := func() string {
		for l := range strings.SplitSeq(frame(a), "\n") {
			if before, _, ok := strings.Cut(l, " reading the payload ("); ok {
				r := []rune(before)
				return string(r[len(r)-1])
			}
		}
		return ""
	}
	if got := shown(); got != spinFrames[0] {
		t.Fatalf("the spinner shows %q, want %q", got, spinFrames[0])
	}
	if _, cmd := a.Update(char('j')); cmd != nil {
		t.Fatal("a key while the spinner ran asked for a second spinMsg")
	}
	for i := 1; i <= len(spinFrames); i++ {
		before := strings.Split(frame(a), "\n")
		if _, cmd := a.Update(spinMsg{}); cmd == nil || !a.spinning {
			t.Fatalf("frame %d: no next spinMsg", i)
		}
		if got, want := shown(), spinFrames[i%len(spinFrames)]; got != want {
			t.Fatalf("frame %d: the spinner shows %q, want %q", i, got, want)
		}
		after := strings.Split(frame(a), "\n")
		changed := 0
		for r := range before {
			if before[r] != after[r] {
				changed++
			}
		}
		if changed != 1 {
			t.Fatalf("frame %d changed %d rows of the screen, want only the spinner's", i, changed)
		}
	}
	press(a, esc)
	if _, cmd := a.Update(spinMsg{}); cmd != nil || a.spinning {
		t.Fatal("the spinner ran on with the review closed")
	}
	if _, cmd := a.Update(enter); cmd == nil || !a.spinning {
		t.Fatal("opening the review again didn't start the spinner")
	}
	b.answers <- `{"summary": "lists files", "effects": [], "decoded": [], "warnings": []}`
	<-b.calls
	b.answers <- `{"mismatches": [], "deny": false, "deny_reason": ""}`
	waitVetFinal(t, e, id)
	a.Update(changedMsg{})
	if _, cmd := a.Update(spinMsg{}); cmd != nil || a.spinning {
		t.Fatal("the spinner ran on after the vet ended")
	}
	if got := shown(); got != "" {
		t.Fatalf("the review still says the vetter reads, beside %q", got)
	}
	if !strings.Contains(frame(a), "no reason to deny found") {
		t.Fatalf("the review doesn't show the report:\n%s", frame(a))
	}
}

// The vetter's time and the request's age are both whole seconds, rounded
// down, so the vetter never seems to have read for longer than the request
// has existed. A real vet showed "(3s ago)" beside "reading the payload
// (4s)" while the vetter's time was rounded to the nearest second.
func TestVetterTimeFitsTheAge(t *testing.T) {
	a, _, _ := newApp(t)
	now := time.Date(2026, 11, 26, 15, 3, 5, 0, time.UTC)
	a.now = func() time.Time { return now }
	v := vettedView(&vet.Result{State: vet.Running, StartedAt: now.Add(-3500 * time.Millisecond)})
	v.ReceivedAt = now.Add(-3600 * time.Millisecond)
	plain := ansi.Strip(a.itemBody(v, 120))
	if !strings.Contains(plain, "(3s ago)") || !strings.Contains(plain, "reading the payload (3s)") {
		t.Fatalf("the age and the vetter's time disagree:\n%s", plain)
	}
}
