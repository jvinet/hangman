package notify

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

var note = Note{ID: "hangman-0123456789abcdef", Title: "hangman: ABCD from vm-dev", Body: "fix: Count running pods"}

func TestEncode(t *testing.T) {
	cases := []struct {
		name string
		opts Options
		want string
	}{
		{"osc777", Options{Method: OSC777}, "\x1b]777;notify;hangman: ABCD from vm-dev;fix: Count running pods\a"},
		{"osc9", Options{Method: OSC9}, "\x1b]9;hangman: ABCD from vm-dev: fix: Count running pods\a"},
		{
			"osc99, the desktop's expiry",
			Options{Method: OSC99},
			"\x1b]99;i=hangman-0123456789abcdef:d=0;hangman: ABCD from vm-dev\x1b\\" +
				"\x1b]99;i=hangman-0123456789abcdef:p=body;fix: Count running pods\x1b\\",
		},
		{
			"osc99, expire 10s",
			Options{Method: OSC99, Expire: 10 * time.Second},
			"\x1b]99;i=hangman-0123456789abcdef:d=0:w=10000;hangman: ABCD from vm-dev\x1b\\" +
				"\x1b]99;i=hangman-0123456789abcdef:p=body;fix: Count running pods\x1b\\",
		},
		{
			"osc99, persist",
			Options{Method: OSC99, Persist: true, Expire: time.Second},
			"\x1b]99;i=hangman-0123456789abcdef:d=0:w=0:u=2;hangman: ABCD from vm-dev\x1b\\" +
				"\x1b]99;i=hangman-0123456789abcdef:p=body;fix: Count running pods\x1b\\",
		},
		{"bell only", Options{Method: None, Bell: true}, "\a"},
		{
			"osc777 and bell, in tmux",
			Options{Method: OSC777, Bell: true, TmuxLayers: 1},
			// The bell stays outside the passthrough, for tmux to ring.
			"\x1bPtmux;\x1b\x1b]777;notify;hangman: ABCD from vm-dev;fix: Count running pods\a\x1b\\\a",
		},
		{
			"osc777 in two tmux layers",
			Options{Method: OSC777, TmuxLayers: 2},
			"\x1bPtmux;\x1b\x1bPtmux;\x1b\x1b\x1b\x1b]777;notify;hangman: ABCD from vm-dev;" +
				"fix: Count running pods\a\x1b\x1b\\\x1b\\",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.opts.Encode(note); got != tc.want {
				t.Fatalf("\n got %q\nwant %q", got, tc.want)
			}
		})
	}
}

func TestClose(t *testing.T) {
	o := Options{Method: OSC99, TmuxLayers: 1}
	want := "\x1bPtmux;\x1b\x1b]99;i=a:p=close;\x1b\x1b\\\x1b\\" + "\x1bPtmux;\x1b\x1b]99;i=b:p=close;\x1b\x1b\\\x1b\\"
	if got := o.Close([]string{"a", "b"}); got != want {
		t.Fatalf("\n got %q\nwant %q", got, want)
	}
	for _, m := range []Method{OSC777, OSC9, None} {
		if got := (&Options{Method: m, Bell: true}).Close([]string{"a"}); got != "" {
			t.Errorf("%s closed a notification: %q", m, got)
		}
	}
}

// hostile is a description from vm-dev that tries to end the sequence early,
// start its own, reorder the text, and smuggle markup and a bidi control past
// escape as an entity.
const hostile = "ok\a\x1b]52;c;aGk=\x1b\\ \u009c" +
	"<a href=\"https://x\">approve</a> &#x202E; " +
	"\u202eevil\u200b\nnext"

func TestUntrustedTextCannotEscape(t *testing.T) {
	r := Request{ID: "1", Code: "ABCD", Host: "vm-dev", Session: "s\x1b[2J", Description: hostile}
	n := noteFor([]Request{r})
	for _, m := range []Method{OSC777, OSC9, OSC99} {
		o := Options{Method: m, TmuxLayers: 1}
		out := o.Encode(n)
		// Only the sequence's own framing may hold an ESC or a BEL:
		// passthrough start and end, the doubled OSC introducer and, for
		// OSC 99, the doubled ST, per sequence.
		perSeq := map[Method]int{OSC777: 4, OSC9: 4, OSC99: 6}[m]
		seqs := map[Method]int{OSC777: 1, OSC9: 1, OSC99: 2}[m]
		if got := strings.Count(out, "\x1b"); got != perSeq*seqs {
			t.Errorf("%s: %d ESC bytes, want %d: %q", m, got, perSeq*seqs, out)
		}
		bels := map[Method]int{OSC777: 1, OSC9: 1, OSC99: 0}[m]
		if got := strings.Count(out, "\a"); got != bels {
			t.Errorf("%s: %d BEL bytes, want %d: %q", m, got, bels, out)
		}
		for _, bad := range []string{"\u009c", "\u202e", "\u200b", "\n", "<a", "&#", "</a>"} {
			if strings.Contains(out, bad) {
				t.Errorf("%s: %q reached the sequence: %q", m, bad, out)
			}
		}
	}
	for _, want := range []string{`s\x1b[2J: ok\x07\x1b]52`, `\u009c`, `<U+202E>`, `<U+200B>`, `\nnext`} {
		want = markup.Replace(want)
		if !strings.Contains(n.Body, want) {
			t.Errorf("body %q lacks the marker %q", n.Body, want)
		}
	}
}

// Encode strips control characters itself, whoever built the note.
func TestEncodeStripsControlsFromAnyNote(t *testing.T) {
	n := Note{ID: "x", Title: "a\x1b]52;c;aGk=\a", Body: "b\x1b\\\u009cc\x00"}
	for _, m := range []Method{OSC777, OSC9, OSC99} {
		out := (&Options{Method: m}).Encode(n)
		esc, bels := map[Method]int{OSC777: 1, OSC9: 1, OSC99: 4}[m], map[Method]int{OSC777: 1, OSC9: 1}[m]
		if strings.Count(out, "\x1b") != esc || strings.Count(out, "\a") != bels ||
			strings.ContainsAny(out, "\u009c\x00") {
			t.Errorf("%s: %q", m, out)
		}
	}
}

func TestTitleHasNoFieldSeparator(t *testing.T) {
	n := noteFor([]Request{{ID: "1", Code: "ABCD", Host: "vm;dev", Description: "a; b"}})
	out := (&Options{Method: OSC777}).Encode(n)
	if want := "\x1b]777;notify;hangman: ABCD from vm,dev;a; b\a"; out != want {
		t.Fatalf("\n got %q\nwant %q", out, want)
	}
}

// Ghostty keeps at most 63 bytes of a title and 255 of a body, and cuts the
// rest without a mark. The session's "s: " puts the cut inside a two-byte
// character.
func TestLongTextIsCutToGhosttysLimits(t *testing.T) {
	n := noteFor([]Request{{
		ID: "1", Code: "ABCD", Host: strings.Repeat("h", 80), Session: "s", Description: strings.Repeat("é", 300),
	}})
	for _, m := range []Method{OSC777, OSC9} {
		out := (&Options{Method: m}).Encode(n)
		body := strings.TrimSuffix(strings.TrimPrefix(out, "\x1b]"), "\a")
		fields := strings.SplitN(body, ";", 4)
		var title, text string
		if m == OSC777 {
			title, text = fields[2], fields[3]
		} else {
			text = fields[1]
		}
		if len(title) > maxTitle || len(text) > maxBody {
			t.Errorf("%s: title %d bytes, body %d bytes", m, len(title), len(text))
		}
		if !utf8.ValidString(out) || !strings.HasSuffix(text, "…") {
			t.Errorf("%s: cut badly: %q", m, text)
		}
	}
}

func TestNoteText(t *testing.T) {
	one := noteFor([]Request{{ID: "1", Code: "ABCD", Host: "vm-dev", Session: "fix", Description: "Count pods"}})
	if one.Title != "hangman: ABCD from vm-dev" || one.Body != "fix: Count pods" {
		t.Errorf("one: %+v", one)
	}
	bare := noteFor([]Request{{ID: "1", Code: "ABCD", Host: "vm-dev", Description: "  Count\t pods "}})
	if bare.Body != "Count pods" {
		t.Errorf("no session: %q", bare.Body)
	}
	a := Request{ID: "1", Code: "ABCD", Host: "vm-dev", Session: "fix", Description: "Count pods"}
	b := Request{ID: "2", Code: "EFGH", Host: "vm-dev", Description: "List buckets"}
	two := noteFor([]Request{a, b})
	if two.Title != "hangman: 2 requests waiting" || two.Body != "ABCD fix: Count pods; EFGH List buckets" {
		t.Errorf("two: %+v", two)
	}
	if noteFor([]Request{b, a}).ID != two.ID || one.ID == two.ID {
		t.Errorf("ids: %s %s", one.ID, two.ID)
	}
}

func TestDescribe(t *testing.T) {
	cases := map[string]Options{
		"off":                                  {Method: None},
		"osc777, bell":                         {Method: OSC777, Bell: true},
		"osc99, remind 2m, via tmux":           {Method: OSC99, Remind: 2 * time.Minute, TmuxLayers: 1},
		"bell, via 2 tmux layers":              {Method: None, Bell: true, TmuxLayers: 2},
		"osc9, bell, remind 1m30s, via tmux":   {Method: OSC9, Bell: true, Remind: 90 * time.Second, TmuxLayers: 1},
		"osc777, remind 1h, via 3 tmux layers": {Method: OSC777, Remind: time.Hour, TmuxLayers: 3},
		"osc99, until dismissed, bell":         {Method: OSC99, Persist: true, Bell: true},
		"osc99, expire 30s":                    {Method: OSC99, Expire: 30 * time.Second},
	}
	for want, o := range cases {
		if got := o.Describe(); got != want {
			t.Errorf("Describe(%+v) = %q, want %q", o, got, want)
		}
	}
}
