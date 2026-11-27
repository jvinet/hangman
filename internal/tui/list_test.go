package tui

import (
	"math"
	"strconv"
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/jvinet/hangman/internal/analyze"
	"github.com/jvinet/hangman/internal/broker"
	"github.com/jvinet/hangman/internal/protocol"
	"github.com/jvinet/hangman/internal/vet"
)

// screenCell is one terminal cell of rendered output: its text and the SGR
// parameters of its foreground and background, "" for the default.
type screenCell struct {
	text, fg, bg string
}

// screenCells decodes one rendered line into terminal cells, following the
// SGR color sequences lipgloss writes.
func screenCells(line string) []screenCell {
	var out []screenCell
	var fg, bg string
	var state byte
	for line != "" {
		seq, width, n, next := ansi.DecodeSequence(line, state, nil)
		state, line = next, line[n:]
		if width > 0 {
			for range width {
				out = append(out, screenCell{text: seq, fg: fg, bg: bg})
			}
			continue
		}
		if params, ok := strings.CutPrefix(seq, "\x1b["); ok && strings.HasSuffix(params, "m") {
			fg, bg = applySGR(strings.TrimSuffix(params, "m"), fg, bg)
		}
	}
	return out
}

// applySGR applies one SGR parameter list to the current colors.
func applySGR(params, fg, bg string) (string, string) {
	ps := strings.Split(params, ";")
	for i := 0; i < len(ps); i++ {
		switch p := ps[i]; {
		case p == "" || p == "0":
			fg, bg = "", ""
		case p == "39":
			fg = ""
		case p == "49":
			bg = ""
		case (p == "38" || p == "48") && i+1 < len(ps):
			n := 3 // 38;5;N
			if ps[i+1] == "2" {
				n = 5 // 38;2;R;G;B
			}
			end := min(i+n, len(ps))
			if p == "38" {
				fg = strings.Join(ps[i:end], ";")
			} else {
				bg = strings.Join(ps[i:end], ";")
			}
			i = end - 1
		case len(p) == 2 && (p[0] == '3' || p[0] == '9') && p[1] <= '7':
			fg = p // 30-37, 90-97
		case len(p) == 2 && p[0] == '4' && p[1] <= '7', len(p) == 3 && p[:2] == "10" && p[2] <= '7':
			bg = p // 40-47, 100-107
		}
	}
	return fg, bg
}

// requestList renders the whole frame the terminal gets, with two pending
// requests and the first one selected. It returns the request table's
// header line and the two rows under it.
func requestList(t *testing.T) (a *App, header, selected, other string) {
	t.Helper()
	a, e, _ := newApp(t)
	submitTo(t, e)
	submitTo(t, e)
	a.Update(changedMsg{})
	if len(a.rows) != 2 || a.cursor != 0 {
		t.Fatalf("rows %d, cursor %d", len(a.rows), a.cursor)
	}
	lines := strings.Split(a.View().Content, "\n")
	for i, line := range lines[:len(lines)-2] {
		plain := ansi.Strip(line)
		if strings.Contains(plain, "CODE") && strings.Contains(plain, "DESCRIPTION") {
			return a, line, lines[i+1], lines[i+2]
		}
	}
	t.Fatal("the frame has no request table header")
	return nil, "", "", ""
}

// TestSelectedRowIsHighlightedEdgeToEdge pins the k9s cursor row: the
// cursor's bar covers every cell between the one-cell margins, the padding
// and the gaps between columns included, and no other row. Its color is
// TestCursorKeepsTheRowColor's.
func TestSelectedRowIsHighlightedEdgeToEdge(t *testing.T) {
	a, _, selected, other := requestList(t)
	if !strings.Contains(ansi.Strip(selected), a.rows[0].Code) || !strings.Contains(ansi.Strip(other), a.rows[1].Code) {
		t.Fatalf("the rows under the header are not the requests:\n%s\n%s", ansi.Strip(selected), ansi.Strip(other))
	}
	row := screenCells(selected)
	if len(row) != a.width {
		t.Fatalf("the selected line is %d cells, want %d", len(row), a.width)
	}
	sel := row[2].bg
	if sel == "" || sel == screenCells(other)[2].bg {
		t.Fatalf("the selected row has no bar: its background is %q, as off the cursor", sel)
	}
	// Cells 0 and len-1 are the border, 1 and len-2 the margins.
	for i, c := range row {
		inside := i >= 2 && i < len(row)-2
		if (c.bg == sel) != inside {
			t.Errorf("cell %d (%q): background %q, highlighted should be %v", i, c.text, c.bg, inside)
		}
	}
	for i, c := range screenCells(other) {
		if c.bg == sel {
			t.Fatalf("cell %d of the unselected row is highlighted", i)
		}
	}
}

// The cursor's row is drawn as k9s draws it: the row's own color becomes
// the background. So the row the cursor is on still shows its request's
// status: pending, running and finished requests each get a bar of their
// own color, and the text on it reads at 4.5:1 or better, WCAG's AA for
// text.
func TestCursorKeepsTheRowColor(t *testing.T) {
	a, _, _ := newApp(t)
	a.rows = []broker.View{
		{Code: "PEND", Status: protocol.StatusPending},
		{Code: "RUNS", Status: protocol.StatusRunning},
		{Code: "DONE", Status: protocol.StatusCompleted},
		{Code: "DENY", Status: protocol.StatusDenied},
	}
	w, h := a.contentSize()
	// line draws the list with the cursor on row cursor and returns the
	// cells of row i. Cells 0 and len-1 are the border, 1 and len-2 the
	// margins.
	line := func(i, cursor int) []screenCell {
		a.cursor = cursor
		return screenCells(strings.Split(a.listContent(w, h), "\n")[2+i])
	}
	class := func(s protocol.Status) string {
		if s.Final() {
			return "finished"
		}
		return string(s)
	}
	bars := map[[3]int]string{} // each bar's color, and the class of request it is for
	for i, v := range a.rows {
		own := rgb(t, line(i, (i+1)%len(a.rows))[2].fg) // its code's color, off the cursor
		on := line(i, i)
		for at, c := range on[2 : len(on)-2] {
			if c.bg == "" || rgb(t, c.bg) != own {
				t.Fatalf("%s (%s): cell %d (%q) on the cursor has background %q, want the row's own color %v",
					v.Code, v.Status, at+2, c.text, c.bg, own)
			}
			if strings.TrimSpace(c.text) == "" {
				continue
			}
			if r := contrast(rgb(t, c.fg), own); r < 4.5 {
				t.Errorf("%s (%s): %q on the cursor reads at %.2f:1, want 4.5:1 or better", v.Code, v.Status, c.text, r)
			}
		}
		if other, ok := bars[own]; ok && other != class(v.Status) {
			t.Errorf("the cursor on a %s request is the color it is on a %s one", class(v.Status), other)
		}
		bars[own] = class(v.Status)
	}
}

// rgb is the color an SGR truecolor parameter list sets: "38;2;R;G;B" for
// a foreground, "48;2;R;G;B" for a background.
func rgb(t *testing.T, sgr string) [3]int {
	t.Helper()
	ps := strings.Split(sgr, ";")
	if len(ps) != 5 || ps[1] != "2" {
		t.Fatalf("%q is not a truecolor SGR", sgr)
	}
	var c [3]int
	for i := range c {
		n, err := strconv.Atoi(ps[2+i])
		if err != nil {
			t.Fatalf("%q: %v", sgr, err)
		}
		c[i] = n
	}
	return c
}

// contrast is the WCAG 2 contrast ratio of two colors, from 1 to 21.
func contrast(a, b [3]int) float64 {
	luminance := func(c [3]int) float64 {
		l := 0.0
		for i, weight := range []float64{0.2126, 0.7152, 0.0722} {
			v := float64(c[i]) / 255
			if v <= 0.04045 {
				v /= 12.92
			} else {
				v = math.Pow((v+0.055)/1.055, 2.4)
			}
			l += weight * v
		}
		return l
	}
	la, lb := luminance(a), luminance(b)
	return (max(la, lb) + 0.05) / (min(la, lb) + 0.05)
}

// TestHeaderIsMdtermBlue pins the column titles to mdterm's table-header
// blue, not the peach of the info labels or the text of the rows.
func TestHeaderIsMdtermBlue(t *testing.T) {
	_, line, _, _ := requestList(t)
	want := screenCells(lipgloss.NewStyle().Foreground(colorBlue).Render("x"))[0].fg
	header := screenCells(line)
	titles := 0
	for i, c := range header {
		if i == 0 || i == len(header)-1 || strings.TrimSpace(c.text) == "" {
			continue // the border, and the spaces between titles
		}
		titles++
		if c.fg != want {
			t.Errorf("header cell %d (%q): foreground %q, want %q", i, c.text, c.fg, want)
		}
	}
	if titles == 0 {
		t.Fatal("the header line has no titles")
	}
}

// A running request's row is green, never the color of the column titles:
// in their bold blue, it read as one of them.
func TestRunningRowIsGreen(t *testing.T) {
	a, _, _ := newApp(t)
	a.rows = []broker.View{
		{Code: "SELE", Status: protocol.StatusPending}, // the cursor's row
		{Code: "RUNS", Status: protocol.StatusRunning},
	}
	lines := strings.Split(a.listContent(150, 10), "\n")
	titles, row := screenCells(lines[1]), screenCells(lines[3])
	green := screenCells(a.st.good.Render("x"))[0].fg
	for _, title := range []string{"CODE", "STATUS"} {
		at := strings.Index(ansi.Strip(lines[1]), title)
		at = len([]rune(ansi.Strip(lines[1])[:at]))
		if c := row[at]; c.fg != green || c.fg == titles[at].fg {
			t.Errorf("%s: a running row's cell %q is %q, want green %q, not the title's %q",
				title, c.text, c.fg, green, titles[at].fg)
		}
	}
}

// A finished request's row is dimmed throughout, its ! and AI cells too;
// an open request's flags and the vetter's findings stay yellow.
func TestFinishedRowsAreDimmedThroughout(t *testing.T) {
	a, _, _ := newApp(t)
	a.info.Vetter = "fake"
	flagged := analyze.Analysis{Flags: []analyze.Flag{{Kind: "eval", Detail: "eval runs a string"}}}
	found := &vet.Result{State: vet.Done, Account: &vet.Account{Summary: "x", Warnings: []vet.Finding{{Text: "w"}}}}
	a.rows = []broker.View{
		{Code: "SELE", Status: protocol.StatusPending}, // the cursor's row
		{Code: "PEND", Status: protocol.StatusPending, Analysis: flagged, Vet: found},
		{Code: "RUNS", Status: protocol.StatusRunning, Analysis: flagged, Vet: found},
		{Code: "DONE", Status: protocol.StatusCompleted, Analysis: flagged, Vet: found},
		{Code: "DENY", Status: protocol.StatusDenied, Analysis: flagged, Vet: found},
	}
	lines := strings.Split(a.listContent(150, 10), "\n")
	header := screenCells(lines[1])
	column := func(title string) int {
		for i := range header {
			if i+len(title) <= len(header) {
				word := ""
				for _, c := range header[i : i+len(title)] {
					word += c.text
				}
				if word == title {
					return i
				}
			}
		}
		t.Fatalf("no %s column in %q", title, ansi.Strip(lines[1]))
		return 0
	}
	flags, ai := column("!"), column("AI")
	warn := screenCells(a.st.warn.Render("x"))[0].fg
	muted := screenCells(a.st.muted.Render("x"))[0].fg
	for i, v := range a.rows[1:] {
		row := screenCells(lines[3+i])
		want, tone := warn, "yellow"
		if v.Status.Final() {
			want, tone = muted, "dimmed"
		}
		for _, at := range []int{flags, ai} {
			if c := row[at]; c.text != "1" || c.fg != want {
				t.Errorf("%s (%s): cell %q in %q, want 1 %s (%q)", v.Code, v.Status, c.text, c.fg, tone, want)
			}
		}
	}
}
