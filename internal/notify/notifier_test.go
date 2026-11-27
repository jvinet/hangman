package notify

import (
	"strings"
	"testing"
	"time"
)

var (
	t0   = time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	reqA = Request{ID: "a", Code: "AAAA", Host: "vm-dev", Description: "first"}
	reqB = Request{ID: "b", Code: "BBBB", Host: "vm-dev", Description: "second"}
	reqC = Request{ID: "c", Code: "CCCC", Host: "vm-dev", Description: "third"}
)

func at(d time.Duration) time.Time { return t0.Add(d) }

// shown returns the notification's text, or "" when out shows none.
func shown(out string) string {
	if !strings.HasPrefix(out, "\x1b]777;notify;") {
		return ""
	}
	return strings.TrimSuffix(strings.TrimPrefix(out, "\x1b]777;notify;"), "\a")
}

func newTest(remind time.Duration) *Notifier {
	return New(Options{Method: OSC777, Remind: remind})
}

func TestNewRequestIsAnnouncedAtOnce(t *testing.T) {
	n := newTest(0)
	if got := shown(n.Update(t0, []Request{reqA}, false)); got != "hangman: AAAA from vm-dev;first" {
		t.Fatalf("got %q", got)
	}
	if out := n.Update(at(time.Minute), []Request{reqA}, false); out != "" {
		t.Fatalf("announced twice: %q", out)
	}
}

func TestRequestsWithinTheGapShareANotification(t *testing.T) {
	n := newTest(0)
	if got := shown(
		n.Update(t0, []Request{reqA, reqB}, false),
	); got != "hangman: 2 requests waiting;AAAA first; BBBB second" {
		t.Fatalf("burst: %q", got)
	}
	// C arrives a second later: Ghostty would drop a notification now.
	if out := n.Update(at(time.Second), []Request{reqA, reqB, reqC}, false); out != "" {
		t.Fatalf("inside the gap: %q", out)
	}
	if got := shown(n.Update(at(gap), []Request{reqA, reqB, reqC}, false)); got != "hangman: CCCC from vm-dev;third" {
		t.Fatalf("after the gap: %q", got)
	}
}

// With the console in focus the operator sees a new request in the list, so
// nothing is sent, then or when the console loses focus.
func TestFocusedConsoleSendsNothing(t *testing.T) {
	n := newTest(0)
	if out := n.Update(t0, []Request{reqA}, true); out != "" {
		t.Fatalf("focused: %q", out)
	}
	if out := n.Update(at(time.Hour), []Request{reqA}, false); out != "" {
		t.Fatalf("after blur: %q", out)
	}
	if got := shown(n.Update(at(time.Hour+time.Second), []Request{reqA, reqB}, false)); got == "" {
		t.Fatal("a request that came after the blur was not announced")
	}
}

func TestRemindRepeatsTheSameNotification(t *testing.T) {
	n := newTest(time.Minute)
	first := n.Update(t0, []Request{reqA}, false)
	if out := n.Update(at(59*time.Second), []Request{reqA}, false); out != "" {
		t.Fatalf("early reminder: %q", out)
	}
	// The same bytes, so Ghostty replaces the notification instead of
	// stacking another.
	if again := n.Update(at(time.Minute), []Request{reqA}, false); again != first {
		t.Fatalf("reminder %q, first %q", again, first)
	}
	if out := n.Update(at(90*time.Second), []Request{reqA}, false); out != "" {
		t.Fatalf("second reminder too early: %q", out)
	}
	if got := shown(n.Update(at(2*time.Minute), []Request{reqA, reqB}, false)); got != "hangman: BBBB from vm-dev;second" {
		t.Fatalf("a new request goes first: %q", got)
	}
	if got := shown(
		n.Update(at(3*time.Minute), []Request{reqA, reqB}, false),
	); got != "hangman: 2 requests waiting;AAAA first; BBBB second" {
		t.Fatalf("the reminder covers every pending request: %q", got)
	}
	if out := n.Update(at(10*time.Minute), nil, false); out != "" {
		t.Fatalf("reminded with nothing pending: %q", out)
	}
}

// The reminder counts from the last moment the operator was looking.
func TestRemindCountsFromFocus(t *testing.T) {
	n := newTest(time.Minute)
	n.Update(t0, []Request{reqA}, false)
	n.Update(at(5*time.Minute), []Request{reqA}, true)
	if out := n.Update(at(5*time.Minute+59*time.Second), []Request{reqA}, false); out != "" {
		t.Fatalf("reminded a minute after the notification, not after the blur: %q", out)
	}
	if got := shown(n.Update(at(6*time.Minute), []Request{reqA}, false)); got == "" {
		t.Fatal("no reminder a minute after the blur")
	}
}

func TestNoRemindByDefault(t *testing.T) {
	n := newTest(0)
	n.Update(t0, []Request{reqA}, false)
	if out := n.Update(at(time.Hour), []Request{reqA}, false); out != "" {
		t.Fatalf("reminded: %q", out)
	}
}

func TestOSC99NotesCloseWhenTheOperatorIsBack(t *testing.T) {
	n := New(Options{Method: OSC99})
	n.Update(t0, []Request{reqA}, false)
	id := noteFor([]Request{reqA}).ID
	closeA := "\x1b]99;i=" + id + ":p=close;\x1b\\"
	if out := n.Update(at(time.Minute), []Request{reqA}, true); out != closeA {
		t.Fatalf("focus: %q, want %q", out, closeA)
	}
	if out := n.Update(at(2*time.Minute), []Request{reqA}, true); out != "" {
		t.Fatalf("closed twice: %q", out)
	}
	n.Update(at(3*time.Minute), []Request{reqA, reqB}, false)
	idB := noteFor([]Request{reqB}).ID
	if out := n.Update(at(4*time.Minute), nil, false); out != "\x1b]99;i="+idB+":p=close;\x1b\\" {
		t.Fatalf("nothing pending: %q", out)
	}
}

func TestBellOnly(t *testing.T) {
	n := New(Options{Method: None, Bell: true})
	if out := n.Update(t0, []Request{reqA}, false); out != "\a" {
		t.Fatalf("got %q", out)
	}
	if New(Options{Method: None}) != nil || New(Options{}) != nil {
		t.Fatal("a notifier that sends nothing")
	}
}

// A test notification ignores focus, and the next real one keeps its distance
// from it.
func TestTestNotification(t *testing.T) {
	n := newTest(0)
	n.Update(t0, nil, true)
	if got := shown(n.Test(t0)); !strings.HasPrefix(got, "hangman: test;") {
		t.Fatalf("test: %q", got)
	}
	if out := n.Update(at(time.Second), []Request{reqA}, false); out != "" {
		t.Fatalf("inside the gap after a test: %q", out)
	}
	if got := shown(n.Update(at(gap), []Request{reqA}, false)); got == "" {
		t.Fatal("not announced after the gap")
	}
}
