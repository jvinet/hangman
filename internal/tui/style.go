package tui

import (
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/blairham/tuikit/theme"
	"github.com/charmbracelet/x/ansi"

	"github.com/jvinet/hangman/internal/escape"
	"github.com/jvinet/hangman/internal/highlight"
)

type styles struct {
	normal  lipgloss.Style
	muted   lipgloss.Style
	accent  lipgloss.Style
	alt     lipgloss.Style
	warn    lipgloss.Style
	bad     lipgloss.Style
	good    lipgloss.Style
	label   lipgloss.Style
	value   lipgloss.Style
	header  lipgloss.Style
	escaped lipgloss.Style
	button  lipgloss.Style
	focused lipgloss.Style
	// rule sets the review's sections apart, quote is the bar beside text
	// an agent or a model wrote, and mark is the ▸ of a part of a section.
	rule  lipgloss.Style
	quote lipgloss.Style
	mark  lipgloss.Style
	// syntax colors a script by class. Plain is the caller's base style.
	syntax map[highlight.Class]lipgloss.Style
	t      theme.Theme
}

func newStyles(t theme.Theme) styles {
	st := styles{
		t:      t,
		normal: t.On(t.TableTextColor()),
		muted:  t.MutedStyle,
		// Headings are bold, as in mdterm; text, values and warnings
		// aren't, so they read softly.
		accent:  t.On(t.Accent).Bold(true),
		alt:     t.On(t.AccentAlt).Bold(true),
		warn:    t.On(t.Status.Warn),
		bad:     t.On(t.Status.Error).Bold(true),
		good:    t.On(t.Status.OK),
		label:   t.InfoLabel,
		value:   t.On(t.Value),
		header:  t.On(t.TableHeaderColor()).Bold(true),
		escaped: lipgloss.NewStyle().Background(t.Status.Error).Foreground(t.Bg).Bold(true),
		button:  t.On(t.DialogTextColor()),
		focused: lipgloss.NewStyle().Background(t.DialogButtonFocusColor()).
			Foreground(t.DialogButtonFocusTextColor()).Bold(true),
		rule:   t.On(colorSurface0),
		quote:  t.On(colorQuote),
		mark:   t.On(colorMark),
		syntax: map[highlight.Class]lipgloss.Style{},
	}
	// Foreground colors on the theme's background: a colored background
	// marks an escaped character, whatever class it is in.
	for class, c := range syntaxColors {
		st.syntax[class] = t.On(c)
	}
	return st
}

// cursor is the style of the row the cursor is on, for a row drawn in row.
// The row's own color becomes its background, as in k9s, so the cursor
// still shows the request's status. The text on it is crust, the palette's
// darkest color: it reads at 4.5:1 or better on every row color
// (TestCursorKeepsTheRowColor), where the theme's background, on a finished
// row's gray, reads at 4.4:1.
func (s *styles) cursor(row lipgloss.Style) lipgloss.Style {
	return lipgloss.NewStyle().Background(row.GetForeground()).Foreground(colorCrust).Bold(true)
}

// run is escaped text in one syntax class and one tone. An escaped run is
// a marker.
type run struct {
	text    string
	class   highlight.Class
	tone    tone
	escaped bool
}

// with is r holding text instead, in the same class and tone.
func (r run) with(text string) run {
	r.text = text
	return r
}

// tone is how text is drawn when its syntax class doesn't color it.
// toneBase takes the style of the row the text is on; each other tone is a
// style of the review's own, so that one row can hold a value and a note
// after it, or a label and its value.
type tone uint8

const (
	toneBase tone = iota
	toneValue
	toneMuted
	toneAccent
	toneAlt
	toneLabel
	toneWarn
	toneBad
	toneGood
)

// toned is the style for text in tone t, on a row drawn in base.
func (s *styles) toned(t tone, base lipgloss.Style) lipgloss.Style {
	switch t {
	case toneValue:
		return s.value
	case toneMuted:
		return s.muted
	case toneAccent:
		return s.accent
	case toneAlt:
		return s.alt
	case toneLabel:
		return s.label
	case toneWarn:
		return s.warn
	case toneBad:
		return s.bad
	case toneGood:
		return s.good
	}
	return base
}

func runs(segs []escape.Segment, class highlight.Class) []run {
	out := make([]run, len(segs))
	for i, seg := range segs {
		out[i] = run{text: seg.Text, class: class, escaped: seg.Escaped}
	}
	return out
}

// line renders untrusted text on one row: markers for escaped characters
// stand out, the rest uses base.
func (s *styles) line(text string, base lipgloss.Style) string {
	segs, _ := escape.Line(text)
	return s.draw(runs(segs, highlight.Plain), base)
}

// draw renders runs: a marker in the escaped style whatever its class, a
// Plain run in its tone, on a row drawn in base, any other in its class's
// color.
func (s *styles) draw(row []run, base lipgloss.Style) string {
	var sb strings.Builder
	for _, r := range row {
		style, ok := s.syntax[r.class]
		switch {
		case r.escaped:
			style = s.escaped
		case !ok:
			style = s.toned(r.tone, base)
		}
		sb.WriteString(style.Render(r.text))
	}
	return sb.String()
}

// wrapRuns splits a line into rows of at most width cells. Markers are
// never split.
func wrapRuns(line []run, width int) [][]run {
	width = max(width, 8)
	var rows [][]run
	var row []run
	used := 0
	emit := func() {
		rows = append(rows, row)
		row, used = nil, 0
	}
	for _, r := range line {
		if r.escaped {
			w := len(r.text)
			if used+w > width && used > 0 {
				emit()
			}
			row = append(row, r)
			used += w
			continue
		}
		var cur strings.Builder
		for _, c := range r.text {
			w := ansi.StringWidth(string(c))
			if used+w > width {
				if cur.Len() > 0 {
					row = append(row, r.with(cur.String()))
					cur.Reset()
				}
				emit()
			}
			cur.WriteRune(c)
			used += w
		}
		if cur.Len() > 0 {
			row = append(row, r.with(cur.String()))
		}
	}
	if len(row) > 0 || len(rows) == 0 {
		emit()
	}
	return rows
}

// wrapWords splits a line of prose into rows of at most width cells,
// breaking after a space: a word starts the next row, whole, when it and
// the spaces after it don't fit on this one. Only a word too wide for a row
// of its own is split, as wrapRuns splits it. Every character is kept, so
// the rows join back to the line, and markers are never split.
func wrapWords(line []run, width int) [][]run {
	width = max(width, 8)
	var rows [][]run
	var row []run
	used := 0
	for _, word := range words(line) {
		w := cells(word)
		if used > 0 && used+w > width {
			rows = append(rows, row)
			row, used = nil, 0
		}
		if w > width {
			split := wrapRuns(word, width)
			rows = append(rows, split[:len(split)-1]...)
			word = split[len(split)-1]
			w = cells(word)
		}
		for _, r := range word {
			row = appendRun(row, r)
		}
		used += w
	}
	if len(row) > 0 || len(rows) == 0 {
		rows = append(rows, row)
	}
	return rows
}

// words splits a line into words, each with the spaces after it. A line
// that starts with spaces starts with those alone. A marker is part of the
// word it is in.
func words(line []run) [][]run {
	var out [][]run
	var word []run
	spaces := false // whether word ends in a space
	for _, r := range line {
		if r.escaped {
			if spaces {
				out, word, spaces = append(out, word), nil, false
			}
			word = append(word, r)
			continue
		}
		start := 0
		for i := 0; i < len(r.text); i++ {
			switch {
			case r.text[i] == ' ':
				spaces = true
			case spaces:
				if i > start {
					word = append(word, r.with(r.text[start:i]))
				}
				out, word, spaces, start = append(out, word), nil, false, i
			}
		}
		if start < len(r.text) {
			word = append(word, r.with(r.text[start:]))
		}
	}
	if len(word) > 0 {
		out = append(out, word)
	}
	return out
}

// cells is how many cells runs take, measured as wrapRuns measures them.
func cells(rs []run) int {
	n := 0
	for _, r := range rs {
		if r.escaped {
			n += len(r.text)
			continue
		}
		for _, c := range r.text {
			n += ansi.StringWidth(string(c))
		}
	}
	return n
}

// appendRun adds r to the end of row, joined onto the last run when both
// are text in the same class and tone, so the row draws in as few pieces as
// it can.
func appendRun(row []run, r run) []run {
	if n := len(row); n > 0 && !r.escaped && !row[n-1].escaped && row[n-1].class == r.class &&
		row[n-1].tone == r.tone {
		row[n-1].text += r.text
		return row
	}
	return append(row, r)
}

// fitIn is fit with the padding drawn in pad, so a row's background spans
// the whole cell rather than stopping at the end of its text.
func fitIn(s string, width int, pad lipgloss.Style) string {
	if w := lipgloss.Width(s); w < width {
		return s + pad.Render(strings.Repeat(" ", width-w))
	}
	return fit(s, width)
}

// fit pads or truncates a styled string to exactly width cells.
func fit(s string, width int) string {
	if width <= 0 {
		return ""
	}
	if w := lipgloss.Width(s); w > width {
		return ansi.Truncate(s, width, "…")
	} else if w < width {
		return s + strings.Repeat(" ", width-w)
	}
	return s
}
