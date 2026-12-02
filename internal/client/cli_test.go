package client

import (
	"bytes"
	"flag"
	"strings"
	"testing"
	"time"
)

func TestEnvWait(t *testing.T) {
	t.Setenv("HANGMAN_WAIT", "15m")
	for _, define := range []func(*flag.FlagSet){new(runOpts).define, new(waitOpts).define} {
		fs := flag.NewFlagSet("x", flag.ContinueOnError)
		define(fs)
		if got := fs.Lookup("wait").DefValue; got != (15 * time.Minute).String() {
			t.Errorf("--wait defaults to %s, want 15m0s", got)
		}
	}
	t.Setenv("HANGMAN_WAIT", "")
	if d, err := envWait(); d != DefaultWait || err != nil {
		t.Errorf("unset: %v, %v", d, err)
	}
	// A bad value is refused before anything reaches the broker.
	calls := countingBroker(t)
	t.Setenv("HANGMAN_WAIT", "15 minutes")
	for name, cmd := range map[string]func([]string, IO) int{"run": Run, "wait": Wait} {
		args := []string{"-d", "d", "--", "ls"}
		if name == "wait" {
			args = []string{"some-id"}
		}
		var stdout, stderr bytes.Buffer
		if code := cmd(args, IO{Stdout: &stdout, Stderr: &stderr}); code != ExitUsage ||
			!strings.Contains(stderr.String(), `HANGMAN_WAIT="15 minutes"`) {
			t.Errorf("%s: exit %d, stderr %q", name, code, stderr.String())
		}
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("a bad HANGMAN_WAIT reached the broker %d times", n)
	}
}

func TestSessionHarness(t *testing.T) {
	cases := []struct {
		env              map[string]string
		id, harness, why string
	}{
		{map[string]string{"PI_SESSION_ID": "pi-1"}, "pi-1", "pi", "Pi"},
		{map[string]string{"CLAUDE_CODE_SESSION_ID": "cc-1"}, "cc-1", "claude-code", "Claude Code"},
		{map[string]string{"OPENCODE_SESSION_ID": "ses_1"}, "ses_1", "opencode", "OpenCode"},
		{map[string]string{"CLAUDE_CODE_SESSION_ID": "cc-1", "PI_SESSION_ID": "pi-1"}, "cc-1", "claude-code", "both"},
		{map[string]string{"PI_SESSION_ID": "pi-1", "OPENCODE_SESSION_ID": "ses_1"}, "pi-1", "pi", "Pi before OpenCode"},
		{map[string]string{"PI_SESSION_ID": "pi-1", "HANGMAN_SESSION": "s", "HANGMAN_HARNESS": "h"}, "s", "h", "overridden"},
		{map[string]string{}, "", "", "none"},
	}
	for _, tc := range cases {
		for _, k := range []string{"PI_SESSION_ID", "CLAUDE_CODE_SESSION_ID", "OPENCODE_SESSION_ID", "HANGMAN_SESSION", "HANGMAN_HARNESS"} {
			t.Setenv(k, tc.env[k])
		}
		if s := session(); s.ID != tc.id || s.Harness != tc.harness {
			t.Errorf("%s: session %+v, want id %q harness %q", tc.why, s, tc.id, tc.harness)
		}
	}
}
