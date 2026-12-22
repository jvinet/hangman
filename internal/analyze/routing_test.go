package analyze

import (
	"context"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/jvinet/hangman/internal/protocol"
)

func routeBash(t *testing.T, script string) Analysis {
	t.Helper()
	z := &Analyzer{Routing: true}
	return z.Analyze(context.Background(), &protocol.Request{Kind: protocol.KindBash, Script: script})
}

func programs(a Analysis) []string {
	out := make([]string, 0, len(a.Invocations))
	for _, inv := range a.Invocations {
		out = append(out, inv.Program)
	}
	return out
}

// TestRoutingSkipsHangman pins that what a hangman call sends to vm-ops is
// not read as something that runs here, also behind a wrapper. Without the
// skip, routing would block every hangman run that names prd.
func TestRoutingSkipsHangman(t *testing.T) {
	for _, script := range []string{
		`hangman run -d x -- kubectl --context prod get pods`,
		`timeout 600 hangman run -d x -- aws --profile Production/ReadOnlyAccess s3 ls`,
		`hangman run -d x -- curl https://a.internal.example.com/ | jq .`,
	} {
		a := routeBash(t, script)
		if len(a.Contexts)+len(a.Profiles)+len(a.Hosts) > 0 {
			t.Errorf("%s: contexts %v, profiles %v, hosts %v; want none", script, a.Contexts, a.Profiles, a.Hosts)
		}
		if slices.Contains(programs(a), "hangman") {
			t.Errorf("%s: invocations %v include hangman", script, programs(a))
		}
	}
	// The review in vm-ops still reads everything.
	review := analyzeBash(t, `hangman run -d x -- kubectl --context prod get pods`)
	if !slices.Equal(review.Contexts, []string{"prod"}) {
		t.Errorf("review contexts = %v, want [prod]", review.Contexts)
	}
}

// TestRoutingWaits pins what counts as waiting for the operator: a call of
// hangman run or hangman wait, however it is written, and not a command that
// only mentions one. A harness gives such a command a longer timeout, so a
// miss cuts the wait short, and a mention would lose the timeout it was given.
func TestRoutingWaits(t *testing.T) {
	for script, want := range map[string]bool{
		`hangman run -d x -- kubectl --context prod get pods`:    true,
		`hangman wait 0198 --wait 15m`:                           true,
		`"hangman" run -d x -- ls`:                               true,
		"hangman \\\n  run -d x -- ls":                           true,
		`~/.local/bin/hangman run -d x -- ls | jq .`:             true,
		`cd /tmp && HANGMAN_SESSION=x timeout 60 hangman run ls`: true,
		`bash -c 'hangman run -d x -- ls'`:                       true,
		`out=$(hangman wait 0198)`:                               true,
		"hangman run -d x --bash - <<'EOF'\nls\nEOF":             true,
		`echo 'docs: hangman run' > note; sleep 12`:              false,
		`git commit -m "docs: say what hangman wait does"`:       false,
		`grep -c 'hangman run' README.md`:                        false,
		"cat > note <<'EOF'\nhangman run -d x -- ls\nEOF":        false,
		`hangman tools; hangman cancel 0198`:                     false,
		`hangman route --bash - <<<'hangman run ls'`:             false,
		`./run hangman run`:                                      false,
	} {
		if a := routeBash(t, script); a.Waits != want || a.ParseError != "" {
			t.Errorf("%s: waits = %v, want %v (parse error %q)", script, a.Waits, want, a.ParseError)
		}
	}
}

// TestRoutingInvocations pins that every program run is recorded with its
// own arguments, through wrappers and pipes.
func TestRoutingInvocations(t *testing.T) {
	a := routeBash(t, `sudo -E env X=1 kubectl --context prod get pods | jq .`)
	want := []Invocation{
		{"sudo", []string{"-E", "env", "X=1", "kubectl", "--context", "prod", "get", "pods"}},
		{"env", []string{"X=1", "kubectl", "--context", "prod", "get", "pods"}},
		{"kubectl", []string{"--context", "prod", "get", "pods"}},
		{"jq", []string{"."}},
	}
	if !slices.EqualFunc(a.Invocations, want, func(x, y Invocation) bool {
		return x.Program == y.Program && slices.Equal(x.Args, y.Args)
	}) {
		t.Fatalf("invocations = %v, want %v", a.Invocations, want)
	}
	if review := analyzeBash(t, `kubectl get pods`); len(review.Invocations) != 0 {
		t.Errorf("the review recorded invocations: %v", review.Invocations)
	}
}

// TestRoutingWrapperReadsOnlyItsOwnArguments pins that a wrapper's targets
// come from its own options, not from the command it runs: the command is
// read on its own, and may be one routing skips.
func TestRoutingWrapperReadsOnlyItsOwnArguments(t *testing.T) {
	a := routeBash(t, `timeout 600 hangman run -d x -- kubectl --context prod get pods`)
	if len(a.Contexts) != 0 {
		t.Fatalf("contexts = %v, want none", a.Contexts)
	}
	a = routeBash(t, `sudo kubectl --context prod get pods`)
	if !slices.Equal(a.Contexts, []string{"prod"}) {
		t.Fatalf("contexts = %v, want [prod]", a.Contexts)
	}
	// A command name built at run time is read by nothing, so the wrapper
	// reports every target in its arguments, in routing and in the review.
	for _, routing := range []bool{true, false} {
		z := &Analyzer{Routing: routing}
		a := z.Analyze(
			context.Background(),
			&protocol.Request{Kind: protocol.KindBash, Script: `sudo $K --context prod get pods`},
		)
		if !slices.Equal(a.Contexts, []string{"prod"}) {
			t.Errorf("routing=%v: contexts = %v, want [prod]", routing, a.Contexts)
		}
	}
}

func TestRoutingHosts(t *testing.T) {
	a := routeBash(t, `curl -s https://a.internal.example.com/x
curl -H 'Host: b.internal.example.com' http://10.0.0.1/
curl --url=https://c.example.com
wget -O out.txt d.example.com/path
curl -X POST E.Example.COM:8443
curl -sSL 'https://user:pw@f.example.com:8080/p?q=1#frag'
curl http://[::1]:8080/
echo https://g.internal.example.com
git commit -m "see https://h.internal.example.com"
gh pr create --body https://i.internal.example.com`)
	want := []string{
		"a.internal.example.com", "10.0.0.1", "c.example.com", "d.example.com", "e.example.com",
		"f.example.com", "::1",
	}
	if !slices.Equal(a.Hosts, want) {
		t.Fatalf("hosts = %v, want %v", a.Hosts, want)
	}
}

func TestURLHost(t *testing.T) {
	cases := map[string]string{
		"https://a.example.com/x":        "a.example.com",
		"a.example.com":                  "a.example.com",
		"a.example.com:443/x?y#z":        "a.example.com",
		"ftp://u:p@b.example.com:21/":    "b.example.com",
		"http://[fe80::1]:80/":           "fe80::1",
		"http://c.example.com.:80":       "c.example.com",
		"file:///etc/passwd":             "",
		"https://{a,b}.example.com/":     "",
		"Host: d.example.com":            "",
		"":                               "",
		"-":                              "-",
		"http://[::1":                    "",
		"https://x.internal.example.com": "x.internal.example.com",
	}
	for in, want := range cases {
		if got := urlHost(in); got != want {
			t.Errorf("urlHost(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestStdinScripts pins that a heredoc or here-string fed to a shell is
// read as the script it is, in the review too, and that a heredoc fed to
// anything else, or to a shell that runs a script file, is data.
func TestStdinScripts(t *testing.T) {
	cases := []struct {
		script   string
		contexts []string
	}{
		{"bash <<'EOF'\nkubectl --context prod get ns\nEOF", []string{"prod"}},
		{"sudo bash -s <<<'kubectl --context=stg get ns'", []string{"stg"}},
		{"sh -e <<EOF\nkubectl --context $X get ns\nkubectl --context lit get ns\nEOF", []string{"lit"}},
		{"bash -o pipefail - <<'EOF'\nkubectx prod\nEOF", []string{"prod"}},
		{"bash script.sh <<'EOF'\nkubectl --context prod get ns\nEOF", nil},
		{"cat <<'EOF'\nkubectl --context prod get ns\nEOF", nil},
		{"bash -c 'true' <<'EOF'\nkubectl --context prod get ns\nEOF", nil},
		{"bash 3<<'EOF'\nkubectl --context prod get ns\nEOF", nil},
		// An unquoted heredoc's command substitution runs here, whatever reads it.
		{"cat <<EOF\n$(kubectl --context prod get ns)\nEOF", []string{"prod"}},
	}
	for _, tc := range cases {
		for _, routing := range []bool{false, true} {
			z := &Analyzer{Routing: routing}
			a := z.Analyze(context.Background(), &protocol.Request{Kind: protocol.KindBash, Script: tc.script})
			if !slices.Equal(a.Contexts, tc.contexts) {
				t.Errorf("routing=%v %q: contexts = %v, want %v", routing, tc.script, a.Contexts, tc.contexts)
			}
		}
	}
}

func TestPythonHeredoc(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	z := &Analyzer{Routing: true, Python: []string{py}}
	a := z.Analyze(context.Background(), &protocol.Request{Kind: protocol.KindBash, Script: `python3 - <<'EOF'
import subprocess
subprocess.run(["kubectl", "--context", "prod", "get", "ns"])
subprocess.run("curl -s https://a.internal.example.com/", shell=True)
EOF`})
	if !slices.Equal(a.Contexts, []string{"prod"}) || !slices.Equal(a.Hosts, []string{"a.internal.example.com"}) {
		t.Fatalf("contexts %v, hosts %v", a.Contexts, a.Hosts)
	}
	if !slices.Contains(programs(a), "kubectl") || !slices.Contains(programs(a), "curl") {
		t.Fatalf("invocations = %v", programs(a))
	}
}

func TestReadsStdin(t *testing.T) {
	shells := map[string]bool{
		"":                 true,
		"-e":               true,
		"-s foo":           true,
		"-xs":              true,
		"- ":               true,
		"--":               true,
		"-o pipefail":      true,
		"--norc":           true,
		"script.sh":        false,
		"-c x":             false,
		"-ec x":            false,
		"-- script.sh":     false,
		"-o pipefail x.sh": false,
	}
	for args, want := range shells {
		if got := shellReadsStdin(strings.Fields(args)); got != want {
			t.Errorf("bash %s: reads stdin %v, want %v", args, got, want)
		}
	}
	pythons := map[string]bool{
		"":             true,
		"-":            true,
		"-u":           true,
		"-W ignore":    true,
		"-Wignore":     true,
		"-u -":         true,
		"x.py":         false,
		"-c x":         false,
		"-m json.tool": false,
		"-Ic x":        false,
	}
	for args, want := range pythons {
		if got := pythonReadsStdin(strings.Fields(args)); got != want {
			t.Errorf("python %s: reads stdin %v, want %v", args, got, want)
		}
	}
}

func TestKubectlCurrentContext(t *testing.T) {
	for _, script := range []string{
		`kubectl config set current-context prod`,
		`kubectl config use-context prod`,
		`kubectx prod`,
	} {
		if a := analyzeBash(t, script); !slices.Equal(a.Contexts, []string{"prod"}) {
			t.Errorf("%s: contexts = %v, want [prod]", script, a.Contexts)
		}
	}
}

// TestRuntimeNamesAreNoNames pins that a target built at run time is not
// reported, so routing treats the call as naming none.
func TestRuntimeNamesAreNoNames(t *testing.T) {
	a := routeBash(t, `kubectl --context "$C" get pods; aws --profile "$(cat p)" s3 ls`)
	if len(a.Contexts)+len(a.Profiles) != 0 {
		t.Fatalf("contexts %v, profiles %v; want none", a.Contexts, a.Profiles)
	}
}
