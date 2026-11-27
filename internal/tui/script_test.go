package tui

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/jvinet/hangman/internal/highlight"
	"github.com/jvinet/hangman/internal/protocol"
)

// review submits a request and opens it, and returns the review's lines.
func review(t *testing.T, req protocol.Request) (*App, []string) {
	t.Helper()
	a, e, _ := newApp(t)
	req.ID = protocol.NewID()
	raw, _ := json.Marshal(req)
	if _, status := e.Submit(context.Background(), raw, "127.0.0.1", "vm-dev"); status != 202 {
		t.Fatalf("submit: %d", status)
	}
	a.Update(changedMsg{})
	press(a, enter)
	if a.item == nil {
		t.Fatal("the review did not open")
	}
	return a, strings.Split(a.item.vp.GetContent(), "\n")
}

// boxes returns the review's script boxes in order, each from its top edge
// to its bottom edge.
func boxes(lines []string) [][]string {
	var out [][]string
	top := -1
	for i, line := range lines {
		switch plain := ansi.Strip(line); {
		case strings.Contains(plain, "╭"):
			top = i
		case strings.Contains(plain, "╰") && top >= 0:
			out = append(out, lines[top:i+1])
			top = -1
		}
	}
	return out
}

// cellsOf returns the cells of line under the first occurrence of text,
// which must be single-width.
func cellsOf(t *testing.T, line, text string) []screenCell {
	t.Helper()
	cells := screenCells(line)
	for i := range cells {
		var sb strings.Builder
		for _, c := range cells[i:min(i+len([]rune(text)), len(cells))] {
			sb.WriteString(c.text)
		}
		if sb.String() == text {
			return cells[i : i+len([]rune(text))]
		}
	}
	t.Fatalf("%q is not in %q", text, ansi.Strip(line))
	return nil
}

func fgOf(t *testing.T, a *App, class highlight.Class) string {
	t.Helper()
	style, ok := a.st.syntax[class]
	if !ok {
		style = a.st.normal
	}
	return screenCells(style.Render("x"))[0].fg
}

// The script and each aux file sit in a dim box, with the line numbers
// outside it: every row is the body's width, with the box's sides in the
// same two columns, and the label names the language.
func TestReviewBoxesTheScriptAndAuxFiles(t *testing.T) {
	a, lines := review(t, protocol.Request{
		Kind: protocol.KindBash, Description: "box",
		Script: "echo one\n" + strings.Repeat("long ", 60) + "\n",
		AuxFiles: []protocol.AuxFile{
			{Name: "fix.sql", Body: "DELETE FROM t;\n"},
			{Name: "notes.txt", Body: "plain\n"},
		},
	})
	width := a.item.vp.Width() - 2
	dim := screenCells(a.st.muted.Render("│"))[0].fg
	all := boxes(lines)
	if len(all) != 3 {
		t.Fatalf("%d boxes, want 3", len(all))
	}
	for k, label := range []string{" bash ", " sql ", ""} {
		b := all[k]
		top := ansi.Strip(b[0])
		if label != "" && !strings.HasPrefix(strings.TrimLeft(top, " "), "╭─"+label+"─") {
			t.Errorf("top edge %q has no label %q", top, label)
		}
		if label == "" && strings.Trim(top, " ╭─╮") != "" {
			t.Errorf("an unknown language got a label: %q", top)
		}
		for i, line := range b {
			cells := screenCells(line)
			if len(cells) != width {
				t.Fatalf("box line %d is %d cells, want %d: %q", i, len(cells), width, ansi.Strip(line))
			}
			left, right := cells[scriptGutter], cells[width-1]
			if i > 0 && i < len(b)-1 && (left.text != "│" || right.text != "│") {
				t.Errorf("row %d has no sides at columns %d and %d: %q", i, scriptGutter, width-1, ansi.Strip(line))
			}
			if left.fg != dim || right.fg != dim {
				t.Errorf("box line %d's edge is %q/%q, want the dim %q", i, left.fg, right.fg, dim)
			}
		}
	}
	// The long line wraps onto a row marked ↪, inside the box.
	if script := all[0]; !strings.Contains(ansi.Strip(script[3]), "↪ │ ") {
		t.Errorf("the long line didn't wrap onto a ↪ row: %q", ansi.Strip(script[3]))
	}
}

// Each language is colored by its own rules, and a file of no known
// language isn't colored at all.
func TestReviewColorsScripts(t *testing.T) {
	a, lines := review(t, protocol.Request{
		Kind: protocol.KindBash, Description: "colors",
		Script: "rm -rf /tmp/x # gone\nif true; then echo 'two'; fi\n",
		AuxFiles: []protocol.AuxFile{
			{Name: "fix.sql", Body: "DELETE FROM t WHERE a = 'x';\n"},
			{Name: "census.py", Body: "import os  # it's\n"},
			{Name: "notes.txt", Body: "DELETE FROM t;\n"},
		},
	})
	all := boxes(lines)
	if len(all) != 4 {
		t.Fatalf("%d boxes, want 4", len(all))
	}
	sh, sh2, sql, py, txt := all[0][1], all[0][2], all[1][1], all[2][1], all[3][1]
	checks := []struct {
		line, text string
		class      highlight.Class
	}{
		{sh, "rm", highlight.Command},
		{sh, " -rf /tmp/x ", highlight.Plain},
		{sh, "# gone", highlight.Comment},
		{sh2, "if", highlight.Keyword},
		{sh2, "echo", highlight.Command},
		{sh2, "'two'", highlight.String},
		{sh2, "fi", highlight.Keyword},
		{sql, "DELETE", highlight.Keyword},
		{sql, "'x'", highlight.String},
		{py, "import", highlight.Keyword},
		{py, "# it's", highlight.Comment},
		{txt, "DELETE FROM t;", highlight.Plain},
	}
	for _, c := range checks {
		want := fgOf(t, a, c.class)
		for _, cell := range cellsOf(t, c.line, c.text) {
			if cell.fg != want {
				t.Errorf("%q: %q is drawn in %q, want %q", c.text, cell.text, cell.fg, want)
				break
			}
		}
	}
}

// Text that can't be colored faithfully is shown uncolored, the box says
// why, and its markers keep their escaped style.
func TestReviewSaysWhyAScriptIsNotColored(t *testing.T) {
	a, lines := review(t, protocol.Request{
		Kind: protocol.KindBash, Description: "cr", Script: "echo safe\rrm -rf /tmp/x\n",
		AuxFiles: []protocol.AuxFile{{Name: "u7.py", Body: "# coding: utf-7\n# +AAo-print('runs')\n"}},
	})
	all := boxes(lines)
	if len(all) != 2 {
		t.Fatalf("%d boxes, want 2", len(all))
	}
	sh, py := all[0], all[1]
	if top := ansi.Strip(sh[0]); !strings.Contains(top, "bash · not highlighted: it has characters the review escapes") {
		t.Errorf("top edge = %q", top)
	}
	marker := cellsOf(t, sh[1], `\r`)
	if want := screenCells(a.st.escaped.Render("x"))[0].bg; marker[0].bg != want {
		t.Errorf("the \\r marker's background is %q, want %q", marker[0].bg, want)
	}
	for _, cell := range cellsOf(t, sh[1], "rm -rf") {
		if cell.fg != fgOf(t, a, highlight.Plain) {
			t.Fatalf("uncolored text is drawn in %q", cell.fg)
		}
	}
	if top := ansi.Strip(py[0]); !strings.Contains(top, "python · not highlighted: it declares a source encoding") {
		t.Errorf("top edge = %q", top)
	}
}

// The payload is drawn once per width: redrawing the review reuses it, as a
// running request's review does every second, and a resize redraws it.
func TestReviewDrawsThePayloadOncePerWidth(t *testing.T) {
	a, _ := review(t, protocol.Request{Kind: protocol.KindBash, Description: "cache", Script: "echo hi\n"})
	drawn := a.item.payload
	a.item.cacheKey = "" // as if the request had changed
	a.refreshItem()
	if a.item.payload != drawn {
		t.Error("redrawing the review redrew the payload")
	}
	a.Update(tea.WindowSizeMsg{Width: 120, Height: 50})
	if a.item.payload == drawn || a.item.payload.width != a.item.vp.Width()-2 {
		t.Error("a resize kept the payload drawn for the old width")
	}
}

// FuzzScriptKeepsText: coloring a script changes how it is drawn, never
// what it says. Its rows, colors stripped, match the uncolored ones.
func FuzzScriptKeepsText(f *testing.F) {
	for _, seed := range []string{
		"echo hi\n", "cat <<EOF\nbody $X\nEOF\n", "x=1\n\n\n", "", "\n", "a\tb\tc\n\t\td",
		"SELECT 'it''s'; -- c\n", "f\"{x}\" # c\n", "日本 '語'\n", strings.Repeat("w ", 200),
	} {
		f.Add(seed)
	}
	st := newStyles(newTheme())
	f.Fuzz(func(t *testing.T, src string) {
		plain := &body{st: &st, width: 60}
		plain.script(src, highlight.None)
		for _, lang := range []highlight.Lang{highlight.Bash, highlight.Python, highlight.SQL} {
			colored := &body{st: &st, width: 60}
			colored.script(src, lang)
			if len(colored.lines) != len(plain.lines) {
				t.Fatalf("%s: %d lines, uncolored %d", lang, len(colored.lines), len(plain.lines))
			}
			for i := 1; i < len(plain.lines); i++ { // the top edge carries the label
				if got, want := ansi.Strip(colored.lines[i]), ansi.Strip(plain.lines[i]); got != want {
					t.Fatalf("%s line %d: %q, uncolored %q", lang, i, got, want)
				}
			}
		}
	})
}
