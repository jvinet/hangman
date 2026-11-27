// Package notify asks the operator's terminal for a desktop notification
// when a request is waiting, as Claude Code does: an escape sequence the
// terminal turns into a notification, wrapped so that tmux passes it on, and
// optionally the bell. ssh carries both like any other output.
//
// What the sequences can say depends on the terminal. Ghostty 1.4 shows OSC
// 777 and OSC 9 with a title of at most 63 bytes and a body of at most 255,
// and drops a notification that comes within a second of the last one, or
// within five seconds of an identical one. It sets no expiry or urgency, so
// the desktop decides how long a notification stays, and it withdraws them
// when the terminal is focused. Only kitty's OSC 99 can ask for an expiry.
package notify

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jvinet/hangman/internal/escape"
)

// Method is the escape sequence the operator's terminal understands.
type Method string

// The methods. Claude Code sends OSC 777 to Ghostty, OSC 9 to iTerm2 and
// OSC 99 to kitty.
const (
	OSC777 Method = "osc777"
	OSC9   Method = "osc9"
	OSC99  Method = "osc99"
	None   Method = "none"
)

// Methods lists every method, for validation.
var Methods = []Method{OSC777, OSC9, OSC99, None}

// Limits that fit Ghostty, the tightest terminal: it cuts a longer title or
// body short.
const (
	maxTitle = 63
	maxBody  = 255
)

// Options say how to notify.
type Options struct {
	Method Method
	// Remind repeats the notification while requests wait and the console
	// is out of sight. 0 never repeats.
	Remind time.Duration
	// Expire and Persist are for OSC 99 only. Expire closes the
	// notification after that long; Persist keeps it until it is
	// dismissed. Neither leaves it to the desktop.
	Expire time.Duration
	// TmuxLayers is how many tmux servers sit between hangman and the
	// terminal. Each one needs the sequence wrapped once.
	TmuxLayers int
	Persist    bool
	Bell       bool
}

// Note is one notification.
type Note struct {
	// ID stays the same for the same requests, so that an OSC 99 terminal
	// replaces a reminder instead of stacking it, and can close it.
	ID    string
	Title string
	Body  string
}

// Request is what a notification says about one pending request.
type Request struct {
	ID          string
	Code        string
	Host        string
	Session     string // from vm-dev
	Description string // from vm-dev
}

// Active reports whether o sends anything at all.
func (o *Options) Active() bool {
	return (o.Method != None && o.Method != "") || o.Bell
}

// Encode returns the bytes that show n.
func (o *Options) Encode(n Note) string {
	var sb strings.Builder
	title, body := payload(n.Title, maxTitle), payload(n.Body, maxBody)
	switch o.Method {
	case OSC777:
		// Ghostty ends the title at the first ';' and takes the rest
		// as the body.
		sb.WriteString(o.wrap(osc("777;notify;"+strings.ReplaceAll(title, ";", ",")+";"+body, bel)))
	case OSC9:
		sb.WriteString(o.wrap(osc("9;"+payload(n.Title+": "+n.Body, maxBody), bel)))
	case OSC99:
		meta := "i=" + n.ID + ":d=0"
		switch {
		case o.Persist:
			// GNOME ignores the expiry and keeps only a critical
			// notification on screen.
			meta += ":w=0:u=2"
		case o.Expire > 0:
			meta += ":w=" + strconv.FormatInt(o.Expire.Milliseconds(), 10)
		}
		sb.WriteString(o.wrap(osc("99;"+meta+";"+title, st)))
		sb.WriteString(o.wrap(osc("99;i="+n.ID+":p=body;"+body, st)))
	}
	if o.Bell {
		// Unwrapped: tmux rings the bell itself, even from a hidden
		// window, and flags the window in its status line.
		sb.WriteString(bel)
	}
	return sb.String()
}

// Close returns the bytes that close OSC 99 notes. Other methods can't
// close a notification.
func (o *Options) Close(ids []string) string {
	if o.Method != OSC99 {
		return ""
	}
	var sb strings.Builder
	for _, id := range ids {
		sb.WriteString(o.wrap(osc("99;i="+id+":p=close;", st)))
	}
	return sb.String()
}

// Describe sums up o for the TUI header.
func (o *Options) Describe() string {
	if !o.Active() {
		return "off"
	}
	var parts []string
	if o.Method != None {
		parts = append(parts, string(o.Method))
	}
	switch {
	case o.Method != OSC99:
	case o.Persist:
		parts = append(parts, "until dismissed")
	case o.Expire > 0:
		parts = append(parts, "expire "+short(o.Expire))
	}
	if o.Bell {
		parts = append(parts, "bell")
	}
	if o.Remind > 0 {
		parts = append(parts, "remind "+short(o.Remind))
	}
	switch {
	case o.TmuxLayers == 1:
		parts = append(parts, "via tmux")
	case o.TmuxLayers > 1:
		parts = append(parts, fmt.Sprintf("via %d tmux layers", o.TmuxLayers))
	}
	return strings.Join(parts, ", ")
}

// short writes 2m for 2m0s, and 1h for 1h0m0s.
func short(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

const (
	esc = "\x1b"
	bel = "\a"
	st  = esc + `\`
)

func osc(body, terminator string) string {
	return esc + "]" + body + terminator
}

// wrap puts seq in tmux's passthrough, once per layer: tmux forwards the
// inside of "ESC P tmux; ... ESC \" to its own terminal, with each ESC in it
// doubled. tmux swallows a bare OSC 777 or OSC 9.
func (o *Options) wrap(seq string) string {
	for range o.TmuxLayers {
		seq = esc + "Ptmux;" + strings.ReplaceAll(seq, esc, esc+esc) + st
	}
	return seq
}

// noteFor builds the notification for reqs, oldest first. The text depends
// only on the requests, so a reminder repeats it exactly: Ghostty then
// replaces the earlier notification instead of adding one.
func noteFor(reqs []Request) Note {
	ids := make([]string, len(reqs))
	for i, r := range reqs {
		ids[i] = r.ID
	}
	slices.Sort(ids)
	sum := sha256.Sum256([]byte(strings.Join(ids, ",")))
	n := Note{ID: "hangman-" + hex.EncodeToString(sum[:8])}
	if len(reqs) == 1 {
		r := reqs[0]
		n.Title = "hangman: " + r.Code + " from " + clean(r.Host)
		n.Body = item(r.Session, r.Description)
		return n
	}
	n.Title = fmt.Sprintf("hangman: %d requests waiting", len(reqs))
	items := make([]string, len(reqs))
	for i, r := range reqs {
		items[i] = r.Code + " " + item(r.Session, r.Description)
	}
	n.Body = strings.Join(items, "; ")
	return n
}

func item(session, description string) string {
	if s := clean(session); s != "" {
		return s + ": " + clean(description)
	}
	return clean(description)
}

// markup holds look-alikes for the characters a notification server reads
// as markup. GLib hands the body to the server unescaped, and most servers
// outside GNOME render it, so "<a href=...>" would become a link and
// "&#x202E;" a bidi control after escape had passed it.
var markup = strings.NewReplacer("<", "‹", ">", "›", "&", "＆")

// clean makes text from vm-dev safe in a notification: escape turns control,
// bidi and invisible characters into visible markers, as in the TUI, and
// markup loses its meaning.
func clean(s string) string {
	return strings.Join(strings.Fields(markup.Replace(escape.String(s))), " ")
}

// payload is the last line of defense before text goes into an escape
// sequence: no control character may end the sequence early. It also cuts
// the text to limit bytes.
func payload(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) || r == utf8.RuneError {
			return ' '
		}
		return r
	}, s)
	return fit(s, limit)
}

// fit cuts s to at most limit bytes, on a character boundary, and marks the
// cut with an ellipsis.
func fit(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	const ellipsis = "…"
	cut := limit - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimRight(s[:cut], " ") + ellipsis
}
