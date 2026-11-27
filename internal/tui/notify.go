package tui

import (
	"context"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/blairham/tuikit/chrome"

	"github.com/jvinet/hangman/internal/notify"
	"github.com/jvinet/hangman/internal/protocol"
)

// commandNotify is the command bar's test notification.
const commandNotify = "notify"

// notify asks the notifier what to send now. The bytes go out through Bubble
// Tea, between frames: written straight to the terminal, they could land in
// the middle of one.
func (a *App) notify() tea.Cmd {
	if a.info.Notifier == nil {
		return nil
	}
	if out := a.info.Notifier.Update(a.now(), a.pendingRequests(), a.focused); out != "" {
		return tea.Raw(out)
	}
	return nil
}

// testNotify sends a notification at once, for the operator to check that
// it reaches the desktop.
func (a *App) testNotify() tea.Cmd {
	n := a.info.Notifier
	if n == nil {
		a.setFlash(chrome.LevelWarn, "notifications are off: see [notify] in serve.toml")
		return nil
	}
	o := n.Options()
	a.setFlash(chrome.LevelInfo, "sent a test notification (%s)", o.Describe())
	return tea.Raw(n.Test(a.now()))
}

func (a *App) pendingRequests() []notify.Request {
	var out []notify.Request
	for i := range a.rows {
		v := &a.rows[i]
		if v.Status != protocol.StatusPending {
			continue
		}
		r := notify.Request{ID: v.ID, Code: v.Code, Host: v.Host, Description: v.Description}
		if v.Session != nil {
			r.Session = v.Session.Name
			if r.Session == "" {
				r.Session = v.Session.ID
			}
		}
		out = append(out, r)
	}
	return out
}

// checkPassthrough reads tmux's allow-passthrough in the background.
func (a *App) checkPassthrough() tea.Cmd {
	check := a.info.TmuxPassthrough
	if check == nil {
		return nil
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		v, err := check(ctx)
		if err != nil {
			return passthroughMsg("")
		}
		return passthroughMsg(v)
	}
}

// notifyInfo is the header's Notify field. tmux drops a notification from a
// hidden pane unless allow-passthrough is all, and every one when it is off,
// with no error anywhere, so the header says so.
func (a *App) notifyInfo() string {
	n := a.info.Notifier
	if n == nil {
		return a.st.muted.Render("off")
	}
	o := n.Options()
	if o.Method != notify.None && (a.passthrough == "on" || a.passthrough == "off") {
		return a.st.warn.Render(string(o.Method) + " needs tmux allow-passthrough all, not " + a.passthrough)
	}
	return a.st.value.Render(o.Describe())
}
