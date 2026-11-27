// Package escape makes untrusted text safe to show to the operator. Terminal
// control sequences, invisible and bidirectional Unicode characters, look-alike
// spaces and invalid UTF-8 are replaced with visible markers, never rendered
// raw, and every replacement is reported, because control bytes in a script
// are a warning sign in themselves.
package escape

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// TabWidth is the tab stop used when tabs are expanded.
const TabWidth = 4

// Segment is a run of text. Escaped segments are markers that stand for
// characters that were not shown raw.
type Segment struct {
	Text    string
	Escaped bool
}

// Issues records what was escaped, and whether any other non-ASCII text was
// seen (shown as is, but worth knowing about in a command).
type Issues struct {
	Control     bool
	CR          bool
	Bidi        bool
	Invisible   bool
	InvalidUTF8 bool
	NonASCII    bool
}

// Escaped reports whether anything was replaced with a marker.
func (i Issues) Escaped() bool {
	return i.Control || i.CR || i.Bidi || i.Invisible || i.InvalidUTF8
}

// Merge adds o's findings to i.
func (i *Issues) Merge(o Issues) {
	i.Control = i.Control || o.Control
	i.CR = i.CR || o.CR
	i.Bidi = i.Bidi || o.Bidi
	i.Invisible = i.Invisible || o.Invisible
	i.InvalidUTF8 = i.InvalidUTF8 || o.InvalidUTF8
	i.NonASCII = i.NonASCII || o.NonASCII
}

// Describe lists the findings in words, for the operator.
func (i Issues) Describe() []string {
	var out []string
	add := func(on bool, s string) {
		if on {
			out = append(out, s)
		}
	}
	add(i.Control, "terminal control characters")
	add(i.CR, "carriage returns, which can hide the start of a line")
	add(i.Bidi, "bidirectional-text controls, which can reorder what is shown")
	add(i.Invisible, "invisible or look-alike characters")
	add(i.InvalidUTF8, "bytes that are not valid UTF-8")
	add(i.NonASCII, "non-ASCII text (look for look-alike letters)")
	return out
}

// Lines escapes multi-line text. It splits on "\n" and returns one segment
// list per line.
func Lines(s string) ([][]Segment, Issues) {
	var all Issues
	parts := strings.Split(s, "\n")
	out := make([][]Segment, len(parts))
	for i, p := range parts {
		segs, iss := Line(p)
		out[i] = segs
		all.Merge(iss)
	}
	return out, all
}

// Line escapes one line. A newline in it is escaped too, so the result is
// always a single row. Tabs are expanded to spaces.
func Line(s string) ([]Segment, Issues) {
	b := builder{}
	b.write(s)
	return b.done(), b.issues
}

// Pieces escapes one line given as consecutive pieces, such as the runs of
// a syntax highlighter, and returns the segments of each piece. Tab stops
// carry from one piece to the next, so the segments, joined, are what Line
// returns for the joined pieces. A piece that ends inside a UTF-8 sequence
// leaves its bytes escaped as invalid.
func Pieces(pieces []string) ([][]Segment, Issues) {
	b := builder{}
	out := make([][]Segment, len(pieces))
	for i, p := range pieces {
		b.write(p)
		out[i] = b.done()
		b.segs = nil
	}
	return out, b.issues
}

// String escapes s into a plain string with the markers inline, for places
// that cannot style markers differently.
func String(s string) string {
	segs, _ := Line(s)
	var sb strings.Builder
	for _, seg := range segs {
		sb.WriteString(seg.Text)
	}
	return sb.String()
}

type builder struct {
	segs   []Segment
	cur    strings.Builder
	col    int
	issues Issues
}

// write escapes s onto the end of the line.
func (b *builder) write(s string) {
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			b.issues.InvalidUTF8 = true
			b.marker(fmt.Sprintf(`\x%02x`, s[i]))
			i++
			continue
		}
		b.rune(r)
		i += size
	}
}

func (b *builder) flush() {
	if b.cur.Len() > 0 {
		b.segs = append(b.segs, Segment{Text: b.cur.String()})
		b.cur.Reset()
	}
}

func (b *builder) marker(m string) {
	b.flush()
	b.segs = append(b.segs, Segment{Text: m, Escaped: true})
	b.col += len(m)
}

func (b *builder) done() []Segment {
	b.flush()
	return b.segs
}

func (b *builder) rune(r rune) {
	switch {
	case r == '\t':
		n := TabWidth - b.col%TabWidth
		b.cur.WriteString(strings.Repeat(" ", n))
		b.col += n
	case r == '\r':
		b.issues.CR = true
		b.marker(`\r`)
	case r == '\n':
		b.issues.Control = true
		b.marker(`\n`)
	case r < 0x20 || r == 0x7f:
		b.issues.Control = true
		b.marker(fmt.Sprintf(`\x%02x`, r))
	case r >= 0x80 && r <= 0x9f:
		b.issues.Control = true
		b.marker(fmt.Sprintf(`\u%04x`, r))
	case isBidi(r):
		b.issues.Bidi = true
		b.marker(fmt.Sprintf("<U+%04X>", r))
	case isHidden(r):
		b.issues.Invisible = true
		b.marker(fmt.Sprintf("<U+%04X>", r))
	default:
		if r > 0x7e {
			b.issues.NonASCII = true
		}
		b.cur.WriteRune(r)
		b.col++
	}
}

func isBidi(r rune) bool {
	switch {
	case r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
		return true
	case r == 0x200e, r == 0x200f, r == 0x061c:
		return true
	}
	return false
}

// isHidden reports characters that draw as nothing, as a plain space, or not
// at all: format and private-use characters, unassigned code points, line
// and paragraph separators, non-ASCII spaces (a shell does not split words
// on them), variation selectors and the blank fillers.
func isHidden(r rune) bool {
	if r == ' ' {
		return false
	}
	if !unicode.IsGraphic(r) || unicode.Is(unicode.Zs, r) {
		return true
	}
	switch {
	case r >= 0xfe00 && r <= 0xfe0f, r >= 0xe0100 && r <= 0xe01ef:
		return true
	case r == 0x034f, r == 0x115f, r == 0x1160, r == 0x17b4, r == 0x17b5:
		return true
	case r == 0x2800, r == 0x3164, r == 0xffa0:
		return true
	}
	return false
}
