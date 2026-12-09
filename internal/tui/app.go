// Package tui is the operator's console: a k9s-style list of requests, an
// item view where each request is reviewed and approved or denied, and a
// view of the tool manifest. Approving exists only here.
package tui

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/blairham/tuikit/chrome"
	"github.com/blairham/tuikit/theme"
	"github.com/charmbracelet/x/ansi"

	"github.com/jvinet/hangman/internal/broker"
	"github.com/jvinet/hangman/internal/notify"
	"github.com/jvinet/hangman/internal/protocol"
)

// Info is what the header shows about this broker, and how the console
// notifies the operator.
type Info struct {
	// Notifier sends a desktop notification when a request is waiting. nil
	// sends none.
	Notifier *notify.Notifier
	// TmuxPassthrough reads tmux's allow-passthrough, so the header can say
	// when tmux would drop notifications. nil skips the check.
	TmuxPassthrough func(context.Context) (string, error)
	Listen          string
	RunAs           string
	Version         string
	// Vetter describes the AI vetter for the header, such as "claude
	// (sonnet) as hangman-vetter"; "" when vetting is off. With
	// VetterTesting, it runs as hangman's own account.
	Vetter        string
	Testing       bool // commands run as hangman's own account
	VetterTesting bool // the vetter runs as hangman's own account
}

type screen int

const (
	screenRequests screen = iota
	screenTools
)

const (
	screenRequestsName = "requests"
	screenToolsName    = "tools"
)

// Keys, as tea.KeyPressMsg.String() spells them.
const (
	keyUp     = "up"
	keyDown   = "down"
	keyEsc    = "esc"
	keyEnter  = "enter"
	keyHome   = "home"
	keyEnd    = "end"
	keyPgUp   = "pgup"
	keyPgDown = "pgdown"
	keyCtrlU  = "ctrl+u"
	keyCtrlD  = "ctrl+d"
)

// Shortcut labels.
const (
	scEnter    = "<enter>"
	scEsc      = "<esc>"
	scMove     = "<j/k>"
	scSection  = "<[/]>"
	descScroll = "Scroll"
)

type changedMsg struct{}

type tickMsg time.Time

// spinMsg moves the spinner on a frame.
type spinMsg struct{}

// passthroughMsg carries tmux's allow-passthrough for the console's pane.
type passthroughMsg string

// App is the Bubble Tea model.
type App struct {
	engine      *broker.Engine
	sub         <-chan struct{}
	item        *itemView
	command     *chrome.CommandBar
	prompt      *chrome.Prompt
	modal       *chrome.Modal
	onModal     func()
	cleared     map[string]bool // the finished requests :clear took off the list
	now         func() time.Time
	denyID      string
	flash       string
	passthrough string
	tooSmallMsg string // why ctrl-c didn't quit on a terminal too small
	info        Info
	rows        []broker.View
	st          styles
	chrome      chrome.Chrome
	cursor      int
	offset      int
	toolsTop    int
	width       int
	height      int
	spinFrame   int
	screen      screen
	flashLvl    chrome.StatusBarLevel
	showHelp    bool
	quitReady   bool
	focused     bool // the terminal says the console's pane has focus
	spinning    bool // a spinMsg is on its way
}

// New builds the console for an engine.
func New(e *broker.Engine, info Info) *App {
	t := newTheme()
	a := &App{
		engine:  e,
		sub:     e.Subscribe(),
		info:    info,
		cleared: map[string]bool{},
		now:     time.Now,
		st:      newStyles(t),
		chrome:  chrome.New(chrome.Config{Theme: t, InfoLabelWidth: infoWidth}),
		command: chrome.NewCommandBar(
			t,
			chrome.CommandBarOpts{
				Suggestions: []string{screenRequestsName, screenToolsName, commandClear, commandNotify, "quit"},
			},
		),
		prompt: chrome.NewPrompt(t, chrome.PromptOpts{CharLimit: 500}),
		modal:  chrome.NewModal(t),
	}
	a.rows = e.Snapshot()
	return a
}

// Init starts listening for changes and the clock.
func (a *App) Init() tea.Cmd {
	return tea.Batch(a.waitChange(), tick(), a.checkPassthrough())
}

func (a *App) waitChange() tea.Cmd {
	sub := a.sub
	return func() tea.Msg {
		<-sub
		return changedMsg{}
	}
}

func tick() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg { return tickMsg(t) })
}

// Update handles one message, then starts the spinner if something on
// screen now spins.
func (a *App) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	cmd := a.update(msg)
	return a, tea.Batch(cmd, a.startSpin())
}

func (a *App) update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		a.width, a.height = msg.Width, msg.Height
		a.tooSmallMsg = ""
		a.refreshItem()
		a.sizePrompt()
		return nil
	case changedMsg:
		a.refresh()
		return tea.Batch(a.waitChange(), a.notify())
	case tickMsg:
		a.refresh()
		return tea.Batch(tick(), a.notify())
	case spinMsg:
		a.spinning = false
		if a.spins() {
			a.spinFrame++ // spunView draws it
		}
		return nil
	case tea.FocusMsg:
		a.focused = true
		// Coming back is when the operator has just changed tmux's
		// setting, if the header asked them to.
		return tea.Batch(a.notify(), a.checkPassthrough())
	case tea.BlurMsg:
		a.focused = false
		return nil
	case passthroughMsg:
		a.passthrough = string(msg)
		return nil
	case tea.KeyPressMsg:
		if a.tooSmall() {
			return a.tooSmallKey(msg)
		}
		cmd := a.key(msg)
		// A key can open or close a bar, or hide the header or the
		// breadcrumb, and each changes the review's height.
		a.refreshItem()
		return cmd
	case tea.KeyReleaseMsg, tea.PasteMsg, tea.MouseMsg:
		if a.tooSmall() {
			return nil // nothing on screen to take it
		}
	}
	return a.forwardToBars(msg)
}

// spinFrames is the spinner beside the AI vetter's progress, one cell a
// frame. Not the hourglass it replaced: at terminal size, ⧗ reads as a
// capital I, and "⧗ reading the payload" as "I reading the payload". No
// frame is U+2800, the blank pattern, which escape marks as invisible.
var spinFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// spinEvery is how long a frame of the spinner stays.
const spinEvery = 100 * time.Millisecond

// spins says whether anything on screen spins: the open review's AI vetter
// line, while the vetter has the request queued or running.
func (a *App) spins() bool { return a.item != nil && a.item.vetting && !a.tooSmall() }

// startSpin sends the next frame's spinMsg when something spins and none is
// on its way, so only one runs at a time, and none once nothing spins.
func (a *App) startSpin() tea.Cmd {
	if a.spinning || !a.spins() {
		return nil
	}
	a.spinning = true
	return tea.Tick(spinEvery, func(time.Time) tea.Msg { return spinMsg{} })
}

// spinner is the spinner's frame now.
func (a *App) spinner() string { return spinFrames[a.spinFrame%len(spinFrames)] }

// minContentRows is the fewest rows the content box holds. A review, which
// takes the whole box, then shows three of its rows, a blank and its
// buttons.
const minContentRows = 5

// minSize is the smallest terminal the frame fits: the list at its
// narrowest, and the header, a bar and the status line, with
// minContentRows left for the content. A bar or a status line that opens
// later can't push the frame past the terminal.
func (a *App) minSize() (int, int) {
	a.sizeHeader()
	const tall = 1000
	_, inner := a.chrome.ContentInnerSize(a.width, tall, false, true, false, true)
	return listMinWidth(a.info.Vetter != ""), tall - inner + minContentRows
}

// tooSmall says the terminal is smaller than the frame. The console then
// shows only tooSmallView, and takes only the keys tooSmallKey does.
func (a *App) tooSmall() bool {
	w, h := a.minSize()
	return a.width < w || a.height < h
}

// tooSmallKey handles a key on a terminal too small for the frame. No key
// approves, denies or kills on a screen that shows none of it. ctrl-e and
// ctrl-g hide the header and the breadcrumb, which can make the frame fit,
// and ctrl-c quits, but only when no request is open: quitting then asks
// first, and the question couldn't be drawn.
func (a *App) tooSmallKey(msg tea.KeyPressMsg) tea.Cmd {
	switch msg.String() {
	case chrome.KeyToggleHeader:
		a.chrome.ToggleHeader()
		a.refreshItem()
	case chrome.KeyToggleCrumbs:
		a.chrome.ToggleCrumbs()
		a.refreshItem()
	case "ctrl+c":
		if n := a.openRequests(); n > 0 {
			a.tooSmallMsg = fmt.Sprintf("%d request(s) open: make the terminal bigger to quit", n)
			return nil
		}
		return tea.Quit
	}
	return nil
}

// tooSmallView is all a terminal too small for the frame shows: the size
// the console needs, how many requests wait, and the header's alert.
func (a *App) tooSmallView(minW, minH int) string {
	type part struct {
		style lipgloss.Style
		text  string
	}
	parts := []part{
		{a.st.warn, "terminal too small"},
		{a.st.value, fmt.Sprintf("%dx%d, hangman needs %dx%d", a.width, a.height, minW, minH)},
	}
	pending := 0
	for _, r := range a.rows {
		if r.Status == protocol.StatusPending {
			pending++
		}
	}
	if pending > 0 {
		parts = append(parts, part{a.st.warn, fmt.Sprintf("%d pending", pending)})
	}
	if _, alert := a.engine.Alerts(); alert != "" {
		parts = append(parts, part{a.st.bad, "alert: " + alert})
	}
	if a.tooSmallMsg != "" {
		parts = append(parts, part{a.st.muted, a.tooSmallMsg})
	}
	var rows []string
	for _, p := range parts {
		for r := range strings.SplitSeq(ansi.Wrap(p.text, a.width, ""), "\n") {
			rows = append(rows, p.style.Render(r))
		}
	}
	rows = rows[:min(len(rows), a.height)]
	box := lipgloss.NewStyle().Width(a.width).Height(a.height).Align(lipgloss.Center, lipgloss.Center)
	if a.st.t.PaintBackground {
		box = box.Background(a.st.t.Bg)
		return theme.ReassertBackground(box.Render(strings.Join(rows, "\n")), theme.BackgroundSeq(a.st.t.Bg))
	}
	return box.Render(strings.Join(rows, "\n"))
}

// forwardToBars passes non-key messages (cursor blink) to an open bar.
func (a *App) forwardToBars(msg tea.Msg) tea.Cmd {
	switch {
	case a.prompt.Active():
		_, cmd := a.prompt.Update(msg, a.denyDispatch)
		return cmd
	case a.command.Active():
		_, cmd := a.command.Update(msg, a.runCommand)
		return cmd
	}
	return nil
}

// refresh reads the requests again, leaving out the ones :clear took off
// the list.
func (a *App) refresh() {
	a.rows = slices.DeleteFunc(a.engine.Snapshot(), func(v broker.View) bool { return a.cleared[v.ID] })
	a.cursor = min(a.cursor, max(len(a.rows)-1, 0))
	a.refreshItem()
}

func (a *App) key(msg tea.KeyPressMsg) tea.Cmd {
	if msg.String() == "ctrl+c" && !a.prompt.Active() && !a.modal.Active() {
		return a.requestQuit()
	}
	switch {
	case a.modal.Active():
		_, cmd := a.modal.Update(msg, a.modalDispatch)
		return cmd
	case a.prompt.Active():
		_, cmd := a.prompt.Update(msg, a.denyDispatch)
		return cmd
	case a.command.Active():
		_, cmd := a.command.Update(msg, a.runCommand)
		return cmd
	}
	return a.viewKey(msg)
}

// viewKey handles a key that no bar or dialog took. ctrl-e, ctrl-g, ? and :,
// and the header's <1> and <2>, do the same in every view, the review
// included; any other key goes to the view on screen.
func (a *App) viewKey(msg tea.KeyPressMsg) tea.Cmd {
	switch msg.String() {
	case chrome.KeyToggleHeader:
		a.chrome.ToggleHeader()
		return nil
	case chrome.KeyToggleCrumbs:
		a.chrome.ToggleCrumbs()
		return nil
	}
	if a.showHelp {
		a.showHelp = false // any other key closes the help
		return nil
	}
	switch msg.String() {
	case "?":
		a.showHelp = true
		return nil
	case ":":
		return a.command.Open()
	case "1":
		a.show(screenRequests)
		return nil
	case "2":
		a.show(screenTools)
		return nil
	}
	switch {
	case a.item != nil:
		return a.itemKey(msg)
	case a.screen == screenTools:
		a.toolsKey(msg)
	default:
		a.listKey(msg)
	}
	return nil
}

// show switches to a view, closing any review: the review takes the request
// list's place, and while it is open, keys go to it.
func (a *App) show(s screen) {
	a.item = nil
	a.screen = s
	if s == screenTools {
		a.toolsTop = 0
	}
}

func (a *App) runCommand(value string) (string, tea.Cmd) {
	switch value {
	case screenRequestsName, "request", "req", "reqs", "1":
		a.show(screenRequests)
	case screenToolsName, "tool", "2":
		a.show(screenTools)
	case "q", "quit", "q!":
		return "", a.requestQuit()
	case "help", "?":
		a.showHelp = true
	case commandClear:
		a.clearFinished()
	case commandNotify:
		return "", a.testNotify()
	default:
		return fmt.Sprintf("unknown command %q (try requests, tools, clear, notify, quit)", value), nil
	}
	return "", nil
}

// openRequests counts the requests that haven't finished.
func (a *App) openRequests() int {
	n := 0
	for _, r := range a.rows {
		if !r.Status.Final() {
			n++
		}
	}
	return n
}

// requestQuit quits, asking first while requests are open: pending ones
// would expire and running ones would be killed.
func (a *App) requestQuit() tea.Cmd {
	open := a.openRequests()
	if open == 0 {
		return tea.Quit
	}
	a.ask(fmt.Sprintf("%d request(s) are open. Quit? Pending ones expire, and running ones are killed.", open),
		"Quit", func() { a.quitReady = true })
	return nil
}

func (a *App) ask(prompt, ok string, onYes func()) {
	a.onModal = onYes
	a.modal.Open(prompt, chrome.ModalOpts{Title: "Confirm", OkLabel: ok, CancelLabel: "Cancel"})
}

func (a *App) modalDispatch(yes bool) (string, tea.Cmd) {
	if a.item != nil {
		a.item.reported = false // an answer is a key, and the report is on screen
	}
	if yes && a.onModal != nil {
		a.onModal()
	}
	a.onModal = nil
	if a.quitReady {
		return "", tea.Quit
	}
	return "", nil
}

func (a *App) setFlash(level chrome.StatusBarLevel, format string, args ...any) {
	a.flash, a.flashLvl = fmt.Sprintf(format, args...), level
}

// View renders the screen.
func (a *App) View() tea.View {
	if a.width == 0 || a.height == 0 {
		v := tea.NewView("Starting hangman…")
		v.AltScreen = true
		return v
	}
	if w, h := a.minSize(); a.width < w || a.height < h {
		v := tea.NewView(a.tooSmallView(w, h))
		v.AltScreen = true
		v.ReportFocus = a.info.Notifier != nil
		return v
	}
	frame := chrome.Frame{
		Width: a.width, Height: a.height,
		InfoLines:      a.sizeHeader(),
		Shortcuts:      a.shortcuts(),
		Content:        a.content(),
		StatusBar:      a.flash,
		StatusBarLevel: a.flashLvl,
		Breadcrumb:     a.breadcrumb(),
		HelpVisible:    a.showHelp,
		Help:           helpPanel(),
		Modal:          a.modal,
	}
	switch {
	case a.prompt.Active():
		frame.Command = a.prompt.Input()
	case a.command.Active():
		frame.Command = a.command.Input()
		if msg := a.command.ErrMsg(); msg != "" {
			frame.StatusBar, frame.StatusBarLevel = msg, chrome.LevelError
		}
	}
	frame.StatusBar = statusRow(frame.StatusBar, max(a.width-4, 20))
	v := tea.NewView(a.chrome.Render(frame))
	v.AltScreen = true
	// Focus reports tell the notifier when the operator is looking.
	v.ReportFocus = a.info.Notifier != nil
	return v
}

// statusRow cuts a status line to its one row of n cells. tuikit reserves
// one row for it but wraps a longer line, which pushed the frame past the
// terminal; it wraps by bytes, so the cut is n bytes.
func statusRow(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := max(n-len("…"), 0)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// infoWidth is the widest the header's info panel gets.
const infoWidth = 64

// sizeHeader tells tuikit how many rows the info panel takes, the way it
// draws them, and returns its lines. tuikit clips the panel at
// InfoPanelRows, six when unset, and sizes the content box from it: the
// Alert line, a seventh, went unseen, and so did every line below one
// that wrapped.
func (a *App) sizeHeader() []string {
	lines := a.infoLines()
	a.chrome.InfoPanelRows = infoRows(lines, a.width)
	return lines
}

// infoRows is how many rows tuikit's info panel takes for lines on a
// terminal width cells wide: the panel is as wide as its widest line and
// three cells more, up to infoWidth, with one of them a margin, and it
// wraps a line wider than that.
func infoRows(lines []string, width int) int {
	w := 0
	for _, l := range lines {
		w = max(w, lipgloss.Width(l))
	}
	w = min(w+3, infoWidth, width)
	return lipgloss.Height(lipgloss.NewStyle().Width(w).PaddingLeft(1).Render(strings.Join(lines, "\n")))
}

func (a *App) contentSize() (int, int) {
	a.sizeHeader()
	barOpen := a.prompt.Active() || a.command.Active()
	_, h := a.chrome.ContentInnerSize(a.width, a.height, false, barOpen, false, a.flash != "")
	return max(a.width-2, 20), max(h, minContentRows)
}

func (a *App) content() string {
	w, h := a.contentSize()
	switch {
	case a.screen == screenTools:
		return a.toolsContent(w, h)
	case a.item != nil:
		return a.itemContent()
	}
	return a.listContent(w, h)
}

func (a *App) breadcrumb() []chrome.Crumb {
	switch {
	case a.screen == screenTools:
		return []chrome.Crumb{{Label: screenRequestsName}, {Label: screenToolsName, Leaf: true}}
	case a.item != nil:
		return []chrome.Crumb{{Label: screenRequestsName}, {Label: a.item.code, Leaf: true}}
	}
	return []chrome.Crumb{{Label: screenRequestsName, Leaf: true}}
}

func helpPanel() chrome.HelpPanel {
	return chrome.HelpPanel{Sections: []chrome.HelpSection{
		{Title: "REQUESTS", Entries: []chrome.HelpEntry{
			{Key: scEnter, Desc: "Review"},
			{Key: scMove, Desc: "Move"},
			{Key: "<:>clear", Desc: "Clear finished"},
			{Key: "<:>tools", Desc: "Tool manifest"},
			{Key: "<:>notify", Desc: "Test notification"},
			{Key: "<ctrl-c>", Desc: "Quit"},
		}},
		{Title: "REVIEW", Entries: []chrome.HelpEntry{
			{Key: "<tab>", Desc: "Next button"},
			{Key: scEnter, Desc: "Press button"},
			{Key: "<d>", Desc: "Deny with a reason"},
			{Key: "<D>", Desc: "Deny with the AI's reason"},
			{Key: "<A>", Desc: "Approve"},
			{Key: scEsc, Desc: "Close"},
			{Key: "<j/k/pgdn>", Desc: descScroll},
			{Key: scSection, Desc: "Prev/next section"},
		}},
		generalHelp(),
	}}
}

// unboundGeneral are the keys in tuikit's GENERAL column that hangman doesn't
// bind: it has no filter, and nothing to reload, since the list redraws
// itself whenever a request changes.
var unboundGeneral = map[string]bool{"</term>": true, "<ctrl-r>": true}

// generalHelp is tuikit's GENERAL column, k9s's shared keys in k9s's words,
// without the keys hangman doesn't bind. A key the help lists must work:
// TestHelpKeysWork presses each one.
func generalHelp() chrome.HelpSection {
	g := chrome.GeneralHelp()
	g.Entries = slices.DeleteFunc(g.Entries, func(e chrome.HelpEntry) bool { return unboundGeneral[e.Key] })
	return g
}
