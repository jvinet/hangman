package tui

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jvinet/hangman/internal/escape"
	"github.com/jvinet/hangman/internal/highlight"
)

func wrapLine(s string, width int) [][]run {
	segs, _ := escape.Line(s)
	return wrapWords(runs(segs, highlight.Plain), width)
}

// rowTexts returns each row's text, its runs joined.
func rowTexts(rows [][]run) []string {
	out := make([]string, len(rows))
	for i, row := range rows {
		var sb strings.Builder
		for _, r := range row {
			sb.WriteString(r.text)
		}
		out[i] = sb.String()
	}
	return out
}

// wrapWords ends a row after a space, and splits a word only when it is too
// wide for a row of its own.
func TestWrapWords(t *testing.T) {
	cases := []struct {
		name  string
		in    string
		width int
		want  []string
	}{
		{"breaks after a space", "the quick brown fox", 10, []string{"the quick ", "brown fox"}},
		{"keeps a word's space on its row", "the quick brown", 9, []string{"the ", "quick ", "brown"}},
		{"splits a word too wide for a row", "see abcdefghijklm end", 8, []string{"see ", "abcdefgh", "ijklm ", "end"}},
		{"keeps a marker whole", "ab abcdef\x1bxy", 8, []string{"ab ", "abcdef", `\x1bxy`}},
		{"keeps leading spaces", "  two words", 10, []string{"  two ", "words"}},
		{"keeps spaces wider than a row", "a" + strings.Repeat(" ", 12) + "b", 8, []string{"a       ", "     b"}},
		{"fits on one row", "short", 10, []string{"short"}},
		{"is empty", "", 10, []string{""}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := rowTexts(wrapLine(c.in, c.width)); !slices.Equal(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
	if rows := wrapLine("ab abcdef\x1bxy", 8); !rows[2][0].escaped {
		t.Errorf("the marker isn't drawn as a marker on its row: %+v", rows[2])
	}
}

// FuzzWrapWordsKeepsText: wrapping prose at spaces moves where its rows
// break, never what they say. The rows join back to the line, with each
// marker whole and where it was, every character in the tone it had, and
// fit the width. A row ends inside a word only when the word is too wide
// for a row of its own, and before a word only when that word and the
// spaces after it don't fit on the row.
func FuzzWrapWordsKeepsText(f *testing.F) {
	for _, seed := range []string{
		"the quick brown fox", "", " ", "a  b", "  indented", "trailing  ", "\tx\ty",
		"fine\x1b[2J then more", "a\u202eb c", "日本語の テキスト", "e\u0301 cafe\u0301",
		strings.Repeat("w ", 200), strings.Repeat("x", 300), "a" + strings.Repeat(" ", 40) + "b",
	} {
		f.Add(seed, uint8(0))
		f.Add(seed, uint8(13))
	}
	f.Fuzz(func(t *testing.T, s string, w uint8) {
		width := 10 + int(w)%60
		// The line is a value and a note after it, split where w says.
		split := int(w) % (len(s) + 1)
		line := lineRuns([]piece{toneValue.of(s[:split]), toneMuted.of(s[split:])})[0]
		rows := wrapWords(line, width)
		text, marks := flatten([][]run{line})
		got, gotMarks := flatten(rows)
		if got != text {
			t.Fatalf("the rows join to %q, want %q", got, text)
		}
		if !slices.Equal(gotMarks, marks) {
			t.Fatalf("the rows' markers are %q, want %q", gotMarks, marks)
		}
		if gotTones, tones := tonesOf(rows), tonesOf([][]run{line}); !slices.Equal(gotTones, tones) {
			t.Fatalf("the rows' tones are %v, want %v", gotTones, tones)
		}
		at := 0
		for i, row := range rows {
			if n := cells(row); n > width {
				t.Fatalf("row %d is %d cells, wider than %d: %q", i, n, width, rowTexts(rows))
			}
			if len(row) == 0 && text != "" {
				t.Fatalf("row %d is empty: %q", i, rowTexts(rows))
			}
			if i > 0 {
				if msg := badBreak(text, at, cells(rows[i-1]), width); msg != "" {
					t.Fatalf("row %d of %q at %d cells: %s", i, rowTexts(rows), width, msg)
				}
			}
			at += len(rowTexts(rows[i : i+1])[0])
		}
	})
}

// tonesOf lists the tone of each byte of the rows' text.
func tonesOf(rows [][]run) []tone {
	var out []tone
	for _, row := range rows {
		for _, r := range row {
			for range len(r.text) {
				out = append(out, r.tone)
			}
		}
	}
	return out
}

// flatten joins rows into their text, and lists each marker with where it
// starts in that text.
func flatten(rows [][]run) (string, []string) {
	var sb strings.Builder
	var marks []string
	for _, row := range rows {
		for _, r := range row {
			if r.escaped {
				marks = append(marks, fmt.Sprintf("%d:%s", sb.Len(), r.text))
			}
			sb.WriteString(r.text)
		}
	}
	return sb.String(), marks
}

// badBreak says what is wrong with a row starting at byte p of text, after
// a row prev cells wide, or returns "". A word and the spaces after it are
// one piece: a row may start at a piece that didn't fit on the row before,
// and inside one only when it is too wide for any row, inside its word only
// when the word alone is.
func badBreak(text string, p, prev, width int) string {
	start := func(i int) bool { return i == 0 || text[i-1] == ' ' && text[i] != ' ' }
	l := p
	for !start(l) {
		l--
	}
	r := p + 1
	for r < len(text) && !start(r) {
		r++
	}
	piece := text[l:r]
	switch word := strings.TrimRight(piece, " "); {
	case l == p:
		if prev+widthOf(piece) <= width {
			return fmt.Sprintf("it starts at %q, which fits on the row before", piece)
		}
	case text[p-1] != ' ' && text[p] != ' ':
		if widthOf(word) <= width {
			return fmt.Sprintf("it splits %q, which fits on a row", word)
		}
	case widthOf(piece) <= width:
		return fmt.Sprintf("it splits %q, which fits on a row", piece)
	}
	return ""
}

func widthOf(s string) int { return cells([]run{{text: s}}) }
