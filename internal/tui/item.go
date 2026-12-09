package tui

import (
	"fmt"
	"strings"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/blairham/tuikit/chrome"

	"github.com/jvinet/hangman/internal/broker"
	"github.com/jvinet/hangman/internal/manifest"
	"github.com/jvinet/hangman/internal/protocol"
)

// Buttons in the item view. Focus always starts on Close, so a double Enter
// opens and closes a request and can never approve it.
const (
	btnClose   = "Close"
	btnDeny    = "Deny"
	btnApprove = "Approve"
	btnKill    = "Kill"
)

// itemView is the review of one request, drawn in the request list's place.
type itemView struct {
	id       string
	code     string
	sha      string // the SHA-256 shown to the operator; approval binds to it
	cacheKey string
	// spunAs is the spinner's frame when the review was drawn, and spinRow
	// the row it is on, or -1; spunView moves it on.
	spunAs  string
	buttons []string
	// parts are the rows the review's parts start on: [ and ] move to them.
	parts []int
	// payload is the drawn command or script and aux files, kept while the
	// width stays the same: they never change, and coloring a large script
	// takes time.
	payload *body
	vp      viewport.Model
	focus   int
	spinRow int
	// vetting is whether the AI vetter was still reading the request when
	// the review was last drawn.
	vetting bool
	// reported is whether the AI vetter's report was drawn after the
	// operator's last key in the review or in a question asked over it: an
	// A pressed now may have been meant for before the report.
	reported bool
}

func (a *App) find(id string) *broker.View {
	for i := range a.rows {
		if a.rows[i].ID == id {
			return &a.rows[i]
		}
	}
	return nil
}

func (a *App) openItem(id string) {
	v := a.find(id)
	if v == nil {
		return
	}
	a.item = &itemView{id: id, code: v.Code, sha: v.SHA256, vp: viewport.New(), vetting: vetting(v)}
	a.refreshItem()
}

// itemSize is the review's box, its border included: the whole content
// box, in the request list's place, so none of the list shows beside it.
// minSize keeps it at least minContentRows rows inside its border.
func (a *App) itemSize() (int, int) {
	w, h := a.contentSize()
	return max(w+2, 30), h + 2
}

// refreshItem redraws the review when its request or the terminal changed,
// keeping the scroll position.
func (a *App) refreshItem() {
	if a.item == nil {
		return
	}
	v := a.find(a.item.id)
	if v == nil {
		a.item = nil
		return
	}
	w, h := a.itemSize()
	it := a.item
	it.vp.SetWidth(w - 2)
	it.vp.SetHeight(h - 4)
	buttons := []string{btnClose}
	switch v.Status {
	case protocol.StatusPending:
		buttons = []string{btnClose, btnDeny, btnApprove}
	case protocol.StatusRunning:
		buttons = []string{btnClose, btnKill}
	}
	if strings.Join(buttons, ",") != strings.Join(it.buttons, ",") {
		it.buttons, it.focus = buttons, 0
	}
	// A report that arrives while the review is open sends focus back to
	// Close, so an Enter meant for before it can't approve past it, and
	// stops the A pressed next, unless another key comes first (approveKey).
	if it.vetting && !vetting(v) && v.Status == protocol.StatusPending {
		it.reported = true
		if it.focus != 0 {
			it.focus = 0
			a.setFlash(chrome.LevelInfo, "the AI vetter reported on %s: focus is back on Close", it.code)
		}
	}
	it.vetting = vetting(v)
	built := a.engine.Manifest().Built
	// The age is in the key, so the status line's "ago" counts up while
	// the review stays open.
	key := fmt.Sprintf("%s|%d|%v|%v|%p|%s", v.Status, w, v.ClientWaiting, v.FinishedAt, built, a.receivedAgo(v))
	if r := v.Vet; r != nil {
		key += fmt.Sprintf("|%s|%d|%v", r.State, r.Findings(), v.ApprovedBeforeVet)
	}
	if key != it.cacheKey || v.Status == protocol.StatusRunning || it.vetting {
		it.cacheKey = key
		top := it.vp.YOffset()
		b := a.drawItem(v, w-4)
		it.vp.SetContent(b.text())
		it.spinRow, it.spunAs, it.parts = b.spinRow, a.spinner(), b.parts
		it.vp.SetYOffset(top)
	}
}

func (a *App) itemKey(msg tea.KeyPressMsg) tea.Cmd {
	it := a.item
	reported := it.reported
	it.reported = false
	switch msg.String() {
	case keyEsc, "q":
		a.item = nil
	case "tab", "right", "l":
		it.focus = (it.focus + 1) % len(it.buttons)
	case "shift+tab", "left", "h":
		it.focus = (it.focus + len(it.buttons) - 1) % len(it.buttons)
	case keyEnter:
		return a.press(it.buttons[it.focus])
	case "d":
		if a.openPending() != nil {
			return a.openDeny(denyPlaceholder)
		}
	case "D":
		if v := a.openPending(); v != nil {
			return a.denyWithVetterReason(v)
		}
	case "A":
		if a.openPending() != nil {
			return a.approveKey(reported)
		}
	default:
		it.scroll(msg.String())
	}
	return nil
}

// scroll moves the review as a pager does: by a row or a page, to the top
// or the bottom, or to the next or the previous part.
func (it *itemView) scroll(key string) {
	switch key {
	case keyUp, "k":
		it.vp.ScrollUp(1)
	case keyDown, "j":
		it.vp.ScrollDown(1)
	case keyPgUp, keyCtrlU:
		it.vp.PageUp()
	case keyPgDown, keyCtrlD, "space":
		it.vp.PageDown()
	case keyHome, "g":
		it.vp.GotoTop()
	case keyEnd, "G":
		it.vp.GotoBottom()
	case "]":
		it.vp.SetYOffset(it.nextPart())
	case "[":
		it.vp.SetYOffset(it.prevPart())
	}
}

// nextPart is the row the next part starts on, below the top row on screen,
// as mdterm's ] finds the next heading. When the review can't scroll that
// far, the viewport stops at the bottom. Past the last part, ] stays put.
func (it *itemView) nextPart() int {
	top := it.vp.YOffset()
	for _, p := range it.parts {
		if p > top {
			return p
		}
	}
	return top
}

// prevPart is the row the part on screen starts on, or, when that row is
// already at the top, the one before it: as in mdterm, [ first goes back to
// the start of what you are reading. The status rows above the first part
// count as one, so [ ends at the top.
func (it *itemView) prevPart() int {
	top, prev := it.vp.YOffset(), 0
	for _, p := range it.parts {
		if p >= top {
			break
		}
		prev = p
	}
	return prev
}

func (a *App) press(button string) tea.Cmd {
	it := a.item
	switch button {
	case btnClose:
		a.item = nil
	case btnDeny:
		return a.openDeny(denyPlaceholder)
	case btnApprove:
		return a.approve()
	case btnKill:
		id, code := it.id, it.code
		a.ask(fmt.Sprintf("Kill request %s? Every process it started stops.", code), "Kill", func() {
			if err := a.engine.Kill(id); err != nil {
				a.setFlash(chrome.LevelError, "not killed: %v", err)
				return
			}
			a.setFlash(chrome.LevelWarn, "killing %s", code)
		})
	}
	return nil
}

// The deny prompt's placeholders: d's, and D's when the AI vetter gave no
// reason to send instead. Each says what matters first: at the narrowest
// terminal hangman allows, only the first 30 characters show.
const (
	denyPlaceholder     = "this reason goes back to the agent"
	noVetterPlaceholder = "the AI gave no reason: yours goes back to the agent"
)

// approveKey is A, the one key that approves on its own: it does what
// Approve does, so while the AI vetter reads, it asks first. A report that
// arrives while the review is open sends focus on Approve back to Close,
// since an Enter meant for before it mustn't approve past it. For the same
// reason, the first A after the report approves nothing, unless another key
// in the review or an answer to a question over it came between: reported.
func (a *App) approveKey(reported bool) tea.Cmd {
	if reported {
		a.setFlash(chrome.LevelWarn, "not approved: the AI vetter just reported on %s", a.item.code)
		return nil
	}
	return a.approve()
}

// openPending is the open review's request while it is pending, and nil
// once it isn't: d, D and A act only on a pending request.
func (a *App) openPending() *broker.View {
	if v := a.find(a.item.id); v != nil && v.Status == protocol.StatusPending {
		return v
	}
	return nil
}

func (a *App) openDeny(placeholder string) tea.Cmd {
	a.denyID = a.item.id
	cmd := a.prompt.Open("", chrome.OpenOpts{
		Prompt:      "deny " + a.item.code + " because",
		Placeholder: placeholder,
	})
	a.sizePrompt()
	return cmd
}

// sizePrompt fits the deny prompt's input to its bar, which tuikit draws as
// wide as the terminal, less a border and padding: the input gets what the
// prompt and a cell for the cursor leave. With no width, bubbles' textinput
// drew only the first character of the placeholder, and a reason wider than
// the bar wrapped onto rows the frame doesn't have.
func (a *App) sizePrompt() {
	in := a.prompt.Input()
	in.SetWidth(max(max(a.width-4, 10)-lipgloss.Width(in.Prompt)-1, 1))
	in.SetCursor(in.Position()) // scrolls the input to its new width
}

// denyWithVetterReason is D: it denies the request with the AI vetter's
// reason, the one the review draws beside ✗ DENY, and that reason goes back
// to the agent as the operator's. It comes from the same snapshot the review
// was drawn from, so it is the one on screen. When the vetter gave none, D
// asks for a reason, as d does.
func (a *App) denyWithVetterReason(v *broker.View) tea.Cmd {
	reason, ok := vetterDenyReason(v.Vet)
	if !ok {
		return a.openDeny(noVetterPlaceholder)
	}
	a.deny(v.ID, reason, " with the AI vetter's reason")
	return nil
}

func (a *App) denyDispatch(value string) (string, tea.Cmd) {
	id := a.denyID
	a.denyID = ""
	a.deny(id, value, "")
	return "", nil
}

// deny denies a request, with a reason that goes back to the agent, and
// closes its review. how ends the status line that says so.
func (a *App) deny(id, reason, how string) {
	if err := a.engine.Deny(id, reason); err != nil {
		a.setFlash(chrome.LevelError, "not denied: %v", err)
		return
	}
	if a.item != nil && a.item.id == id {
		a.setFlash(chrome.LevelInfo, "denied %s%s", a.item.code, how)
		a.item = nil
	}
}

// itemContent draws the review in the request list's place, in a box the
// list's size.
func (a *App) itemContent() string {
	it := a.item
	bw, bh := a.itemSize()
	var buttons strings.Builder
	for i, b := range it.buttons {
		label := " " + b + " "
		if i == it.focus {
			buttons.WriteString(a.st.focused.Render(label))
		} else {
			buttons.WriteString(a.st.button.Render("[" + b + "]"))
		}
		buttons.WriteString("  ")
	}
	scroll := fmt.Sprintf("%3.0f%%", it.vp.ScrollPercent()*100)
	footer := fit(" "+buttons.String(), bw-2-len(scroll)-1) + a.st.muted.Render(scroll) + " "
	inner := a.spunView(it) + "\n\n" + footer
	box := a.chrome.BorderedContent(inner, bw, bh-2)
	return chrome.InjectBorderTitle(box, a.itemTitle(), a.st.t)
}

// itemTitle is the review's title: requests › review and the request's
// code. While another request is pending, [*] leads it, the asterisk in
// the pending yellow. The list's title counts the pending requests and the
// header does too, but the review hides the list and ctrl-e hides the
// header: without the mark, the console wouldn't show a request that
// arrives during a review. The request under review doesn't count: the
// operator is looking at it.
func (a *App) itemTitle() string {
	title := a.st.accent.Render(screenRequestsName) + a.st.muted.Render(" › ") + a.st.accent.Render("review "+a.item.code)
	if a.othersPending() {
		title = a.st.accent.Render("[") + a.st.warn.Render("*") + a.st.accent.Render("] ") + title
	}
	return title
}

// othersPending says whether a request other than the one under review is
// pending.
func (a *App) othersPending() bool {
	for _, r := range a.rows {
		if r.ID != a.item.id && r.Status == protocol.StatusPending {
			return true
		}
	}
	return false
}

func (a *App) itemBody(v *broker.View, width int) string {
	return a.drawItem(v, width).text()
}

// drawItem draws the review: its rows, the row the spinner is on, or -1,
// and the rows its parts start on. The request's own facts come first,
// with no heading: its status, then where it came from, its timeout and
// the SHA-256 an approval binds to.
func (a *App) drawItem(v *broker.View, width int) *body {
	b := &body{st: &a.st, width: width, spinRow: -1}
	a.bodyStatus(b, v)
	a.bodyOrigin(b, v)
	b.section("DESCRIPTION", toneMuted.of("the agent's claim, not verified"))
	b.para(b.quoted(2), toneValue.lines(v.Description))
	a.bodyVet(b, v)
	a.bodyAnalysis(b, v)
	a.bodyPayload(b, v)
	a.bodyOutcome(b, v)
	return b
}

// spunView is the review's viewport with the spinner moved on to the frame
// it shows now. A frame changes that one glyph in the rows on screen, and
// draws nothing else again: on a review with 5,000 variables, drawing the
// text took 33 ms and handing it to the viewport 21 ms, too much ten times
// a second. The spinner leads its row, so its frame is the first in it.
func (a *App) spunView(it *itemView) string {
	view := it.vp.View()
	row := it.spinRow - it.vp.YOffset()
	if it.spinRow < 0 || row < 0 || it.spunAs == a.spinner() {
		return view
	}
	lines := strings.Split(view, "\n")
	if row >= len(lines) {
		return view
	}
	lines[row] = strings.Replace(lines[row], it.spunAs, a.spinner(), 1)
	return strings.Join(lines, "\n")
}

func (a *App) bodyStatus(b *body, v *broker.View) {
	b.para(indent(0), toneAccent.of(v.Code), toneValue.of("  "+v.Kind+"  "), statusTone(v.Status).of(string(v.Status)),
		toneMuted.of(fmt.Sprintf("  received %s (%s ago)", v.ReceivedAt.Local().Format("15:04:05"), a.receivedAgo(v))))
	if v.Status == protocol.StatusPending && !v.ClientWaiting {
		b.item(indent(0), toneWarn.of("⚠"),
			toneWarn.of("No client is waiting for this result: the agent stopped polling."))
	}
	if v.Reason != "" {
		a.bodyReason(b, v)
	}
}

// bodyReason draws why the request ended. A denial that D sent with the AI
// vetter's reason gave the agent text a model wrote, so that text sits
// beside the quote bar, under hangman's word for whose it is. The reason
// is the vetter's when it is the vetter's text, however it was sent.
func (a *App) bodyReason(b *body, v *broker.View) {
	if r, ok := vetterDenyReason(v.Vet); !ok || v.Status != protocol.StatusDenied || v.Reason != r {
		b.kv("REASON", toneValue.of(v.Reason))
		return
	}
	b.kv("REASON", toneMuted.of("the AI vetter's deny reason"))
	m := b.quoted(kvWidth)
	if b.width-m.width < minColumn {
		m = b.quoted(2)
	}
	b.para(m, toneValue.of(v.Reason))
}

// receivedAgo is how long ago the request arrived, as the list's AGE column
// says it.
func (a *App) receivedAgo(v *broker.View) string { return age(a.now().Sub(v.ReceivedAt)) }

// statusTone colors the status as the list's rows do: green is running, the
// color of a running request's row, and a finished request is quiet.
func statusTone(s protocol.Status) tone {
	switch s {
	case protocol.StatusPending:
		return toneWarn
	case protocol.StatusRunning:
		return toneGood
	case protocol.StatusCompleted:
		return toneAccent
	}
	return toneBad
}

func (a *App) bodyOrigin(b *body, v *broker.View) {
	b.kv("FROM", toneValue.of(v.Host), toneMuted.of(" ("+v.RemoteIP+")"))
	if s := v.Session; s != nil {
		parts := []string{}
		for _, p := range []string{s.Name, s.Harness, s.ID} {
			if p != "" {
				parts = append(parts, p)
			}
		}
		b.kv("SESSION", toneValue.of(strings.Join(parts, " · ")), toneMuted.of("  (self-reported)"))
	}
	b.kv("TIMEOUT", timeoutText(v)...)
	b.kv("SHA-256", toneValue.of(v.SHA256), toneMuted.of("  (the approval binds to this)"))
}

// timeoutText says how long the request may run once it starts, written
// the way hangman tools writes the limits.
func timeoutText(v *broker.View) []piece {
	if v.TimeoutSec == 0 {
		return []piece{toneValue.of("an earlier broker's default"), toneMuted.of("  (not recorded)")}
	}
	text := []piece{toneValue.of(manifest.FormatSeconds(v.TimeoutSec))}
	if v.TimeoutIsDefault {
		text = append(text, toneMuted.of("  (the default)"))
	}
	return text
}
