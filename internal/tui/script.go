package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/x/ansi"

	"github.com/jvinet/hangman/internal/escape"
	"github.com/jvinet/hangman/internal/highlight"
)

// scriptGutter is how wide the line numbers left of a script's box are.
const scriptGutter = 6

// script draws a script or an aux file in a dim box, with its line numbers
// outside it, colored by its language where that can be done faithfully.
// The box's label names the language, or says why the text isn't colored.
// A wrapped line continues on a row marked ↪, so nothing hides off to the
// right.
func (b *body) script(src string, lang highlight.Lang) {
	lines, label := scriptLines(src, lang)
	inner := max(b.width-scriptGutter-4, 8) // the text, between "│ " and " │"
	margin := b.st.normal.Render(strings.Repeat(" ", scriptGutter))
	space := b.st.normal.Render(" ")
	side := b.st.muted.Render("│")
	b.add(margin + b.st.muted.Render(boxTop(label, inner+4)))
	for i, line := range lines {
		for j, row := range wrapRuns(line, inner) {
			num := b.st.muted.Render(fmt.Sprintf("%*d ", scriptGutter-1, i+1))
			if j > 0 {
				num = b.st.warn.Render(fmt.Sprintf("%*s ", scriptGutter-1, "↪"))
			}
			text := fitIn(b.st.draw(row, b.st.normal), inner, b.st.normal)
			b.add(num + side + space + text + space + side)
		}
	}
	b.add(margin + b.st.muted.Render("╰"+strings.Repeat("─", inner+2)+"╯"))
}

// boxTop draws the top edge of a box width cells wide, with the label set
// into it after the corner.
func boxTop(label string, width int) string {
	if label == "" {
		return "╭" + strings.Repeat("─", width-2) + "╮"
	}
	label = ansi.Truncate(" "+label+" ", width-3, "… ")
	return "╭─" + label + strings.Repeat("─", max(width-3-ansi.StringWidth(label), 0)) + "╮"
}

// scriptLines splits a script into lines of runs, colored when its language
// allows it, and returns the label for its box.
func scriptLines(src string, lang highlight.Lang) ([][]run, string) {
	if lang == highlight.None {
		return plainLines(src), ""
	}
	spans, err := highlight.Highlight(lang, src)
	if err != nil {
		return plainLines(src), string(lang) + " · not highlighted: " + err.Error()
	}
	return spanLines(spans, src), string(lang)
}

// plainLines escapes a script line by line, uncolored. A final newline ends
// the last line rather than starting an empty one.
func plainLines(src string) [][]run {
	lines, _ := escape.Lines(strings.TrimSuffix(src, "\n"))
	out := make([][]run, len(lines))
	for i, segs := range lines {
		out[i] = runs(segs, highlight.Plain)
	}
	return out
}

// spanLines splits the highlighted spans of src at each newline and escapes
// each line's pieces together, so it shows the same lines as plainLines,
// in color.
func spanLines(spans []highlight.Span, src string) [][]run {
	var lines [][]run
	var texts []string
	var classes []highlight.Class
	end := func() {
		pieces, _ := escape.Pieces(texts)
		line := make([]run, 0, len(pieces))
		for i, segs := range pieces {
			line = append(line, runs(segs, classes[i])...)
		}
		lines = append(lines, line)
		texts, classes = texts[:0], classes[:0]
	}
	for _, s := range spans {
		for i, part := range strings.Split(s.Text, "\n") {
			if i > 0 {
				end()
			}
			if part != "" {
				texts = append(texts, part)
				classes = append(classes, s.Class)
			}
		}
	}
	end()
	if strings.HasSuffix(src, "\n") && len(lines) > 1 {
		lines = lines[:len(lines)-1]
	}
	return lines
}
