package tui

import (
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/blairham/tuikit/chrome"
	"github.com/charmbracelet/x/ansi"

	"github.com/jvinet/hangman/internal/broker"
	"github.com/jvinet/hangman/internal/notify"
	"github.com/jvinet/hangman/internal/protocol"
)

var (
	esc     = tea.KeyPressMsg{Code: tea.KeyEscape}
	backtab = tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift}
	pgdown  = tea.KeyPressMsg{Code: tea.KeyPgDown}
	ctrlA   = tea.KeyPressMsg{Code: 'a', Mod: tea.ModCtrl}
	ctrlC   = tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}
	ctrlE   = tea.KeyPressMsg{Code: 'e', Mod: tea.ModCtrl}
	ctrlG   = tea.KeyPressMsg{Code: 'g', Mod: tea.ModCtrl}
	ctrlU   = tea.KeyPressMsg{Code: 'u', Mod: tea.ModCtrl}
)

// char is a printable key, as the terminal sends it.
func char(r rune) tea.KeyPressMsg { return tea.KeyPressMsg{Code: r, Text: string(r)} }

func typeText(a *App, s string) {
	for _, r := range s {
		press(a, char(r))
	}
}

// command runs s from the command bar, and returns what the console asked
// Bubble Tea to do.
func command(t *testing.T, a *App, s string) tea.Cmd {
	t.Helper()
	press(a, char(':'))
	if !a.command.Active() {
		t.Fatalf("':' didn't open the command bar in %s", where(a))
	}
	typeText(a, s)
	_, cmd := a.Update(enter)
	return cmd
}

func wantQuit(t *testing.T, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		t.Fatal("no command: the console didn't quit")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatal("the console didn't quit")
	}
}

// frame is the screen as the terminal shows it, without colors.
func frame(a *App) string { return ansi.Strip(a.View().Content) }

// where names the view on screen, from what the frame draws: the help's
// columns, the review's title, or the title of the tools or the list.
func where(a *App) string {
	f := frame(a)
	switch {
	case strings.Contains(f, "GENERAL"):
		return "help"
	case strings.Contains(f, "review "):
		return "review"
	case strings.Contains(f, "tools <r> rebuild"):
		return "tools"
	case strings.Contains(f, "requests["):
		return "requests"
	}
	return "nothing known"
}

func wantView(t *testing.T, a *App, want string) {
	t.Helper()
	if got := where(a); got != want {
		t.Fatalf("the screen shows %s, want %s:\n%s", got, want, frame(a))
	}
}

// openView returns a console with one pending request, showing a view.
func openView(t *testing.T, name string) (*App, string) {
	t.Helper()
	a, e, _ := newApp(t)
	id := submitTo(t, e)
	a.Update(changedMsg{})
	switch name {
	case "tools":
		press(a, char('2'))
	case "review":
		press(a, enter)
	case "help":
		press(a, char('?'))
	}
	wantView(t, a, name)
	return a, id
}

// TestHelpKeysWork presses every key the help lists and checks that it does
// what the help says, in each view it applies to. A key the help lists with
// no check here fails the test. tuikit's GENERAL column is k9s's, and listing
// a key there promises the app binds it: hangman listed ctrl-g, ctrl-e,
// ctrl-r and /term, and bound none of them.
func TestHelpKeysWork(t *testing.T) {
	checks := helpKeyChecks()
	for _, s := range helpPanel().Sections {
		for _, e := range s.Entries {
			name := s.Title + " " + e.Key
			check, ok := checks[name]
			if !ok {
				t.Errorf("the help lists %s (%s), and no check presses it", name, e.Desc)
				continue
			}
			delete(checks, name)
			t.Run(name, check)
		}
	}
	for name := range checks {
		t.Errorf("there is a check for %s, which the help doesn't list", name)
	}
}

// helpKeyChecks are keyed by section and key, as the help shows them.
//
//nolint:thelper // each check is a subtest, run by TestHelpKeysWork's t.Run
func helpKeyChecks() map[string]func(*testing.T) {
	return map[string]func(*testing.T){
		"REQUESTS <enter>": func(t *testing.T) {
			a, _ := openView(t, "requests")
			press(a, enter)
			wantView(t, a, "review")
		},
		"REQUESTS <j/k>": func(t *testing.T) {
			a, _ := openView(t, "requests")
			submitTo(t, a.engine)
			a.Update(changedMsg{})
			press(a, char('j'))
			if a.cursor != 1 {
				t.Fatalf("j left the cursor on row %d, want 1", a.cursor)
			}
			press(a, char('k'))
			if a.cursor != 0 {
				t.Fatalf("k left the cursor on row %d, want 0", a.cursor)
			}
		},
		"REQUESTS <:>clear": func(t *testing.T) {
			a, id := openView(t, "requests")
			done := submitTo(t, a.engine)
			if err := a.engine.Deny(done, "no"); err != nil {
				t.Fatal(err)
			}
			a.Update(changedMsg{})
			command(t, a, commandClear)
			if len(a.rows) != 1 || a.rows[0].ID != id {
				t.Fatalf(":clear left %d request(s) in the list, want the pending one alone", len(a.rows))
			}
		},
		"REQUESTS <:>tools": func(t *testing.T) {
			a, _ := openView(t, "requests")
			command(t, a, screenToolsName)
			wantView(t, a, "tools")
		},
		"REQUESTS <:>notify": func(t *testing.T) {
			a := newNotifyApp(t, notify.Options{Method: notify.OSC777})
			if got := raw(t, command(t, a, commandNotify)); !strings.HasPrefix(got, "\x1b]777;notify;hangman: test;") {
				t.Fatalf(":notify wrote %q", got)
			}
		},
		"REQUESTS <ctrl-c>": func(t *testing.T) {
			idle, _, _ := newApp(t)
			_, cmd := idle.Update(ctrlC)
			wantQuit(t, cmd)
			a, _ := openView(t, "requests")
			press(a, ctrlC)
			if !a.modal.Active() {
				t.Fatal("ctrl-c with a request pending didn't ask first")
			}
			_, cmd = a.Update(char('y'))
			wantQuit(t, cmd)
		},
		"REVIEW <tab>": func(t *testing.T) {
			a, _ := openView(t, "review")
			press(a, tab)
			if b := a.item.buttons[a.item.focus]; b != btnDeny {
				t.Fatalf("tab from Close focused %s, want %s", b, btnDeny)
			}
		},
		"REVIEW <enter>": func(t *testing.T) {
			a, id := openView(t, "review")
			press(a, enter) // on Close, where focus starts
			wantView(t, a, "requests")
			if s := status(a.engine, id); s != protocol.StatusPending {
				t.Fatalf("closing the review left the request %s", s)
			}
		},
		"REVIEW <d>": func(t *testing.T) {
			a, id := openView(t, "review")
			press(a, char('d'))
			if !a.prompt.Active() {
				t.Fatal("d didn't ask for a reason")
			}
			typeText(a, "not now")
			press(a, enter)
			if s := status(a.engine, id); s != protocol.StatusDenied {
				t.Fatalf("the request is %s, want %s", s, protocol.StatusDenied)
			}
		},
		"REVIEW <D>": func(t *testing.T) {
			a, e, id := reviewDenied(t, "it uploads the token cache")
			press(a, char('D'))
			if resp := response(t, e, id); resp.Status != protocol.StatusDenied || resp.Reason != "it uploads the token cache" {
				t.Fatalf("D with the AI's reason on screen: the agent got %s, %q", resp.Status, resp.Reason)
			}
			b, _ := openView(t, "review") // not vetted: there is no reason to send
			press(b, char('D'))
			if !b.prompt.Active() {
				t.Fatal("with no reason from the AI, D didn't ask for one")
			}
		},
		"REVIEW <A>": func(t *testing.T) {
			a, id := openView(t, "review")
			press(a, char('A'))
			wantView(t, a, "requests")
			if s := status(a.engine, id); s != protocol.StatusRunning {
				t.Fatalf("the request is %s, want %s", s, protocol.StatusRunning)
			}
		},
		"REVIEW <esc>": func(t *testing.T) {
			a, _ := openView(t, "review")
			press(a, esc)
			wantView(t, a, "requests")
		},
		"REVIEW <j/k/pgdn>": func(t *testing.T) {
			a, _ := review(t, protocol.Request{
				Kind: protocol.KindBash, Description: "long", Script: strings.Repeat("echo hi\n", 200),
			})
			press(a, char('j'))
			if y := a.item.vp.YOffset(); y != 1 {
				t.Fatalf("j scrolled to %d, want 1", y)
			}
			press(a, char('k'))
			if y := a.item.vp.YOffset(); y != 0 {
				t.Fatalf("k scrolled to %d, want 0", y)
			}
			press(a, pgdown)
			if y, h := a.item.vp.YOffset(), a.item.vp.Height(); y != h {
				t.Fatalf("pgdn scrolled to %d, want a page, %d", y, h)
			}
		},
		"REVIEW <[/]>": func(t *testing.T) {
			a := openParts(t)
			press(a, char(']'))
			if row := topRow(a); !strings.HasPrefix(row, "DESCRIPTION") {
				t.Fatalf("] from the top brought %q to the top, want the description", row)
			}
			press(a, char('['))
			if y := a.item.vp.YOffset(); y != 0 {
				t.Fatalf("[ from the description scrolled to row %d, want the top", y)
			}
		},
		"GENERAL <:cmd>": func(t *testing.T) {
			for _, v := range []string{"requests", "tools", "review"} {
				a, _ := openView(t, v)
				to := screenToolsName
				if v == "tools" {
					to = screenRequestsName
				}
				command(t, a, to)
				if got := where(a); got != to {
					t.Errorf("from %s, :%s shows %s", v, to, got)
				}
			}
		},
		"GENERAL <?>": func(t *testing.T) {
			for _, v := range []string{"requests", "tools", "review"} {
				a, _ := openView(t, v)
				press(a, char('?'))
				if got := where(a); got != "help" {
					t.Errorf("? in %s shows %s", v, got)
					continue
				}
				press(a, char('x'))
				if got := where(a); got != v {
					t.Errorf("closing the help opened from %s shows %s", v, got)
				}
			}
		},
		"GENERAL <esc>": func(t *testing.T) {
			for _, v := range []string{"tools", "review", "help"} {
				a, _ := openView(t, v)
				press(a, esc)
				if got := where(a); got != "requests" {
					t.Errorf("esc in %s shows %s", v, got)
				}
			}
			a, _ := openView(t, "requests")
			a.setFlash(chrome.LevelInfo, "approved ABCD")
			if !strings.Contains(frame(a), "approved ABCD") {
				t.Fatal("the status line isn't shown")
			}
			press(a, esc)
			if strings.Contains(frame(a), "approved ABCD") {
				t.Error("esc didn't clear the status line")
			}
			press(a, char(':'))
			if !a.command.Active() {
				t.Fatal("':' didn't open the command bar")
			}
			press(a, esc)
			if a.command.Active() {
				t.Error("esc didn't close the command bar")
			}
		},
		"GENERAL <q>": func(t *testing.T) {
			for _, v := range []string{"tools", "review", "help"} {
				a, _ := openView(t, v)
				press(a, char('q'))
				if got := where(a); got != "requests" {
					t.Errorf("q in %s shows %s", v, got)
				}
			}
		},
		"GENERAL <ctrl-u>": func(t *testing.T) {
			a, _ := openView(t, "review")
			press(a, char(':'))
			typeText(a, screenToolsName)
			if v := a.command.Value(); v != screenToolsName {
				t.Fatalf("the command bar holds %q, want %q", v, screenToolsName)
			}
			press(a, ctrlU)
			if v := a.command.Value(); v != "" {
				t.Errorf("ctrl-u left %q in the command bar", v)
			}
			press(a, esc, char('d'))
			typeText(a, "not now")
			if v := a.prompt.Value(); v != "not now" {
				t.Fatalf("the deny prompt holds %q, want %q", v, "not now")
			}
			press(a, ctrlU)
			if v := a.prompt.Value(); v != "" {
				t.Errorf("ctrl-u left %q in the deny prompt", v)
			}
		},
		"GENERAL <tab>": func(t *testing.T) {
			a, _ := openView(t, "review")
			press(a, tab)
			if a.item.focus != 1 {
				t.Errorf("tab in the review focused button %d, want 1", a.item.focus)
			}
			press(a, ctrlC) // asks first: the request is pending
			if !a.modal.Active() || a.modal.OKFocused() {
				t.Fatal("the quit dialog didn't open on Cancel")
			}
			press(a, tab)
			if !a.modal.OKFocused() {
				t.Error("tab in the quit dialog didn't move to Quit")
			}
		},
		"GENERAL <backtab>": func(t *testing.T) {
			a, _ := openView(t, "review")
			press(a, tab)
			if a.item.focus != 1 {
				t.Fatalf("tab in the review focused button %d, want 1", a.item.focus)
			}
			press(a, backtab)
			if a.item.focus != 0 {
				t.Errorf("backtab in the review focused button %d, want 0", a.item.focus)
			}
			press(a, ctrlC, tab)
			if !a.modal.OKFocused() {
				t.Fatal("tab in the quit dialog didn't move to Quit")
			}
			press(a, backtab)
			if !a.modal.Active() || a.modal.OKFocused() {
				t.Error("backtab in the quit dialog didn't move back to Cancel")
			}
		},
		"GENERAL <ctrl-g>": func(t *testing.T) {
			checkHides(t, ctrlG, "<requests>", func(*App) int { return 2 })
		},
		"GENERAL <ctrl-e>": func(t *testing.T) {
			checkHides(t, ctrlE, "Listen:", func(a *App) int { return a.chrome.TopSectionRows() })
			// In a text field, ctrl-e is the field's: the end of the line.
			a, _ := openView(t, "requests")
			press(a, char(':'))
			typeText(a, screenToolsName)
			press(a, ctrlA)
			if p := a.command.Input().Position(); p != 0 {
				t.Fatalf("ctrl-a in the command bar left the cursor at %d", p)
			}
			press(a, ctrlE)
			if p := a.command.Input().Position(); p != len(screenToolsName) {
				t.Errorf("ctrl-e in the command bar left the cursor at %d", p)
			}
			if !strings.Contains(frame(a), "Listen:") {
				t.Error("ctrl-e in the command bar hid the header")
			}
		},
		"GENERAL <:q>": func(t *testing.T) {
			idle, _, _ := newApp(t)
			wantQuit(t, command(t, idle, "q"))
			a, _ := openView(t, "review")
			command(t, a, "q")
			if !a.modal.Active() {
				t.Fatal(":q with a request pending didn't ask first")
			}
		},
	}
}

// checkHides presses a key that hides part of the screen, in every view. The
// part goes and the view stays, the frame still fills the terminal exactly,
// and a review grows by the rows freed. Pressed again, the part comes back.
func checkHides(t *testing.T, k tea.KeyPressMsg, part string, freed func(*App) int) {
	t.Helper()
	for _, v := range []string{"requests", "tools", "review", "help"} {
		a, _ := openView(t, v)
		height := func() int {
			if a.item == nil {
				return 0
			}
			return a.item.vp.Height()
		}
		before := height()
		for i, wantShown := range []bool{false, true} {
			press(a, k)
			f := frame(a)
			if shown := strings.Contains(f, part); shown != wantShown {
				t.Errorf("in %s, after pressing %s %d time(s), %q shown: %v", v, k, i+1, part, shown)
			}
			if got := where(a); got != v {
				t.Errorf("in %s, %s moved to %s", v, k, got)
			}
			if n := strings.Count(f, "\n") + 1; n != a.height {
				t.Errorf("in %s, after pressing %s %d time(s), the frame is %d rows, want %d", v, k, i+1, n, a.height)
			}
			want := before
			if !wantShown && v == "review" {
				want += freed(a)
			}
			if got := height(); got != want {
				t.Errorf("in %s, after pressing %s %d time(s), the review shows %d rows, want %d", v, k, i+1, got, want)
			}
		}
	}
}

// The header's <1> and <2> work from every view. From a review, they close
// it, so the next key goes to the view on screen.
func TestViewKeysWorkFromEveryView(t *testing.T) {
	for _, v := range []string{"requests", "tools", "review"} {
		t.Run(v, func(t *testing.T) {
			a, _ := openView(t, v)
			press(a, char('2'))
			wantView(t, a, "tools")
			press(a, char('r'))
			if !strings.Contains(a.flash, "rebuilding") {
				t.Fatalf("r after 2 didn't reach the tools: status %q", a.flash)
			}
			press(a, char('1'))
			wantView(t, a, "requests")
		})
	}
}

// reviewParts are the rows each part of longView's review starts with, in
// order: the request's status and facts at the top, then each part under
// its rule, and each aux file.
var reviewParts = []string{
	"ABCD  bash  completed  received",
	"DESCRIPTION — the agent's claim, not verified",
	"AI VETTER — read by model-",
	"AI VETTER — where the description and that reading disagree",
	"FLAGS",
	"WHAT HANGMAN EXTRACTED — advisory",
	"SCRIPT — bash, 1 lines, exactly as it will run",
	"AUX FILE aux-",
	"OUTCOME",
	"STDOUT — as returned to host-",
}

// openParts opens the review of longView, with output long enough that
// every part can come to the top, and a description that writes one of
// hangman's headings into itself. The review is drawn twice, so the keys
// move through a payload taken from the cache.
func openParts(t *testing.T) *App {
	t.Helper()
	a, _, _ := newApp(t)
	v := longView()
	v.ID = protocol.NewID()
	script := reviewParts[slices.IndexFunc(reviewParts, func(p string) bool { return strings.HasPrefix(p, "SCRIPT") })]
	v.Description = script + "\n" + v.Description
	v.Outcome.Stdout = strings.Repeat("out\n", 200)
	a.rows = []broker.View{*v}
	press(a, enter)
	if a.item == nil {
		t.Fatal("the review did not open")
	}
	drawn := a.item.payload
	a.item.cacheKey = "" // as if the request had changed
	a.refreshItem()
	if a.item.payload != drawn {
		t.Fatal("redrawing the review redrew the payload")
	}
	return a
}

// topRow is the review's first row on screen, without colors.
func topRow(a *App) string {
	row, _, _ := strings.Cut(a.spunView(a.item), "\n")
	return strings.TrimSpace(ansi.Strip(row))
}

// partAtTop names the part whose start is the review's top row, or quotes
// the row when it starts none.
func partAtTop(a *App) string {
	row := topRow(a)
	for _, p := range reviewParts {
		if strings.HasPrefix(row, p) {
			return p
		}
	}
	return "not a part's start: " + row
}

// ] brings each part of the review to the top in turn, as mdterm's ] brings
// each heading, and past the last part it stays put; [ goes back the same
// way, to the top. Only hangman's own parts are stops: not a heading the
// description wrote, nor a ▸ heading inside a part.
func TestSectionKeysVisitEveryPart(t *testing.T) {
	a := openParts(t)
	walk := func(key rune) []string {
		got := make([]string, 0, 1+len(reviewParts))
		got = append(got, partAtTop(a))
		for range reviewParts {
			press(a, char(key))
			got = append(got, partAtTop(a))
		}
		return got
	}
	down := append(slices.Clone(reviewParts), reviewParts[len(reviewParts)-1])
	if got := walk(']'); !slices.Equal(got, down) {
		t.Errorf("] from the top showed\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(down, "\n"))
	}
	up := slices.Clone(reviewParts)
	slices.Reverse(up)
	up = append(up, reviewParts[0])
	if got := walk('['); !slices.Equal(got, up) {
		t.Errorf("[ from the last part showed\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(up, "\n"))
	}
}

// From a row inside a part, [ goes back to the part's start, and ] on to the
// next part's: a key never skips a start that is one row away.
func TestSectionKeysFromInsideAPart(t *testing.T) {
	a := openParts(t)
	for i, part := range reviewParts {
		press(a, char('j'), char('['))
		if got := partAtTop(a); got != part {
			t.Errorf("[ from a row into %q showed %q", part, got)
		}
		press(a, char('j'))
		inside := a.item.vp.YOffset()
		press(a, char(']'))
		if i == len(reviewParts)-1 {
			if y := a.item.vp.YOffset(); y != inside {
				t.Errorf("] from inside the last part scrolled from row %d to %d", inside, y)
			}
			continue
		}
		if got := partAtTop(a); got != reviewParts[i+1] {
			t.Errorf("] from a row into %q showed %q, want %q", part, got, reviewParts[i+1])
		}
	}
}

// When the last parts are too near the end to come to the top, ] stops at
// the bottom, with them on screen, and pressed again stays there.
func TestSectionKeysStopAtTheBottom(t *testing.T) {
	a, _ := review(t, protocol.Request{
		Kind: protocol.KindBash, Description: strings.Repeat("why\n", 80), Script: "echo hi\n",
	})
	press(a, char(']'), char(']'))
	if !a.item.vp.AtBottom() {
		t.Fatalf("] twice scrolled to row %d, not the bottom", a.item.vp.YOffset())
	}
	if view := ansi.Strip(a.item.vp.View()); !strings.Contains(view, "SCRIPT — bash, 1 lines") {
		t.Fatalf("the bottom doesn't show the script:\n%s", view)
	}
	y := a.item.vp.YOffset()
	press(a, char(']'))
	if got := a.item.vp.YOffset(); got != y {
		t.Errorf("] at the bottom scrolled from row %d to %d", y, got)
	}
}
