package escape

import (
	"strings"
	"testing"
)

func TestLine(t *testing.T) {
	cases := []struct {
		name, in, want string
		check          func(Issues) bool
	}{
		{"plain", "kubectl get pods", "kubectl get pods", func(i Issues) bool { return !i.Escaped() && !i.NonASCII }},
		{"escape sequence", "a\x1b[31mred", `a\x1b[31mred`, func(i Issues) bool { return i.Control }},
		{"carriage return", "safe\rrm -rf /", `safe\rrm -rf /`, func(i Issues) bool { return i.CR }},
		{"bidi override", "a\u202eb", "a<U+202E>b", func(i Issues) bool { return i.Bidi }},
		{"zero width", "kube\u200bctl", "kube<U+200B>ctl", func(i Issues) bool { return i.Invisible }},
		{"nbsp", "get pods", "get<U+00A0>pods", func(i Issues) bool { return i.Invisible }},
		{"c1 control", "a\u0085b", `a\u0085b`, func(i Issues) bool { return i.Control }},
		{"invalid utf-8", "a\xffb", `a\xffb`, func(i Issues) bool { return i.InvalidUTF8 }},
		{"newline", "a\nb", `a\nb`, func(i Issues) bool { return i.Control }},
		{"tab", "\tx", "    x", func(i Issues) bool { return !i.Escaped() }},
		{"look-alike", "kubесtl", "kubесtl", func(i Issues) bool { return i.NonASCII && !i.Escaped() }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			segs, iss := Line(tc.in)
			var sb strings.Builder
			for _, s := range segs {
				sb.WriteString(s.Text)
			}
			if sb.String() != tc.want || !tc.check(iss) {
				t.Fatalf("got %q %+v, want %q", sb.String(), iss, tc.want)
			}
		})
	}
}

// Pieces gives what Line gives for the joined pieces, tab stops included,
// however the line is cut between characters: coloring a line can't change
// what the review shows.
func TestPiecesMatchLine(t *testing.T) {
	canon := func(segs []Segment) string {
		var sb strings.Builder
		for _, s := range segs {
			if s.Escaped {
				sb.WriteString("[" + s.Text + "]")
			} else {
				sb.WriteString(s.Text)
			}
		}
		return sb.String()
	}
	for _, line := range []string{"a\tb\tc", "\t\tx = 1\t# tab", "kube\u200bctl\x1b[2Jé\tz", "日本\t語\t", "\xff\tx", ""} {
		want, wantIss := Line(line)
		cuts := make([]int, 0, len(line)+1)
		for i := range line {
			cuts = append(cuts, i)
		}
		cuts = append(cuts, len(line))
		for _, i := range cuts {
			for _, j := range cuts {
				if j < i {
					continue
				}
				pieces, iss := Pieces([]string{line[:i], line[i:j], line[j:]})
				var got []Segment
				for _, p := range pieces {
					got = append(got, p...)
				}
				if canon(got) != canon(want) || iss != wantIss {
					t.Fatalf("%q cut at %d,%d: %q %+v, want %q %+v", line, i, j, canon(got), iss, canon(want), wantIss)
				}
			}
		}
	}
	// A cut inside a character leaves both halves escaped as invalid.
	if _, iss := Pieces([]string{"\xc3", "\xa9"}); !iss.InvalidUTF8 {
		t.Fatal("a split character was not reported")
	}
}

func TestEscapedSegmentsAreMarked(t *testing.T) {
	segs, _ := Line("ok\x1bok")
	if len(segs) != 3 || segs[0].Escaped || !segs[1].Escaped || segs[2].Escaped {
		t.Fatalf("segments = %+v", segs)
	}
}
