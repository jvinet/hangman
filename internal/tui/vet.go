package tui

import (
	"errors"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/blairham/tuikit/chrome"

	"github.com/jvinet/hangman/internal/broker"
	"github.com/jvinet/hangman/internal/escape"
	"github.com/jvinet/hangman/internal/protocol"
	"github.com/jvinet/hangman/internal/vet"
)

// approve approves the open request. While the AI vetter is still reading
// it, the operator is asked first, with focus on Cancel: Approve waits for
// the vetter unless they choose not to.
func (a *App) approve() tea.Cmd {
	it := a.item
	err := a.engine.Approve(it.id, it.sha)
	switch {
	case errors.Is(err, broker.ErrVetPending):
		id, sha, code := it.id, it.sha, it.code
		a.ask(fmt.Sprintf("The AI vetter hasn't reported on %s yet. Approve it without the vetter's report?", code),
			"Approve unvetted", func() {
				if uerr := a.engine.ApproveUnvetted(id, sha); uerr != nil {
					a.setFlash(chrome.LevelError, "not approved: %v", uerr)
					return
				}
				a.setFlash(chrome.LevelWarn, "approved %s before the AI vetter reported", code)
				if a.item != nil && a.item.id == id {
					a.item = nil
				}
			})
	case err != nil:
		a.setFlash(chrome.LevelError, "not approved: %v", err)
	default:
		a.setFlash(chrome.LevelInfo, "approved %s", it.code)
		a.item = nil
	}
	return nil
}

// vetting reports whether the request's vet is still queued or running.
func vetting(v *broker.View) bool { return v.Vet != nil && !v.Vet.State.Final() }

// vetCell is the list's AI column: … while the vetter reads, the number of
// findings (warnings, mismatches, a recommendation to deny and hangman's
// notices), ✗ when a pass failed, - when it never ran, and nothing when it
// found nothing. Like the ! column, an empty cell doesn't mean the request
// is safe.
func vetCell(v *broker.View) (string, bool) {
	r := v.Vet
	switch {
	case r == nil:
		return "", false
	case !r.State.Final():
		return "…", false
	case r.State == vet.NotRun:
		return "-", false
	}
	cell := ""
	if n := r.Findings(); n > 0 {
		cell = fmt.Sprint(n)
	}
	if r.State == vet.Failed || r.CompareError != "" {
		cell += "✗"
	}
	return cell, cell != ""
}

// vetterInfo is the header's Vetter line.
func (a *App) vetterInfo() string {
	if a.info.Vetter == "" {
		return a.st.muted.Render("off")
	}
	s := a.st.value.Render(a.info.Vetter)
	if a.info.VetterTesting {
		s = a.st.bad.Render(a.info.Vetter + " (testing only)")
	}
	queued, running := 0, 0
	for i := range a.rows {
		if r := a.rows[i].Vet; r != nil {
			switch r.State {
			case vet.Queued:
				queued++
			case vet.Running:
				running++
			}
		}
	}
	if queued+running > 0 {
		s += a.st.warn.Render(fmt.Sprintf(", %d reading, %d queued", running, queued))
	}
	return s
}

// bodyVet draws the AI vetter's report, beside the description. Everything
// the model wrote is escaped, like the request, and quoted: it is a model's
// reading of attacker-written text.
func (a *App) bodyVet(b *body, v *broker.View) {
	r := v.Vet
	if r == nil {
		return
	}
	model := r.Answered()
	if model == "" {
		model = r.Model
	}
	if model == "" {
		model = r.Backend
	}
	b.section("AI VETTER", toneMuted.of("read by "), toneValue.of(model), toneMuted.of("; unverified"))
	if v.ApprovedBeforeVet {
		b.item(indent(2), toneWarn.of("⚑"), toneWarn.of("approved before the vetter reported"))
	}
	for _, n := range r.Notices {
		b.item(indent(2), toneBad.of("⚠"), toneBad.lines("hangman: "+n))
	}
	switch r.State {
	case vet.Queued, vet.Running:
		what := "queued behind other vets"
		if r.State == vet.Running {
			// Rounded down, like the request's age: rounded to nearest, the
			// vet read for "(4s)" beside a request received "(3s ago)".
			what = fmt.Sprintf("reading the payload (%s)", a.now().Sub(r.StartedAt).Truncate(time.Second))
		}
		b.spinRow = len(b.lines)
		b.item(indent(2), toneWarn.of(a.spinner()), toneWarn.of(what))
		if v.Status == protocol.StatusPending {
			b.para(indent(4), toneMuted.of("Approve and A wait for the vetter: either one asks you first now."))
		}
	case vet.NotRun:
		b.item(indent(2), toneWarn.of("–"), toneWarn.lines("not vetted: "+r.Error))
	case vet.Failed:
		b.item(indent(2), toneBad.of("✗"), toneBad.lines("the vetter failed: "+r.Error))
	default:
		a.bodyRecommendation(b, r)
		a.bodyAccount(b, r.Account)
	}
	for _, k := range r.CommentsKept {
		b.para(indent(2), toneMuted.lines("comments were sent too, for "+k))
	}
	if r.State == vet.Done {
		a.bodyMismatches(b, r)
	}
}

// denyLabel leads the vetter's recommendation to deny, in hangman's own
// words: the model gave a yes or a no, and wrote only the reason.
const denyLabel = "✗ DENY"

// vetterDenyReason is what D sends back to the agent: the reason the AI
// vetter gave to deny the request, the one the review draws beside ✗ DENY,
// escaped as the review escapes it, on one line. Plain text is unchanged; a
// control character goes as its marker, so the model's text can't put one
// on the agent's terminal. ok is false while the vetter reads, and when it
// failed, found no reason, or wrote a report from before hangman asked for
// one.
func vetterDenyReason(r *vet.Result) (reason string, ok bool) {
	if r == nil || r.State != vet.Done || r.CompareError != "" || !r.Comparison.Denies() ||
		strings.TrimSpace(r.Comparison.DenyReason) == "" {
		return "", false
	}
	return escape.String(r.Comparison.DenyReason), true
}

// bodyRecommendation draws the compare pass's recommendation first, where
// an operator in a hurry looks: DENY and its reason, or that it found no
// reason to deny. It never recommends approving, so a hijacked vetter can
// at worst stay quiet. The reason is the model's, so it sits beside the
// quote bar; the label is hangman's, so it sits outside it.
func (a *App) bodyRecommendation(b *body, r *vet.Result) {
	c := r.Comparison
	switch {
	case r.CompareError != "":
		b.item(indent(2), toneBad.of("✗"), toneBad.of("no recommendation: the compare pass failed"))
	case c == nil || c.Deny == nil:
		// A report from before hangman asked for one.
	case *c.Deny:
		label, w := b.short(toneBad.of(denyLabel))
		bar := b.st.quote.Render("┃") + " "
		lead := 2 + w + 2
		b.hang("  "+label+"  "+bar, strings.Repeat(" ", lead)+bar, lead+2, toneValue.lines(c.DenyReason))
	default:
		b.item(indent(2), toneMuted.of("–"), toneMuted.of("no reason to deny found"))
	}
}

// bodyAccount draws the read pass's account: what the payload does, its
// effects as a table of actions and targets, what it decoded, and its
// warnings.
func (a *App) bodyAccount(b *body, acct *vet.Account) {
	if acct == nil {
		return
	}
	q := b.quoted(2)
	b.sub("WHAT IT DOES", toneMuted.of("read without the description"))
	b.para(q, toneValue.lines(acct.Summary))
	if len(acct.Effects) > 0 {
		b.sub("EFFECTS")
		w := 0
		for _, e := range acct.Effects {
			_, n := b.short(toneLabel.of(e.Action))
			w = max(w, n)
		}
		for _, e := range acct.Effects {
			b.row(q, w+2, []piece{toneLabel.of(e.Action)}, place(toneValue.lines(e.Target), e.Where)...)
		}
	}
	if len(acct.Decoded) > 0 {
		b.sub("HIDDEN TEXT IT DECODED", toneMuted.of("the model's account of the bytes, not the bytes"))
		for _, d := range acct.Decoded {
			b.item(q, toneMuted.of("•"), place(toneValue.lines(d.Text), d.Where)...)
		}
	}
	b.sub("WARNINGS")
	if len(acct.Warnings) == 0 {
		b.para(indent(4), toneMuted.of("nothing found"))
	}
	for _, w := range acct.Warnings {
		b.item(q, toneWarn.of("⚠"), place(toneWarn.lines(w.Text), w.Where)...)
	}
}

// mismatchLabel is how wide the compare pass's labels are, the gap after
// them included.
var mismatchLabel = len([]rune("≠ description says")) + 2

func (a *App) bodyMismatches(b *body, r *vet.Result) {
	b.section("AI VETTER", toneMuted.of("where the description and that reading disagree"))
	switch {
	case r.CompareError != "":
		b.item(indent(2), toneBad.of("✗"), toneBad.lines(r.CompareError))
	case r.Comparison == nil || len(r.Comparison.Mismatches) == 0:
		b.para(indent(2), toneMuted.of("nothing found"))
	default:
		q := b.quoted(2)
		for i, m := range r.Comparison.Mismatches {
			if i > 0 {
				b.add(strings.TrimRight(q.text, " "))
			}
			b.row(q, mismatchLabel, []piece{toneWarn.of("≠ "), toneMuted.of("description says")},
				toneValue.lines(m.Claim))
			b.row(q, mismatchLabel, []piece{toneMuted.of("  payload does")}, toneValue.lines(m.Actual))
		}
	}
}

// place adds where the model saw something to its text, in muted text.
func place(text piece, where string) []piece {
	if where == "" {
		return []piece{text}
	}
	return []piece{text, toneMuted.of("  (" + where + ")")}
}
