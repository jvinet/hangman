package notify

import (
	"maps"
	"slices"
	"strings"
	"time"
)

// gap keeps notifications apart. Ghostty drops one that comes within a
// second of the last, and an identical one within five; ssh and tmux can
// bunch two writes closer together on the way.
const gap = 2 * time.Second

// MinRemind is the shortest reminder interval: anything shorter repeats a
// notification Ghostty would drop as a duplicate.
const MinRemind = 10 * time.Second

// Notifier decides when to notify. The TUI calls it from its update loop,
// so it takes no lock.
type Notifier struct {
	sent      time.Time       // the last notification
	seen      time.Time       // the last notification, or the last moment the console had focus
	announced map[string]bool // pending requests a notification has covered
	open      map[string]bool // OSC 99 notes shown and not yet closed
	opts      Options
}

// New returns a notifier, or nil when o sends nothing.
func New(o Options) *Notifier {
	if !o.Active() {
		return nil
	}
	return &Notifier{opts: o, announced: map[string]bool{}, open: map[string]bool{}}
}

// Options returns the notifier's options.
func (n *Notifier) Options() Options { return n.opts }

// Update returns what to write to the terminal at now, given the pending
// requests, oldest first, and whether the console has focus.
//
// A new request is announced at once, unless the console has focus: the
// operator is looking at the list already. Requests that arrive within the
// gap share the next notification. With Remind set, the notification for
// everything still pending comes back once the console has been out of
// sight that long. OSC 99 notes close when the console gets focus or nothing
// is pending.
func (n *Notifier) Update(now time.Time, pending []Request, focused bool) string {
	live := make(map[string]bool, len(pending))
	for _, r := range pending {
		live[r.ID] = true
	}
	maps.DeleteFunc(n.announced, func(id string, _ bool) bool { return !live[id] })
	var out strings.Builder
	if (focused || len(pending) == 0) && len(n.open) > 0 {
		out.WriteString(n.opts.Close(slices.Sorted(maps.Keys(n.open))))
		clear(n.open)
	}
	if focused {
		n.seen = now
		for id := range live {
			n.announced[id] = true
		}
		return out.String()
	}
	var fresh []Request
	for _, r := range pending {
		if !n.announced[r.ID] {
			fresh = append(fresh, r)
		}
	}
	switch {
	case !n.sent.IsZero() && now.Sub(n.sent) < gap:
	case len(fresh) > 0:
		out.WriteString(n.send(now, fresh))
	case n.opts.Remind > 0 && len(pending) > 0 && now.Sub(n.seen) >= n.opts.Remind:
		out.WriteString(n.send(now, pending))
	}
	return out.String()
}

// Test returns a notification for the operator to check the setup with,
// whatever the focus and the gap.
func (n *Notifier) Test(now time.Time) string {
	n.sent = now
	return n.opts.Encode(Note{
		ID:    "hangman-test",
		Title: "hangman: test",
		Body:  "A notification from the hangman console. Requests will look like this.",
	})
}

func (n *Notifier) send(now time.Time, reqs []Request) string {
	note := noteFor(reqs)
	for _, r := range reqs {
		n.announced[r.ID] = true
	}
	n.sent, n.seen = now, now
	if n.opts.Method == OSC99 {
		n.open[note.ID] = true
	}
	return n.opts.Encode(note)
}
