package tui

import (
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/blairham/tuikit/chrome"
	"github.com/charmbracelet/x/ansi"

	"github.com/jvinet/hangman/internal/broker"
	"github.com/jvinet/hangman/internal/manifest"
	"github.com/jvinet/hangman/internal/protocol"
)

func (a *App) listKey(msg tea.KeyPressMsg) {
	_, h := a.contentSize()
	switch msg.String() {
	case keyUp, "k":
		a.cursor--
	case keyDown, "j":
		a.cursor++
	case keyPgUp, keyCtrlU:
		a.cursor -= h - 1
	case keyPgDown, keyCtrlD:
		a.cursor += h - 1
	case keyHome, "g":
		a.cursor = 0
	case keyEnd, "G":
		a.cursor = len(a.rows) - 1
	case keyEnter:
		if a.cursor < len(a.rows) {
			a.openItem(a.rows[a.cursor].ID)
		}
	case keyEsc:
		a.flash = ""
	}
	a.cursor = max(min(a.cursor, len(a.rows)-1), 0)
}

// commandClear is the command bar's way to take finished requests off the
// list.
const commandClear = "clear"

// clearFinished takes the requests the list shows as finished off it, for
// good: a finished request never changes again. It goes by the list on
// screen, not the broker's latest state, so a request that ended since the
// last redraw stays until the operator has seen how it ended. Only the list
// forgets them: the audit log keeps them, and the broker still answers an
// agent that asks for a result.
func (a *App) clearFinished() {
	n := 0
	for _, r := range a.rows {
		if r.Status.Final() {
			a.cleared[r.ID] = true
			n++
		}
	}
	a.refresh()
	if n == 0 {
		a.setFlash(chrome.LevelInfo, "nothing to clear: the list shows no finished requests")
		return
	}
	a.setFlash(chrome.LevelInfo, "cleared %d finished request(s) from the list; the audit log keeps them", n)
}

// column is one of the request list's columns, as wide as the terminal
// leaves it.
type column struct {
	title string
	id    colID
	width int
}

type colID uint8

const (
	colCode colID = iota
	colHost
	colSession
	colKind
	colStatus
	colAge
	colFlags // flags found, and R for redacted output
	colVet   // the AI vetter's findings, with vetting on
	colCalls
	colDesc
)

// The description gets descWant cells before the list keeps any column it
// can spare, and needs descMin: a terminal that can't give it that many,
// with every column spared, is too small for the list.
const (
	descWant = 20
	descMin  = 10
)

// narrowing is what the list gives the description, a step at a time, on
// a narrower terminal: first what is the same on most rows, or least
// needed to pick a request, all of it in the review. CODE, STATUS, the
// flags, the AI vetter's findings, CALLS and the description always stay.
var narrowing = []struct {
	id    colID
	width int // 0 drops the column
}{
	{colHost, 0},
	{colKind, 0},
	{colCalls, 14},
	{colSession, 10},
	{colAge, 0},
	{colSession, 0},
}

// listColumns lays the list out in w cells: every column at its full
// width while the description gets descWant cells, then less, a narrowing
// step at a time. It reports false when the description gets fewer than
// descMin cells even so.
func listColumns(w int, vetting bool) ([]column, bool) {
	cols := []column{
		{"CODE", colCode, 4},
		{"HOST", colHost, 10},
		{"SESSION", colSession, 16},
		{"KIND", colKind, 6},
		{"STATUS", colStatus, 9},
		{"AGE", colAge, 4},
		{"!", colFlags, 3},
		{"AI", colVet, 3},
		{"CALLS", colCalls, 22},
		{"DESCRIPTION", colDesc, 0},
	}
	if !vetting {
		cols = slices.DeleteFunc(cols, func(c column) bool { return c.id == colVet })
	}
	// The description gets what the other columns leave, less a cell at
	// each end and two between columns.
	rest := func() int {
		n := w - 2 - 2*(len(cols)-1)
		for _, c := range cols[:len(cols)-1] {
			n -= c.width
		}
		return n
	}
	for _, step := range narrowing {
		if rest() >= descWant {
			break
		}
		i := slices.IndexFunc(cols, func(c column) bool { return c.id == step.id })
		if i < 0 {
			continue
		}
		if step.width == 0 {
			cols = slices.Delete(cols, i, i+1)
		} else {
			cols[i].width = step.width
		}
	}
	cols[len(cols)-1].width = rest()
	return cols, rest() >= descMin
}

// listMinWidth is the narrowest terminal the list fits: its columns, with
// every one spared, and the content box's two borders.
func listMinWidth(vetting bool) int {
	for w := 1; ; w++ {
		if _, ok := listColumns(w, vetting); ok {
			return w + 2
		}
	}
}

// listContent draws the request table: open requests first, then finished
// ones, dimmed.
func (a *App) listContent(w, h int) string {
	cols, _ := listColumns(w, a.info.Vetter != "")
	lines := []string{" " + a.header(cols)}
	visible := h - 1
	if a.cursor < a.offset {
		a.offset = a.cursor
	}
	if a.cursor >= a.offset+visible {
		a.offset = a.cursor - visible + 1
	}
	built := a.engine.Manifest().Built
	now := a.now()
	for i := a.offset; i < len(a.rows) && len(lines) < h; i++ {
		lines = append(lines, " "+a.row(&a.rows[i], cols, i == a.cursor, built, now))
	}
	body := strings.Join(lines, "\n")
	if len(a.rows) == 0 {
		empty := "no requests yet: waiting for agents"
		if len(a.cleared) > 0 {
			empty = "no open requests: waiting for agents"
		}
		body = lines[0] + "\n" + chrome.CenterInBox(empty, w, h-1, a.st.t)
	}
	box := a.chrome.BorderedContent(body, a.width, h)
	pending := 0
	for _, r := range a.rows {
		if r.Status == protocol.StatusPending {
			pending++
		}
	}
	title := a.st.accent.Render(screenRequestsName) + a.st.accent.Render("[") +
		a.st.alt.Render(fmt.Sprint(len(a.rows))) + a.st.accent.Render("]")
	if pending > 0 {
		title += a.st.warn.Render(fmt.Sprintf(" %d pending", pending))
	}
	return chrome.InjectBorderTitle(box, title, a.st.t)
}

func (a *App) header(cols []column) string {
	parts := make([]string, len(cols))
	for i, c := range cols {
		parts[i] = fit(a.st.header.Render(c.title), c.width)
	}
	return strings.Join(parts, "  ")
}

// row draws one request. Padding and gaps take the row's style too, so the
// selected row is highlighted from edge to edge, as in k9s.
func (a *App) row(v *broker.View, cols []column, selected bool, built *manifest.Built, now time.Time) string {
	base := a.rowStyle(v, selected)
	parts := make([]string, len(cols))
	for i, c := range cols {
		if c.id == colCalls {
			parts[i] = fitIn(a.callsCell(callLabels(v, built), c.width, base), c.width, base)
			continue
		}
		text, hot := cell(v, c.id, now)
		style := base
		// A finished request's row is dimmed throughout, its flags and the
		// vetter's findings too: they warn while it can still be approved
		// or killed.
		if hot && !selected && !v.Status.Final() {
			style = a.st.warn
		}
		parts[i] = fitIn(a.st.line(text, style), c.width, base)
	}
	return strings.Join(parts, base.Render("  "))
}

// cell is what a column shows for a request, and whether it warns. CALLS
// is drawn by callsCell.
func cell(v *broker.View, id colID, now time.Time) (string, bool) {
	switch id {
	case colCode:
		return v.Code, false
	case colHost:
		return v.Host, false
	case colSession:
		return sessionLabel(v), false
	case colKind:
		return v.Kind, false
	case colStatus:
		return statusLabel(v), false
	case colAge:
		return age(now.Sub(v.ReceivedAt)), false
	case colFlags:
		flags := flagsLabel(v)
		return flags, flags != ""
	case colVet:
		return vetCell(v)
	case colDesc:
		return v.Description, false
	case colCalls: // drawn by callsCell
	}
	return "", false
}

// sessionLabel is the session's name, or its ID when it has none.
func sessionLabel(v *broker.View) string {
	switch {
	case v.Session == nil:
		return ""
	case v.Session.Name != "":
		return v.Session.Name
	}
	return v.Session.ID
}

// statusLabel is the status, with a "?" when nobody is waiting for the
// result.
func statusLabel(v *broker.View) string {
	if v.Status == protocol.StatusPending && !v.ClientWaiting {
		return string(v.Status) + "?"
	}
	return string(v.Status)
}

// flagsLabel is the "!" column: how many flags the analysis raised, and R
// for redacted output.
func flagsLabel(v *broker.View) string {
	flags := ""
	if n := len(v.Analysis.Flags); n > 0 {
		flags = fmt.Sprint(n)
	}
	if v.Outcome != nil && len(v.Outcome.Redactions) > 0 {
		flags += "R"
	}
	return flags
}

// callsCell fits the calls in width cells, each whole, and counts the ones
// that don't fit, "+3", instead of cutting them off unseen. Only the first
// is ever cut, when it doesn't fit beside the count.
func (a *App) callsCell(labels []string, width int, style lipgloss.Style) string {
	if len(labels) == 0 {
		return ""
	}
	parts := make([]string, len(labels))
	widths := make([]int, len(labels))
	for i, l := range labels {
		parts[i] = a.st.line(l, style)
		widths[i] = lipgloss.Width(parts[i])
	}
	more := func(n int) string { return fmt.Sprintf(" +%d", n) }
	for k := len(parts); k > 0; k-- {
		n := k - 1 // the spaces between them
		for _, w := range widths[:k] {
			n += w
		}
		count := ""
		if k < len(parts) {
			count = more(len(parts) - k)
		}
		if n+len(count) <= width {
			return strings.Join(parts[:k], style.Render(" ")) + style.Render(count)
		}
	}
	if len(parts) == 1 {
		return fit(parts[0], width)
	}
	count := more(len(parts) - 1)
	return fit(parts[0], width-len(count)) + style.Render(count)
}

// rowStyle: open requests stand out, finished ones are dimmed. A running
// request is green: in the bold blue of the column titles, it read as one.
// The cursor's row keeps its color as the background: in one color for
// every row, the cursor hid whether its request was pending, running or
// finished.
func (a *App) rowStyle(v *broker.View, selected bool) lipgloss.Style {
	style := a.st.normal
	switch {
	case v.Status == protocol.StatusPending:
		style = a.st.value
	case v.Status == protocol.StatusRunning:
		style = a.st.good
	case v.Status.Final():
		style = a.st.muted
	}
	if selected {
		return a.st.cursor(style)
	}
	return style
}

// callLabels marks each call vm-ops doesn't have with a trailing "?".
func callLabels(v *broker.View, built *manifest.Built) []string {
	cols := v.Analysis.Columns()
	out := make([]string, 0, len(cols))
	for _, c := range cols {
		if missing(v, c, built) {
			c += "?"
		}
		out = append(out, c)
	}
	return out
}

func missing(v *broker.View, name string, built *manifest.Built) bool {
	if built == nil || strings.Contains(name, "/") {
		return false
	}
	if v.Kind == protocol.KindPython {
		return !strings.HasPrefix(name, ".") && !built.HasModule(name)
	}
	return !built.HasProgram(name)
}

func age(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func (a *App) infoLines() []string {
	kv := func(k, v string) string {
		return a.st.label.Render(fmt.Sprintf("%-9s", k+":")) + " " + v
	}
	runAs := a.st.value.Render(a.info.RunAs)
	if a.info.Testing {
		runAs = a.st.bad.Render(a.info.RunAs)
	}
	pending, running := 0, 0
	for _, r := range a.rows {
		switch r.Status {
		case protocol.StatusPending:
			pending++
		case protocol.StatusRunning:
			running++
		}
	}
	open := a.st.value.Render(fmt.Sprintf("%d pending, %d running", pending, running))
	if pending > 0 {
		open = a.st.warn.Render(fmt.Sprintf("%d pending", pending)) + a.st.value.Render(fmt.Sprintf(", %d running", running))
	}
	lines := []string{
		kv("Listen", a.st.value.Render(a.info.Listen)),
		kv("Run as", runAs),
		kv("Open", open),
		kv("Tools", a.toolsSummary()),
		kv("Vetter", a.vetterInfo()),
		kv("Notify", a.notifyInfo()),
	}
	if n, alert := a.engine.Alerts(); alert != "" {
		lines = append(lines, a.kvRows("Alert", fmt.Sprintf("%s (%d rejected)", alert, n), a.st.bad)...)
	}
	return lines
}

// infoValueColumn is where a header line's value starts, after its label.
const infoValueColumn = 10

// kvRows is a header line whose value can be too long for one row: it
// wraps at spaces, each row in the value column, so the panel never has
// to wrap it from the left edge.
func (a *App) kvRows(label, text string, style lipgloss.Style) []string {
	room := max(min(infoWidth, a.width)-3-infoValueColumn, 10)
	rows := strings.Split(ansi.Wrap(text, room, ""), "\n")
	out := make([]string, len(rows))
	for i, r := range rows {
		lead := a.st.label.Render(fmt.Sprintf("%-*s", infoValueColumn-1, label+":")) + " "
		if i > 0 {
			lead = strings.Repeat(" ", infoValueColumn)
		}
		out[i] = lead + style.Render(r)
	}
	return out
}

func (a *App) toolsSummary() string {
	m := a.engine.Manifest()
	switch {
	case m.Building:
		return a.st.warn.Render("building…")
	case m.Built == nil && m.Err != "":
		return a.st.bad.Render("failed: " + m.Err)
	case m.Built == nil:
		return a.st.muted.Render("not built")
	}
	s := a.st.value.Render("built " + m.Built.Manifest.BuiltAt.Local().Format("15:04"))
	if n := len(m.Built.Issues); n > 0 {
		s += a.st.warn.Render(fmt.Sprintf(", %d issue(s): :tools", n))
	}
	return s
}

func (a *App) shortcuts() []string {
	views := []chrome.Shortcut{{Key: "<1>", Desc: "Requests"}, {Key: "<2>", Desc: "Tools"}}
	var actions []chrome.Shortcut
	switch {
	case a.screen == screenTools:
		actions = []chrome.Shortcut{
			{Key: "<r>", Desc: "Rebuild"},
			{Key: scEsc, Desc: "Back"},
			{Key: scMove, Desc: descScroll},
		}
	case a.item != nil:
		actions = []chrome.Shortcut{
			{Key: "<tab>", Desc: "Next button"},
			{Key: scEnter, Desc: "Press"},
			{Key: "<d>", Desc: "Deny"},
			{Key: "<D>", Desc: "Deny, AI's reason"},
			{Key: scEsc, Desc: "Close"},
			{Key: scMove, Desc: descScroll},
			{Key: scSection, Desc: "Section"},
		}
	default:
		actions = []chrome.Shortcut{
			{Key: scEnter, Desc: "Review"},
			{Key: "<:>", Desc: "Command"},
			{Key: "<?>", Desc: "Help"},
			{Key: "<ctrl-c>", Desc: "Quit"},
		}
	}
	return a.chrome.ShortcutGrid(views, actions)
}
