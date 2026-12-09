package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/blairham/tuikit/chrome"
	"github.com/charmbracelet/x/ansi"

	"github.com/jvinet/hangman/internal/broker"
	"github.com/jvinet/hangman/internal/protocol"
)

// submitWide submits requests with every field the list shows longer than
// its column, and returns their codes.
func submitWide(t *testing.T, a *App, e *broker.Engine) []string {
	t.Helper()
	reqs := []protocol.Request{
		{
			Kind:        protocol.KindBash,
			Session:     &protocol.Session{Harness: "claude-code", Name: "a-session-name-longer-than-its-column"},
			Description: "check the staging API pods after the rollout, then list the recent events in every namespace",
			Script: "kubectl get pods\naws sts get-caller-identity\njq . f.json\npsql -c 'select 1'\ncurl -s x\n" +
				"sed -n 1p f\nawk 1 f\nsort f\nuniq f\nhead f\n",
		},
		{
			Kind: protocol.KindExec, Session: &protocol.Session{ID: "0199a4c2-7d1e-7c55-b2a1-6f3e9d0c8a41"},
			Description: "list namespaces", Argv: []string{"/usr/local/libexec/a-program-with-a-long-path", "ns"},
		},
		{Kind: protocol.KindPython, Description: "count rows", Script: "import json\nimport sqlite3\nprint(1)\n"},
	}
	for i := range reqs {
		reqs[i].ID = protocol.NewID()
		raw, err := json.Marshal(reqs[i])
		if err != nil {
			t.Fatal(err)
		}
		if _, status := e.Submit(
			context.Background(),
			raw,
			"127.0.0.1",
			"a-host-name-longer-than-its-column",
		); status != 202 {
			t.Fatalf("submit: %d", status)
		}
	}
	a.Update(changedMsg{})
	codes := make([]string, len(a.rows))
	for i := range a.rows {
		codes[i] = a.rows[i].Code
	}
	return codes
}

// The list fits every terminal from its narrowest layout up: each request
// on one row, every row inside the terminal, and the columns the operator
// can't spare always there. Until 2026-11-26 its columns needed 106 cells,
// and on a narrower terminal every row wrapped: at 80 columns, a 45-row
// terminal got an 82-row frame.
func TestListFitsEveryWidth(t *testing.T) {
	for _, vetting := range []bool{false, true} {
		info := Info{RunAs: "ops"}
		if vetting {
			info.Vetter = "a-model at claude-code"
		}
		a, e, _ := newAppWith(t, info)
		codes := submitWide(t, a, e)
		always := []string{"CODE", "STATUS", "!", "CALLS", "DESCRIPTI"}
		if vetting {
			always = append(always, "AI")
		}
		// The narrowest list: CODE, STATUS, the flags, the AI vetter's
		// findings, CALLS narrowed, and descMin of description.
		narrowest := map[bool]int{false: 52, true: 57}[vetting]
		if got := listMinWidth(vetting); got != narrowest {
			t.Errorf("vetting %v: the list fits from %d columns, not %d", vetting, got, narrowest)
		}
		const h = 40
		// Every width up to past the last step, then a few wide ones.
		widths := []int{140, 160, 200}
		for w := narrowest; w <= 130; w++ {
			widths = append(widths, w)
		}
		for _, w := range widths {
			a.Update(tea.WindowSizeMsg{Width: w, Height: h})
			frame := strings.Split(ansi.Strip(a.View().Content), "\n")
			if len(frame) != h {
				t.Fatalf("vetting %v, %d columns: the frame has %d rows, not %d", vetting, w, len(frame), h)
			}
			header := -1
			for i, row := range frame {
				if n := ansi.StringWidth(row); n > w {
					t.Fatalf("vetting %v, %d columns: row %d is %d cells wide: %q", vetting, w, i, n, row)
				}
				if strings.Contains(row, "CODE") {
					header = i
				}
			}
			if header < 0 {
				t.Fatalf("vetting %v, %d columns: no header row", vetting, w)
			}
			for _, title := range always {
				if !strings.Contains(frame[header], title) {
					t.Errorf("vetting %v, %d columns: the header has no %s: %q", vetting, w, title, frame[header])
				}
			}
			// Each request takes one row, right below the header.
			for i, code := range codes {
				if !strings.HasPrefix(frame[header+1+i], "│ "+code+" ") {
					t.Errorf("vetting %v, %d columns: row %d isn't %s's: %q", vetting, w, header+1+i, code, frame[header+1+i])
				}
			}
		}
	}
}

// The list spares columns in one order: HOST goes, then KIND; CALLS
// narrows, then SESSION; AGE goes, then SESSION. CODE, STATUS, the flags,
// the AI vetter's findings, CALLS and the description always stay, and the
// description keeps descWant cells until every column that can go has.
func TestListGivesUpColumnsInOrder(t *testing.T) {
	for _, vetting := range []bool{false, true} {
		if cols, _ := listColumns(400, vetting); len(cols) != 9+boolInt(vetting) {
			t.Fatalf("vetting %v: a wide list has %d columns", vetting, len(cols))
		}
		for w := 400; w >= listMinWidth(vetting)-2; w-- {
			cols, ok := listColumns(w, vetting)
			if !ok {
				t.Fatalf("vetting %v: no fit at %d cells, above the narrowest", vetting, w)
			}
			width := func(id colID) int {
				if i := slices.IndexFunc(cols, func(c column) bool { return c.id == id }); i >= 0 {
					return cols[i].width
				}
				return 0
			}
			steps := []bool{
				width(colHost) == 0,
				width(colKind) == 0,
				width(colCalls) <= 14,
				width(colSession) <= 10,
				width(colAge) == 0,
				width(colSession) == 0,
			}
			for i := 1; i < len(steps); i++ {
				if steps[i] && !steps[i-1] {
					t.Errorf("vetting %v, %d cells: step %d taken before step %d: %v", vetting, w, i, i-1, cols)
				}
			}
			for _, id := range []colID{colCode, colStatus, colFlags, colCalls, colDesc} {
				if width(id) == 0 {
					t.Errorf("vetting %v, %d cells: column %d is gone", vetting, w, id)
				}
			}
			if vetting != (width(colVet) > 0) {
				t.Errorf("vetting %v, %d cells: the AI column is wrong", vetting, w)
			}
			if d := width(colDesc); d < descMin || (d < descWant && !steps[len(steps)-1]) {
				t.Errorf("vetting %v, %d cells: the description has %d cells: %v", vetting, w, d, cols)
			}
		}
		if _, ok := listColumns(listMinWidth(vetting)-3, vetting); ok {
			t.Errorf("vetting %v: the list fits below its narrowest", vetting)
		}
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// CALLS shows whole calls and counts the ones it has no room for, so a
// call is never cut off unseen; only the first is ever cut, when it doesn't
// fit beside the count.
func TestCallsCountWhatDoesntFit(t *testing.T) {
	a, _, _ := newApp(t)
	plain := lipgloss.NewStyle()
	for _, c := range []struct {
		labels []string
		width  int
		want   string
	}{
		{nil, 14, ""},
		{[]string{"kubectl"}, 14, "kubectl"},
		{[]string{"kubectl", "aws", "jq"}, 14, "kubectl aws jq"},
		{[]string{"kubectl", "aws", "jq", "psql"}, 14, "kubectl aws +2"},
		{[]string{"kubectl", "aws", "jq", "psql"}, 22, "kubectl aws jq psql"},
		{[]string{"a-program-with-a-long-name"}, 14, "a-program-wit…"},
		{[]string{"a-program-with-a-long-name", "aws"}, 14, "a-program-… +1"},
		{[]string{"kubectl", "aws"}, 9, "kubec… +1"},
	} {
		got := ansi.Strip(a.callsCell(c.labels, c.width, plain))
		if got != c.want {
			t.Errorf("%v in %d cells: %q, want %q", c.labels, c.width, got, c.want)
		}
	}
	// At any width, the cell holds a run of whole calls, or the first one
	// cut, and counts the rest.
	labels := []string{"kubectl", "aws", "jq", "psql", "curl", "sed", "awk"}
	for width := 6; width <= 50; width++ {
		got := ansi.Strip(a.callsCell(labels, width, plain))
		if n := ansi.StringWidth(got); n > width {
			t.Errorf("%d cells: %q is %d wide", width, got, n)
		}
		shown := strings.Fields(got)
		hidden := 0
		if last := shown[len(shown)-1]; strings.HasPrefix(last, "+") {
			shown = shown[:len(shown)-1]
			if _, err := fmt.Sscan(last[1:], &hidden); err != nil {
				t.Fatalf("%d cells: %q", width, got)
			}
		}
		if cut, ok := strings.CutSuffix(shown[0], "…"); ok && strings.HasPrefix(labels[0], cut) {
			shown[0] = labels[0]
		}
		if len(shown)+hidden != len(labels) || !slices.Equal(shown, labels[:len(shown)]) {
			t.Errorf("%d cells: %q doesn't account for every call", width, got)
		}
	}
}

// fitsExactly fails unless frame is h rows of at most w cells.
func fitsExactly(t *testing.T, what, frame string, w, h int) []string {
	t.Helper()
	rows := strings.Split(ansi.Strip(frame), "\n")
	if len(rows) != h {
		t.Errorf("%s, %dx%d: the frame has %d rows", what, w, h, len(rows))
	}
	for i, row := range rows {
		if n := ansi.StringWidth(row); n > w {
			t.Errorf("%s, %dx%d: row %d is %d cells wide: %q", what, w, h, i, n, row)
		}
	}
	return rows
}

// Every screen fills the terminal exactly, at every size the console takes:
// the list, the review with a bar and a status line open, the tools, the
// help and a question. The review shows each of its buttons whole.
func TestEveryScreenFitsTheTerminal(t *testing.T) {
	screens := []struct {
		name string
		open func(a *App)
	}{
		{"list", func(*App) {}},
		{
			"list with a status line",
			func(a *App) { a.setFlash(chrome.LevelInfo, "%s", strings.Repeat("a long status ", 20)) },
		},
		{"list with the command bar", func(a *App) { press(a, char(':')) }},
		{"review", func(a *App) { press(a, enter) }},
		{"review with the deny prompt and a status line", func(a *App) {
			press(a, enter, char('d'))
			a.setFlash(chrome.LevelError, "%s", strings.Repeat("a long error ", 20))
		}},
		{"tools", func(a *App) { press(a, char('2')) }},
		{"help", func(a *App) { press(a, char('?')) }},
		{"question", func(a *App) { press(a, ctrlC) }},
	}
	for _, sc := range screens {
		a, e, _ := newAppWith(t, Info{RunAs: "ops", Vetter: "a-model at claude-code"})
		submitWide(t, a, e)
		sc.open(a)
		review := a.item != nil
		minW, _ := a.minSize()
		for _, w := range []int{minW, minW + 1, 64, 80, 100, 120, 160} {
			a.Update(tea.WindowSizeMsg{Width: w, Height: 200})
			_, minH := a.minSize()
			for _, h := range []int{minH, minH + 1, minH + 3, 30, 50} {
				if h < minH {
					continue
				}
				a.Update(tea.WindowSizeMsg{Width: w, Height: h})
				rows := fitsExactly(t, sc.name, a.View().Content, w, h)
				frame := strings.Join(rows, "\n")
				if strings.Contains(frame, "terminal too small") {
					t.Errorf("%s, %dx%d: too small, at least %dx%d", sc.name, w, h, minW, minH)
				}
				for _, b := range []string{btnClose, btnDeny, btnApprove} {
					if review && !strings.Contains(frame, b) {
						t.Errorf("%s, %dx%d: no whole %s button:\n%s", sc.name, w, h, b, frame)
					}
				}
			}
		}
	}
}

// Below the smallest size the frame takes, the console shows only how big
// the terminal needs to be and what waits, in exactly the terminal.
func TestTooSmallShowsOnlyANotice(t *testing.T) {
	a, e, _ := newAppWith(t, Info{RunAs: "ops", Vetter: "a-model at claude-code"})
	submitTo(t, e)
	a.Update(changedMsg{})
	a.Update(tea.WindowSizeMsg{Width: 120, Height: 200})
	minW, minH := a.minSize()
	if minW != 57 {
		t.Errorf("the console needs %d columns, not 57", minW)
	}
	for _, size := range [][2]int{{minW - 1, 40}, {120, minH - 1}, {40, 10}, {20, 4}, {1, 1}} {
		w, h := size[0], size[1]
		a.Update(tea.WindowSizeMsg{Width: w, Height: h})
		rows := fitsExactly(t, "too small", a.View().Content, w, h)
		frame := strings.Join(strings.Fields(strings.Join(rows, " ")), " ")
		if w < 30 {
			continue
		}
		for _, want := range []string{"terminal too small", fmt.Sprintf("%dx%d, hangman needs", w, h), "1 pending"} {
			if !strings.Contains(frame, want) {
				t.Errorf("%dx%d: the notice lacks %q: %q", w, h, want, frame)
			}
		}
		if strings.Contains(frame, "CODE") {
			t.Errorf("%dx%d: the list shows through: %q", w, h, frame)
		}
	}
}

// On a terminal too small for the frame, no key or paste does anything but
// ctrl-c, ctrl-e and ctrl-g: nothing is approved, denied or killed on a
// screen that shows none of it. Once the frame fits, the keys work again.
func TestTooSmallIgnoresKeys(t *testing.T) {
	small := func(a *App) {
		a.Update(tea.WindowSizeMsg{Width: 160, Height: 50})
		w, _ := a.minSize()
		a.Update(tea.WindowSizeMsg{Width: w - 1, Height: 40})
		if !a.tooSmall() {
			t.Fatal("the terminal isn't too small")
		}
	}
	big := func(a *App) { a.Update(tea.WindowSizeMsg{Width: 160, Height: 50}) }

	t.Run("the list", func(t *testing.T) {
		a, e, _ := newApp(t)
		id := submitTo(t, e)
		a.Update(changedMsg{})
		small(a)
		press(a, enter, tab, tab, enter, char('d'), char(':'), char('?'), char('2'))
		if status(e, id) != protocol.StatusPending || a.item != nil || a.command.Active() || a.showHelp ||
			a.screen != screenRequests {
			t.Fatalf("keys acted on a screen too small: %s, review %v, %s", status(e, id), a.item != nil, where(a))
		}
	})

	t.Run("a review on Approve", func(t *testing.T) {
		a, e, ex := newApp(t)
		id := submitTo(t, e)
		a.Update(changedMsg{})
		big(a)
		press(a, enter, tab, tab)
		if a.item.buttons[a.item.focus] != btnApprove {
			t.Fatalf("focus = %s", a.item.buttons[a.item.focus])
		}
		small(a)
		press(a, enter, char('d'))
		if status(e, id) != protocol.StatusPending || a.prompt.Active() {
			t.Fatalf("a key acted on a review too small to show: %s, deny prompt %v", status(e, id), a.prompt.Active())
		}
		big(a)
		press(a, enter)
		if got := <-ex.started; got != id {
			t.Fatalf("Approve, once shown again, started %s", got)
		}
	})

	t.Run("A on a review", func(t *testing.T) {
		a, e, _ := newApp(t)
		id := submitTo(t, e)
		a.Update(changedMsg{})
		big(a)
		press(a, enter)
		small(a)
		press(a, char('A'))
		if status(e, id) != protocol.StatusPending || a.modal.Active() {
			t.Fatalf("A acted on a review too small to show: %s, question %v", status(e, id), a.modal.Active())
		}
	})

	t.Run("D with the AI vetter's reason on a review", func(t *testing.T) {
		a, e, id := reviewDenied(t, "it uploads the token cache")
		small(a)
		press(a, char('D'))
		if status(e, id) != protocol.StatusPending || a.prompt.Active() {
			t.Fatalf("D acted on a review too small to show: %s, deny prompt %v", status(e, id), a.prompt.Active())
		}
	})

	t.Run("the deny prompt", func(t *testing.T) {
		a, e, _ := newApp(t)
		id := submitTo(t, e)
		a.Update(changedMsg{})
		big(a)
		press(a, enter, char('d'))
		typeText(a, "no")
		small(a)
		a.Update(tea.PasteMsg{Content: " pasted"})
		press(a, char('!'), enter)
		if status(e, id) != protocol.StatusPending || a.prompt.Value() != "no" {
			t.Fatalf("the prompt took input too small to show: %s, %q", status(e, id), a.prompt.Value())
		}
		big(a)
		press(a, enter)
		if v := viewOf(t, e, id); v.Status != protocol.StatusDenied || v.Reason != "no" {
			t.Fatalf("deny, once shown again: %s %q", v.Status, v.Reason)
		}
	})

	t.Run("the question before approving unvetted", func(t *testing.T) {
		a, e, ex, b := vettedApp(t)
		id := submitTo(t, e)
		<-b.calls // the read pass is running
		a.Update(changedMsg{})
		big(a)
		press(a, enter, tab, tab, enter, tab)
		if !a.modal.Active() || !a.modal.OKFocused() {
			t.Fatalf("the question: %v, OK focused %v", a.modal.Active(), a.modal.OKFocused())
		}
		small(a)
		press(a, enter)
		if status(e, id) != protocol.StatusPending || !a.modal.Active() {
			t.Fatalf("the question was answered too small to show: %s", status(e, id))
		}
		big(a)
		press(a, enter)
		if got := <-ex.started; got != id {
			t.Fatalf("yes, once shown again, started %s", got)
		}
	})

	t.Run("ctrl-e and ctrl-g", func(t *testing.T) {
		a, _, _ := newApp(t)
		a.Update(tea.WindowSizeMsg{Width: 120, Height: 200})
		_, h := a.minSize()
		a.Update(tea.WindowSizeMsg{Width: 120, Height: h - 1})
		if !a.tooSmall() {
			t.Fatal("the terminal isn't too small")
		}
		press(a, ctrlE)
		if a.tooSmall() || !strings.Contains(ansi.Strip(a.View().Content), "CODE") {
			t.Fatalf("hiding the header didn't make room for the list")
		}
		press(a, ctrlE, ctrlG)
		if !a.chrome.CrumbsHidden || a.chrome.HeaderHidden {
			t.Fatalf("on a terminal too small: header hidden %v, crumbs hidden %v", a.chrome.HeaderHidden, a.chrome.CrumbsHidden)
		}
	})

	t.Run("ctrl-c", func(t *testing.T) {
		a, e, _ := newApp(t)
		submitTo(t, e)
		a.Update(changedMsg{})
		small(a)
		if _, cmd := a.Update(ctrlC); cmd != nil || a.modal.Active() {
			t.Fatalf("ctrl-c with a request open: cmd %v, question %v", cmd != nil, a.modal.Active())
		}
		if !strings.Contains(ansi.Strip(a.View().Content), "make the terminal bigger to quit") {
			t.Errorf("ctrl-c with a request open didn't say why it didn't quit:\n%s", ansi.Strip(a.View().Content))
		}
		none, _, _ := newApp(t)
		small(none)
		_, cmd := none.Update(ctrlC)
		if cmd == nil {
			t.Fatal("ctrl-c with nothing open didn't quit")
		}
		if _, ok := cmd().(tea.QuitMsg); !ok {
			t.Fatal("ctrl-c with nothing open didn't quit")
		}
	})
}

// The deny prompt's input is as wide as its bar, at any size. Without a
// width, bubbles' textinput drew only the first character of the
// placeholder, the t of "this reason goes back to the agent", and a reason
// wider than the bar wrapped onto rows the frame doesn't have: 303
// characters on a 160x50 terminal made a frame of 52 rows. The prompt's
// text counts too: sized for another prompt, the input overflows the bar.
func TestDenyPromptFitsItsBar(t *testing.T) {
	a, _ := openView(t, "review")
	minW, _ := a.minSize()
	fits := func(when, want string) {
		t.Helper()
		f := frame(a)
		rows := strings.Split(f, "\n")
		if len(rows) != a.height {
			t.Errorf("%s, %d wide: the frame is %d rows, on a terminal of %d", when, a.width, len(rows), a.height)
		}
		for i, row := range rows {
			if n := ansi.StringWidth(row); n > a.width {
				t.Errorf("%s, %d wide: row %d is %d cells", when, a.width, i, n)
			}
		}
		if !strings.Contains(f, want) {
			t.Errorf("%s, %d wide: the prompt doesn't show %q:\n%s", when, a.width, want, f)
		}
	}
	press(a, char('d'))
	fits("opened", "because "+denyPlaceholder)
	reason := strings.Repeat("word ", 60) + "END"
	typeText(a, reason)
	// The cursor is at the end, so the input shows the end of the reason.
	fits("typed", "word END")
	for _, w := range []int{100, minW} {
		a.Update(tea.WindowSizeMsg{Width: w, Height: 50})
		fits("resized", "word END")
	}
	if a.prompt.Value() != reason {
		t.Fatalf("the prompt holds %q, want the whole reason", a.prompt.Value())
	}
}
