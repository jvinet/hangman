package tui

import (
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"

	"github.com/jvinet/hangman/internal/escape"
	"github.com/jvinet/hangman/internal/highlight"
)

// The review is laid out the way mdterm lays out a Markdown document, from
// blocks: a section with a rule above it, a paragraph, a glyph with prose
// hanging beside it, a label with its value in a column. Every block wraps
// what it draws to the review's width: the pane cuts a row wider than
// itself, and nothing scrolls it sideways, so a row that didn't fit would
// hide its end from the operator.

// piece is text the review draws in one tone. Every piece is escaped when
// it is drawn, hangman's own text too, which passes through unchanged. A
// newline in a piece made by of is escaped like any other control
// character, so text that should fill one row, such as a name, can't start
// a row of its own; in a piece made by lines it ends a line.
type piece struct {
	text  string
	tone  tone
	lines bool
}

// of is s, drawn in tone t as one line.
func (t tone) of(s string) piece { return piece{text: s, tone: t} }

// lines is s, drawn in tone t, with each newline in it ending a line.
func (t tone) lines(s string) piece { return piece{text: s, tone: t, lines: true} }

// lineRuns escapes pieces into lines of runs, split where a piece made by
// lines has a newline. The pieces of a line are escaped together, so tab
// stops carry from one to the next.
func lineRuns(ps []piece) [][]run {
	var lines [][]run
	var texts []string
	var tones []tone
	end := func() {
		segs, _ := escape.Pieces(texts)
		var line []run
		for i, ss := range segs {
			for _, seg := range ss {
				line = appendRun(line, run{text: seg.Text, tone: tones[i], escaped: seg.Escaped})
			}
		}
		lines = append(lines, line)
		texts, tones = texts[:0], tones[:0]
	}
	for _, p := range ps {
		parts := []string{p.text}
		if p.lines {
			parts = strings.Split(p.text, "\n")
		}
		for i, part := range parts {
			if i > 0 {
				end()
			}
			if part != "" {
				texts = append(texts, part)
				tones = append(tones, p.tone)
			}
		}
	}
	end()
	return lines
}

// body builds the review text.
type body struct {
	st    *styles
	lines []string
	// parts are the rows the review's parts start on, in order: [ and ]
	// move between them.
	parts   []int
	width   int
	spinRow int // the row the spinner is drawn on, or -1
}

func (b *body) add(s string) { b.lines = append(b.lines, s) }
func (b *body) blank()       { b.add("") }

// startPart says that a part of the review starts on the next row.
func (b *body) startPart() { b.parts = append(b.parts, len(b.lines)) }

// addBody adds the rows another body drew, and where its parts start.
func (b *body) addBody(o *body) {
	for _, p := range o.parts {
		b.parts = append(b.parts, len(b.lines)+p)
	}
	b.lines = append(b.lines, o.lines...)
}

// text is the rows drawn, one to a line.
func (b *body) text() string { return strings.Join(b.lines, "\n") }

// margin is what starts each row of a block: spaces, and the quote bar when
// an agent or a model wrote the block's text. hangman's own text never has
// the bar, and text from a request can't draw outside its column, so it
// can't pass itself off as hangman's, or take its bar away: a heading
// written into a description is drawn beside the bar, like the rest of it.
type margin struct {
	text  string
	width int
}

// indent is a margin of n spaces.
func indent(n int) margin { return margin{strings.Repeat(" ", n), n} }

// quoted is a margin of n spaces and the quote bar, for text an agent or a
// model wrote.
func (b *body) quoted(n int) margin {
	return margin{strings.Repeat(" ", n) + b.st.quote.Render("┃") + " ", n + 2}
}

// hang draws prose beside a lead: first starts its first row and rest every
// row after it, both lead cells wide, so a label, a glyph or a quote bar
// sits beside the text, and the rows under it line up with the text. The
// prose wraps after a space, and keeps every character.
func (b *body) hang(first, rest string, lead int, ps ...piece) {
	n := 0
	for _, line := range lineRuns(ps) {
		for _, row := range wrapWords(line, b.width-lead) {
			l := rest
			if n == 0 {
				l = first
			}
			b.add(l + b.st.draw(row, b.st.normal))
			n++
		}
	}
}

// para draws prose after a margin.
func (b *body) para(m margin, ps ...piece) { b.hang(m.text, m.text, m.width, ps...) }

// item draws a glyph, and prose that hangs beside it: the rows after the
// first line up with the prose, not with the glyph.
func (b *body) item(m margin, glyph piece, ps ...piece) {
	g, w := b.short(glyph)
	b.hang(m.text+g+" ", m.text+strings.Repeat(" ", w+1), m.width+w+1, ps...)
}

// minColumn is the narrowest a column of prose beside a label gets. When
// the review is narrower than that, the prose starts under the label.
const minColumn = 12

// row draws a label in a column w cells wide, the gap after it included,
// and prose beside it, which wraps under itself, never under the label.
func (b *body) row(m margin, w int, label []piece, ps ...piece) {
	l, lw := b.short(label...)
	if lw >= w || b.width-m.width-w < minColumn {
		b.para(m, label...)
		b.para(margin{m.text + "  ", m.width + 2}, ps...)
		return
	}
	b.hang(m.text+l+strings.Repeat(" ", w-lw), m.text+strings.Repeat(" ", w), m.width+w, ps...)
}

// short draws pieces that fit on one row, such as a label or a glyph, and
// says how many cells they take.
func (b *body) short(ps ...piece) (string, int) {
	line := lineRuns(ps)[0]
	return b.st.draw(line, b.st.normal), cells(line)
}

// kvWidth is how wide a label is, with the space after it.
const kvWidth = 11

// kv draws a label and its value beside it. The value wraps under itself,
// never under the label.
func (b *body) kv(label string, value ...piece) {
	b.row(indent(0), kvWidth, []piece{toneLabel.of(label)}, value...)
}

// kvItems draws a label and a list beside it, one item to a row, each after
// a bullet that its own rows hang from.
func (b *body) kvItems(label string, items [][]piece) {
	pad := strings.Repeat(" ", kvWidth)
	bullet, w := b.short(toneMuted.of("•"))
	for i, it := range items {
		first := pad
		if i == 0 {
			first, _ = b.short(toneLabel.of(fmt.Sprintf("%-*s", kvWidth, label)))
		}
		b.hang(first+bullet+" ", pad+strings.Repeat(" ", w+1), kvWidth+w+1, it...)
	}
}

// ruleWidth is how far a rule reaches, as in mdterm.
const ruleWidth = 60

// ruled sets a part of the review off from the one above it, with a rule.
// The part starts under the rule, so [ and ] bring its first row to the
// top, as mdterm brings a heading: the rule above it scrolls away.
func (b *body) ruled() {
	b.blank()
	b.add(b.st.rule.Render(strings.Repeat("─", min(b.width, ruleWidth))))
	b.blank()
	b.startPart()
}

// section starts a part of the review, as mdterm starts one: a rule, then
// the title, and a note after it in muted text. A note can name text from
// the request, so it wraps like the rest.
func (b *body) section(title string, note ...piece) {
	b.ruled()
	b.heading(title, note...)
}

// heading is a section's title, without the rule.
func (b *body) heading(title string, note ...piece) {
	ps := []piece{toneAccent.of(title)}
	if len(note) > 0 {
		ps = append(append(ps, toneMuted.of(" — ")), note...)
	}
	b.para(indent(0), ps...)
}

// sub starts a part of a section, as mdterm marks a third-level heading:
// with ▸, and a note after the title in muted text.
func (b *body) sub(title string, note ...piece) {
	ps := []piece{toneAlt.of(title)}
	if len(note) > 0 {
		ps = append(append(ps, toneMuted.of(" — ")), note...)
	}
	mark := "  " + b.st.mark.Render("▸") + " "
	b.hang(mark, "    ", 4, ps...)
}

// wrapped shows untrusted text, escaping what can't be shown raw, with each
// line split into rows by wrap.
func (b *body) wrapped(s string, style lipgloss.Style, pad string, wrap func([]run, int) [][]run) {
	lines, _ := escape.Lines(s)
	for _, segs := range lines {
		for _, row := range wrap(runs(segs, highlight.Plain), b.width-len(pad)) {
			b.add(pad + b.st.draw(row, style))
		}
	}
}

// code shows untrusted text with line numbers. A wrapped line continues on
// a row marked ↪, so a long line can't hide anything off to the right.
func (b *body) code(s string, maxLines int) {
	lines, _ := escape.Lines(strings.TrimSuffix(s, "\n"))
	gutter := 5
	for i, segs := range lines {
		if i == maxLines {
			b.para(indent(2), toneWarn.of(fmt.Sprintf("… %d more lines, not shown", len(lines)-maxLines)))
			return
		}
		rows := wrapRuns(runs(segs, highlight.Plain), b.width-gutter-3)
		for j, row := range rows {
			num := fmt.Sprintf("%*d │ ", gutter, i+1)
			if j > 0 {
				num = fmt.Sprintf("%*s ", gutter+2, "↪ ")
				num = b.st.warn.Render(num)
			} else {
				num = b.st.muted.Render(num)
			}
			b.add(num + b.st.draw(row, b.st.normal))
		}
	}
}
