package client

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jvinet/hangman/internal/route"
)

// withClientConfig writes client.toml into a fresh XDG_CONFIG_HOME, and
// points the client at a broker that fails the test if anything reaches it.
func withClientConfig(t *testing.T, text string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	if text != "" {
		if err := os.MkdirAll(filepath.Join(dir, "hangman"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "hangman", "client.toml"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	calls := countingBroker(t)
	t.Cleanup(func() {
		if n := calls.Load(); n != 0 {
			t.Errorf("hangman route reached the broker %d times", n)
		}
	})
}

const cliConfig = `
url = "http://vm-ops:7700"

[[route.rule]]
to       = "hangman"
contexts = ["prod"]
note     = "a note"

[route.require]
context = ["kubectl"]

[route.tests]
hangman = ["kubectl --context prod get pods"]
local   = ["git status"]
blocked = ["kubectl get pods"]
`

func routeCLI(args []string, stdin string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := Route(args, IO{Stdin: strings.NewReader(stdin), Stdout: &stdout, Stderr: &stderr})
	return code, stdout.String(), stderr.String()
}

func TestRouteExitCodes(t *testing.T) {
	withClientConfig(t, cliConfig)
	cases := []struct {
		args  []string
		stdin string
		code  int
		first string
	}{
		{[]string{"--bash", "-"}, "git status", 0, "local"},
		{[]string{"--bash", "-"}, "kubectl --context prod get pods | jq .", 1, "hangman"},
		{[]string{"--bash", "-"}, "kubectl get pods", 1, "blocked"},
		{[]string{"--", "kubectl", "--context", "prod", "get", "pods"}, "", 1, "hangman"},
		{[]string{"--", "git", "log"}, "", 0, "local"},
	}
	for _, tc := range cases {
		code, stdout, stderr := routeCLI(tc.args, tc.stdin)
		if code != tc.code || !strings.HasPrefix(stdout, tc.first+"\n") {
			t.Errorf("%q <<<%q: exit %d, stdout %q, stderr %q", tc.args, tc.stdin, code, stdout, stderr)
		}
	}
}

func TestRouteJSON(t *testing.T) {
	withClientConfig(t, cliConfig)
	code, stdout, _ := routeCLI([]string{"--json", "--bash", "-"}, "kubectl --context prod get pods")
	var d route.Decision
	if err := json.Unmarshal([]byte(stdout), &d); err != nil || code != 1 {
		t.Fatalf("exit %d, %v: %s", code, err, stdout)
	}
	if d.To != route.Hangman || len(d.Matches) != 1 || d.Matches[0].Value != "prod" || d.Matches[0].Rule != 1 ||
		!strings.Contains(d.Reason, "Note: a note") {
		t.Fatalf("decision = %+v", d)
	}
}

// TestRouteJSONSaysWhetherItWaits pins the waits key, in the JSON either way:
// the maki plugin takes a decision without it for an older hangman's.
func TestRouteJSONSaysWhetherItWaits(t *testing.T) {
	withClientConfig(t, cliConfig)
	for script, want := range map[string]string{
		"hangman run -d x -- kubectl --context prod get pods": `"waits": true`,
		"echo hangman run": `"waits": false`,
	} {
		code, stdout, _ := routeCLI([]string{"--json", "--bash", "-"}, script)
		if code != 0 || !strings.Contains(stdout, want) {
			t.Errorf("%s: exit %d, want %s: %s", script, code, want, stdout)
		}
	}
}

// TestRouteRefusesABadConfig pins exit 64 for a config hangman can't use,
// so a harness that runs hangman route fails closed instead of reading
// "no rules" as "run it here".
func TestRouteRefusesABadConfig(t *testing.T) {
	withClientConfig(t, cliConfig+"\n[route.extra]\nx = 1\n")
	code, stdout, stderr := routeCLI([]string{"--bash", "-"}, "git status")
	if code != ExitUsage || stdout != "" || !strings.Contains(stderr, "unknown setting route.extra") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}

func TestRouteWithoutAConfig(t *testing.T) {
	withClientConfig(t, "")
	if code, stdout, _ := routeCLI([]string{"--bash", "-"}, "kubectl --context prod get pods"); code != 0 ||
		stdout != "local\n" {
		t.Fatalf("exit %d, stdout %q", code, stdout)
	}
	if code, stdout, _ := routeCLI([]string{"--rules"}, ""); code != 0 || !strings.Contains(stdout, "No routing rules") {
		t.Fatalf("--rules: exit %d, stdout %q", code, stdout)
	}
}

func TestRouteTests(t *testing.T) {
	withClientConfig(t, cliConfig)
	code, stdout, _ := routeCLI([]string{"--test"}, "")
	if code != 0 || !strings.Contains(stdout, "3 routing tests passed") {
		t.Fatalf("exit %d, stdout %q", code, stdout)
	}
	withClientConfig(
		t,
		strings.Replace(cliConfig, `local   = ["git status"]`, `local   = ["kubectl --context prod get ns"]`, 1),
	)
	code, stdout, stderr := routeCLI([]string{"--test"}, "")
	if code != 1 || !strings.Contains(stdout, "FAIL  local    kubectl --context prod get ns") ||
		!strings.Contains(stderr, "failed: 1 of 3") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}

func TestRouteUsage(t *testing.T) {
	withClientConfig(t, cliConfig)
	for _, args := range [][]string{
		nil,
		{"--rules", "--test"},
		{"--bash", "-", "--", "ls"},
		{"--json", "--rules"},
	} {
		if code, _, _ := routeCLI(args, ""); code != ExitUsage {
			t.Errorf("%q: exit %d, want %d", args, code, ExitUsage)
		}
	}
}
