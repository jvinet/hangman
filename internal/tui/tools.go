package tui

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/blairham/tuikit/chrome"
)

func (a *App) toolsKey(msg tea.KeyPressMsg) {
	switch msg.String() {
	case keyEsc, "q":
		a.screen = screenRequests
	case "r":
		a.engine.RebuildManifest()
		a.setFlash(chrome.LevelInfo, "rebuilding the tool manifest")
	case keyUp, "k":
		a.toolsTop--
	case keyDown, "j":
		a.toolsTop++
	case keyPgUp, keyCtrlU:
		a.toolsTop -= 10
	case keyPgDown, keyCtrlD, "space":
		a.toolsTop += 10
	case keyHome, "g":
		a.toolsTop = 0
	}
	a.toolsTop = max(a.toolsTop, 0)
}

// toolsContent shows the manifest exactly as `hangman tools` prints it to
// agents, plus what only the operator needs: probe issues.
func (a *App) toolsContent(w, h int) string {
	m := a.engine.Manifest()
	var lines []string
	switch {
	case m.Building:
		lines = append(lines, a.st.warn.Render("building the tool manifest…"))
	case m.Err != "":
		lines = append(lines, a.st.bad.Render("the last build failed: ")+a.st.line(m.Err, a.st.value))
	}
	if b := m.Built; b != nil {
		if len(b.Issues) > 0 {
			lines = append(lines, a.st.warn.Render("ISSUES (shown only here)"))
			for _, is := range b.Issues {
				lines = append(lines, "  "+a.st.line(is, a.st.warn))
			}
			lines = append(lines, "")
		}
		lines = append(lines, a.st.muted.Render("WHAT AGENTS SEE (hangman tools)"))
		for _, l := range strings.Split(strings.TrimRight(b.Manifest.Text(), "\n"), "\n") {
			lines = append(lines, a.st.line(l, a.st.normal))
		}
	}
	a.toolsTop = min(a.toolsTop, max(len(lines)-h, 0))
	end := min(a.toolsTop+h, len(lines))
	visible := make([]string, 0, h)
	for _, l := range lines[a.toolsTop:end] {
		visible = append(visible, " "+fit(l, w-2))
	}
	box := a.chrome.BorderedContent(strings.Join(visible, "\n"), a.width, h)
	return chrome.InjectBorderTitle(box, a.st.accent.Render("tools")+a.st.muted.Render(" <r> rebuild"), a.st.t)
}
