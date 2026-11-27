package notify

import (
	"context"
	"os"
	"os/exec"
	"strings"
)

// InTmux reports whether hangman runs inside tmux.
func InTmux() bool { return os.Getenv("TMUX") != "" }

// DetectLayers counts the tmux servers hangman can tell are between it and
// the terminal: one when it runs in tmux, or when its TERM is one a tmux
// pane sets (tmux-256color, tmux's default) though $TMUX is unset. ssh
// carries TERM but not $TMUX, so that is a tmux on the machine the ssh
// session came from. A second tmux, or one whose default-terminal doesn't
// start with "tmux", needs tmux_layers. A screen-256color TERM could be
// GNU screen, whose passthrough differs, so it doesn't count.
func DetectLayers(getenv func(string) string) int {
	if getenv("TMUX") != "" || strings.HasPrefix(getenv("TERM"), "tmux") {
		return 1
	}
	return 0
}

// TmuxPassthrough returns tmux's allow-passthrough for the pane hangman runs
// in: "off", "on" or "all". With "on", tmux drops a notification while the
// pane is hidden; with "off", always. "" means hangman doesn't run in tmux,
// or tmux is older than 3.3 and passes everything through.
func TmuxPassthrough(ctx context.Context) (string, error) {
	if !InTmux() {
		return "", nil
	}
	args := []string{"display-message", "-p"}
	if pane := os.Getenv("TMUX_PANE"); pane != "" {
		args = append(args, "-t", pane)
	}
	//nolint:gosec // argv, no shell: TMUX_PANE is one argument to -t
	out, err := exec.CommandContext(ctx, "tmux", append(args, "#{allow-passthrough}")...).Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
