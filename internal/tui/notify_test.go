package tui

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/jvinet/hangman/internal/notify"
)

var clock = time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)

func newNotifyApp(t *testing.T, o notify.Options) *App {
	t.Helper()
	a, _, _ := newAppWith(t, Info{RunAs: "ops", Notifier: notify.New(o)})
	a.now = func() time.Time { return clock }
	return a
}

func raw(t *testing.T, cmd tea.Cmd) string {
	t.Helper()
	if cmd == nil {
		return ""
	}
	msg, ok := cmd().(tea.RawMsg)
	if !ok {
		t.Fatalf("not a raw write: %T", msg)
	}
	s, ok := msg.Msg.(string)
	if !ok {
		t.Fatalf("raw write of %T", msg.Msg)
	}
	return s
}

func TestNewRequestNotifies(t *testing.T) {
	a := newNotifyApp(t, notify.Options{Method: notify.OSC777, Bell: true})
	submitTo(t, a.engine)
	a.refresh()
	code := a.rows[0].Code
	want := "\x1b]777;notify;hangman: " + code + " from vm-dev;list\a\a"
	if got := raw(t, a.notify()); got != want {
		t.Fatalf("\n got %q\nwant %q", got, want)
	}
}

// Update on an engine change is what asks the notifier: afterwards, the
// request has been announced.
func TestEngineChangeAnnounces(t *testing.T) {
	a := newNotifyApp(t, notify.Options{Method: notify.OSC777})
	submitTo(t, a.engine)
	a.Update(changedMsg{})
	if got := raw(t, a.notify()); got != "" {
		t.Fatalf("announced again after Update: %q", got)
	}
}

func TestFocusedConsoleDoesNotNotify(t *testing.T) {
	a := newNotifyApp(t, notify.Options{Method: notify.OSC777})
	a.Update(tea.FocusMsg{})
	submitTo(t, a.engine)
	a.refresh()
	if got := raw(t, a.notify()); got != "" {
		t.Fatalf("focused: %q", got)
	}
	a.Update(tea.BlurMsg{})
	if got := raw(t, a.notify()); got != "" {
		t.Fatalf("after blur, for a request the operator saw: %q", got)
	}
}

func TestNotifyCommand(t *testing.T) {
	a := newNotifyApp(t, notify.Options{Method: notify.OSC777, Bell: true, TmuxLayers: 1})
	a.Update(tea.FocusMsg{})
	msg, cmd := a.runCommand(commandNotify)
	got := raw(t, cmd)
	if msg != "" || !strings.HasPrefix(got, "\x1bPtmux;\x1b\x1b]777;notify;hangman: test;") ||
		!strings.HasSuffix(got, "\a") {
		t.Fatalf("test notification: %q %q", msg, got)
	}
	if a.flash != "sent a test notification (osc777, bell, via tmux)" {
		t.Fatalf("flash: %q", a.flash)
	}
	off, _, _ := newApp(t)
	if _, cmd := off.runCommand(commandNotify); cmd != nil || !strings.Contains(off.flash, "notifications are off") {
		t.Fatalf("with notifications off: %q", off.flash)
	}
}

func TestHeaderShowsNotify(t *testing.T) {
	check := func(context.Context) (string, error) { return "on", nil }
	a, _, _ := newAppWith(t, Info{
		RunAs: "ops", TmuxPassthrough: check,
		Notifier: notify.New(notify.Options{Method: notify.OSC777, Bell: true, TmuxLayers: 1}),
	})
	header := func(a *App) string { return ansi.Strip(strings.Join(a.infoLines(), "\n")) }
	if h := header(a); !strings.Contains(h, "Notify:   osc777, bell, via tmux") {
		t.Fatalf("header:\n%s", h)
	}
	a.Update(raw2msg(t, a.checkPassthrough()))
	if h := header(a); !strings.Contains(h, "Notify:   osc777 needs tmux allow-passthrough all, not on") {
		t.Fatalf("header with passthrough on:\n%s", h)
	}
	off, _, _ := newApp(t)
	if h := header(off); !strings.Contains(h, "Notify:   off") {
		t.Fatalf("header with notifications off:\n%s", h)
	}
	if !a.View().ReportFocus || off.View().ReportFocus {
		t.Fatal("focus reports should be on exactly when notifications are")
	}
}

func raw2msg(t *testing.T, cmd tea.Cmd) tea.Msg {
	t.Helper()
	if cmd == nil {
		t.Fatal("no command")
	}
	return cmd()
}

// watcher records a program's output and closes seen once want appears.
type watcher struct {
	seen chan struct{}
	want []byte
	buf  bytes.Buffer
	mu   sync.Mutex
}

func (w *watcher) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	if w.want != nil && bytes.Contains(w.buf.Bytes(), w.want) {
		close(w.seen)
		w.want = nil
	}
	return len(p), nil
}

// In a running program, a submitted request reaches the terminal as the
// notification's bytes, whole.
func TestProgramWritesTheNotification(t *testing.T) {
	a, e, _ := newAppWith(t, Info{RunAs: "ops", Notifier: notify.New(notify.Options{Method: notify.OSC777})})
	w := &watcher{seen: make(chan struct{}), want: []byte("\x1b]777;notify;hangman: ")}
	p := tea.NewProgram(a,
		tea.WithInput(nil), tea.WithOutput(w), tea.WithoutSignalHandler(), tea.WithWindowSize(160, 50))
	done := make(chan error, 1)
	go func() {
		_, err := p.Run()
		done <- err
	}()
	submitTo(t, e)
	select {
	case <-w.seen:
	case <-time.After(10 * time.Second):
		t.Fatal("no notification reached the program's output")
	}
	p.Quit()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	out := w.buf.String()
	i := strings.Index(out, "\x1b]777;notify;")
	if j := strings.IndexByte(out[i:], '\a'); j < 0 || !strings.HasSuffix(out[i:i+j], ";list") {
		t.Fatalf("the notification was cut or mangled: %q", out[i:min(i+120, len(out))])
	}
}
