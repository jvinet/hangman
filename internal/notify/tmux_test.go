package notify

import "testing"

func TestDetectLayers(t *testing.T) {
	cases := []struct {
		name, tmux, term string
		want             int
	}{
		{"in tmux", "/tmp/tmux-1000/default,807,0", "tmux-256color", 1},
		{"in tmux, TERM overridden", "/tmp/tmux-1000/default,807,0", "xterm-256color", 1},
		// ssh from a tmux pane: TERM comes along, $TMUX stays behind.
		{"ssh from a tmux pane", "", "tmux-256color", 1},
		{"ssh from a tmux pane, plain TERM", "", "tmux", 1},
		{"no tmux", "", "xterm-ghostty", 0},
		{"GNU screen or old tmux", "", "screen-256color", 0},
		{"no TERM", "", "", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{"TMUX": tc.tmux, "TERM": tc.term}
			if got := DetectLayers(func(k string) string { return env[k] }); got != tc.want {
				t.Fatalf("DetectLayers = %d, want %d", got, tc.want)
			}
		})
	}
}
