package route

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jvinet/hangman/internal/analyze"
	"github.com/jvinet/hangman/internal/protocol"
)

// testConfig is shaped like the config vm-dev runs: prd, stg and the
// management account go through hangman, with exceptions for calls that
// reach no cluster, and kubectl, helm and aws must name their target.
const testConfig = `
url = "http://vm-ops:7700"

[[route.rule]]
to       = "local"
contexts = ["acme-dev"]

[[route.rule]]
to       = "hangman"
contexts = ["prod", "acme-*", "staging"]
profiles = ["Production/*", "Staging/*", "Management/*"]
hosts    = ["*.internal.example.com"]
note     = "Requests can't use assume."

[[route.rule]]
to      = "local"
program = "kubectl"
args    = ["config *", "version --client*", "*--help*"]

[[route.rule]]
to      = "hangman"
program = "pulumi"
args    = ["*production*"]

[[route.rule]]
to      = "hangman"
program = "terraform"
args    = ["*production*"]

[route.require]
context = ["kubectl", "helm"]
profile = ["aws"]
`

func mustParse(t *testing.T, text string) *Config {
	t.Helper()
	cfg, err := Parse(text, "client.toml")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func decide(t *testing.T, cfg *Config, script string) Decision {
	t.Helper()
	z := &analyze.Analyzer{Routing: true}
	if py, err := exec.LookPath("python3"); err == nil {
		z.Python = []string{py}
	}
	a := z.Analyze(context.Background(), &protocol.Request{Kind: protocol.KindBash, Script: script})
	return cfg.Decide(&a)
}

func TestDecide(t *testing.T) {
	cfg := mustParse(t, testConfig)
	cases := map[string][]string{
		Hangman: {
			`kubectl --context prod get pods`,
			`kubectl get pods --context=acme-prd-ro -n web`,
			`kubectl --context staging get pods -o json | jq '.items[].metadata.name'`,
			`kubectl config use-context prod`,
			`kubectl config set current-context prod`,
			`kubectx staging`,
			`helm --kube-context acme-stg list`,
			`aws --profile Production/ReadOnlyAccess s3 ls`,
			`AWS_PROFILE=Staging/AdministratorAccess aws s3 ls`,
			`export AWS_PROFILE=Management/AdministratorAccess; aws organizations list-accounts`,
			`assume --exec 'aws s3 ls' Production/ReadOnlyAccess`,
			`assume production/readonlyaccess`,
			`curl -s https://grafana.internal.example.com/api/health`,
			`wget -qO- api.internal.example.com/v1/status`,
			`pulumi up --stack production`,
			`terraform -chdir=terraform/production apply`,
			`sudo -E timeout 30 kubectl --context prod get ns`,
			`bash -c 'kubectl --context prod get ns'`,
			`eval "kubectl --context prod get ns"`,
			`echo prod | xargs -n1 kubectl --context prod get ns`,
			"bash <<'EOF'\nkubectl --context prod get ns\nEOF",
			`echo "$(kubectl --context prod get ns)"`,
			`hangman run -d x -- true; kubectl --context prod get ns`,
		},
		Local: {
			`git status`,
			`rg -n route internal/`,
			`go test ./...`,
			`hangman run -d 'list pods' -- kubectl --context prod get pods`,
			`hangman run -d x -- kubectl --context prod get pods -o json | jq .`,
			`timeout 600 hangman run -d x -- aws --profile Production/ReadOnlyAccess s3 ls`,
			"hangman run -d x --bash - <<'EOF'\nkubectl --context prod get ns | wc -l\nEOF",
			`git commit -m "fix the link to https://grafana.internal.example.com"`,
			`echo https://grafana.internal.example.com`,
			`kubectl --context kind-kind get pods`,
			`kubectl --context acme-dev get pods`,
			`kubectl version --client`,
			`kubectl config get-contexts`,
			`kubectl get pods --help`,
			`aws --profile Development/AdministratorAccess s3 ls`,
			`cargo build --profile release`,
			`pulumi preview --stack staging`,
			`curl -s https://example.com/`,
		},
		Blocked: {
			`kubectl get pods`,
			`kubectl get pods | jq .`,
			`helm list`,
			`aws s3 ls`,
			`kubectl --context "$CTX" get pods`,
			`if then fi (`,
		},
	}
	for want, scripts := range cases {
		for _, script := range scripts {
			if d := decide(t, cfg, script); d.To != want {
				t.Errorf("%q went %s, want %s (matches %+v)", script, d.To, want, d.Matches)
			}
		}
	}
}

// TestFirstRuleDecides pins rule order: an exception above a broad rule
// wins, and the same exception below it never applies.
func TestFirstRuleDecides(t *testing.T) {
	local := `[[route.rule]]
to = "local"
contexts = ["acme-dev"]
`
	toHangman := `[[route.rule]]
to = "hangman"
contexts = ["acme-*"]
`
	script := `kubectl --context acme-dev get pods`
	if d := decide(t, mustParse(t, local+toHangman), script); d.To != Local {
		t.Errorf("exception first: went %s, want local", d.To)
	}
	if d := decide(t, mustParse(t, toHangman+local), script); d.To != Hangman || d.Matches[0].Rule != 1 {
		t.Errorf("exception second: went %s (%+v), want hangman by rule 1", d.To, d.Matches)
	}
}

// TestLocalRuleDoesNotOverrideATarget pins that a call a local rule exempts
// still goes through hangman when the command names a target bound for it.
func TestLocalRuleDoesNotOverrideATarget(t *testing.T) {
	cfg := mustParse(t, testConfig)
	if d := decide(t, cfg, `kubectl --context prod version --client`); d.To != Hangman {
		t.Fatalf("went %s, want hangman", d.To)
	}
}

func TestReasons(t *testing.T) {
	cfg := mustParse(t, testConfig)
	d := decide(t, cfg, `kubectl --context kind-kind get ns; aws --profile Production/ReadOnlyAccess s3 ls`)
	for _, want := range []string{
		`AWS profile "Production/ReadOnlyAccess" (route rule 2)`, "hangman run -d",
		"Note: Requests can't use assume.",
	} {
		if !strings.Contains(d.Reason, want) {
			t.Errorf("hangman reason lacks %q:\n%s", want, d.Reason)
		}
	}
	if strings.Contains(d.Reason, "kind-kind") {
		t.Errorf("hangman reason names a target that stays local:\n%s", d.Reason)
	}
	d = decide(t, cfg, `kubectl get pods; aws s3 ls`)
	for _, want := range []string{
		"kubectl names no kube context", "Give --context NAME",
		"aws names no AWS profile", "Kube contexts that go through hangman: prod, acme-*, staging.",
		"AWS profiles that go through hangman: Production/*, Staging/*, Management/*.",
	} {
		if !strings.Contains(d.Reason, want) {
			t.Errorf("blocked reason lacks %q:\n%s", want, d.Reason)
		}
	}
	if d := decide(t, cfg, `if then fi (`); !strings.Contains(d.Reason, "does not parse as bash") {
		t.Errorf("parse reason = %q", d.Reason)
	}
	if d := decide(t, cfg, `git status`); d.Reason != "" {
		t.Errorf("a local decision has a reason: %q", d.Reason)
	}
}

// TestParseRefuses pins that a config hangman can't use fails loudly. A
// rule that is silently ignored routes nothing, which looks like working.
func TestParseRefuses(t *testing.T) {
	cases := map[string]string{
		"a misspelled key":       "[[route.rule]]\nto = \"hangman\"\ncontexs = [\"prod\"]\n",
		"an unknown section":     "[route.requires]\ncontext = [\"kubectl\"]\n",
		"rules as [[route]]":     "[[route]]\nto = \"hangman\"\ncontexts = [\"prod\"]\n",
		"a misspelled top level": "[[rule]]\nto = \"hangman\"\ncontexts = [\"prod\"]\n",
		"an unknown to":          "[[route.rule]]\nto = \"vmops\"\ncontexts = [\"prod\"]\n",
		"to's old name, vm-ops":  "[[route.rule]]\nto = \"vm-ops\"\ncontexts = [\"prod\"]\n",
		"the old tests key":      "[route.tests]\nvm-ops = [\"kubectl --context prod get pods\"]\n",
		"no to":                  "[[route.rule]]\ncontexts = [\"prod\"]\n",
		"targets and a program":  "[[route.rule]]\nto = \"hangman\"\ncontexts = [\"prod\"]\nprogram = \"kubectl\"\n",
		"neither":                "[[route.rule]]\nto = \"hangman\"\nnote = \"x\"\n",
		"args with no program":   "[[route.rule]]\nto = \"hangman\"\nhosts = [\"x\"]\nargs = [\"y\"]\n",
		"an empty pattern":       "[[route.rule]]\nto = \"hangman\"\ncontexts = [\"\"]\n",
		"an empty require":       "[route.require]\ncontext = [\" \"]\n",
		"an empty test":          "[route.tests]\nlocal = [\"\"]\n",
		"bad TOML":               "[[route.rule]\n",
		"notify as a string":     "notify = \"pigeon hook hangman\"\n",
		"a misspelled notify":    "notfy = [\"pigeon\", \"hook\", \"hangman\"]\n",
	}
	for name, text := range cases {
		if _, err := Parse(text, "client.toml"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLoadMissingFile(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "client.toml"))
	if err != nil || len(cfg.Rules) != 0 {
		t.Fatalf("cfg %+v, err %v", cfg, err)
	}
	if d := decide(t, cfg, `kubectl --context prod get pods`); d.To != Local {
		t.Fatalf("with no rules a command went %s", d.To)
	}
	if cfg, err := Parse(`url = "http://vm-ops:7700"`, "client.toml"); err != nil || len(cfg.Rules) != 0 {
		t.Fatalf("a config with only url: %+v, %v", cfg, err)
	}
	// The client's notify command is a known setting, so routing still works
	// with one.
	text := "url = \"http://vm-ops:7700\"\nnotify = [\"/opt/pigeon/bin/pigeon\", \"hook\", \"hangman\"]\n"
	if cfg, err := Parse(text, "client.toml"); err != nil || len(cfg.Rules) != 0 {
		t.Fatalf("a config with url and notify: %+v, %v", cfg, err)
	}
}

func TestGlob(t *testing.T) {
	cases := []struct {
		pattern, s string
		want       bool
	}{
		{"Production/*", "Production/ReadOnlyAccess", true},
		{"Production/*", "production/readonlyaccess", true},
		{"Production/*", "Staging/ReadOnlyAccess", false},
		{"*.internal.example.com", "a.b.internal.example.com", true},
		{"*.internal.example.com", "internal.example.com", false},
		{"*.internal.example.com", "x.internal.example.com.evil.example", false},
		{"*production*", "-chdir=terraform/production", true},
		{"prod", "production", false},
		{"a.b", "axb", false},
		{"v?", "v1", true},
		{"v?", "v12", false},
		{"config *", "config view", true},
		{"config *", "get configmap", false},
	}
	for _, tc := range cases {
		re, err := compileGlob(tc.pattern)
		if err != nil {
			t.Fatal(err)
		}
		if got := re.MatchString(tc.s); got != tc.want {
			t.Errorf("%q matches %q: %v, want %v", tc.pattern, tc.s, got, tc.want)
		}
	}
}

func TestRulesText(t *testing.T) {
	text := mustParse(t, testConfig).RulesText()
	for _, want := range []string{
		"These go through hangman:",
		"kube contexts: prod, acme-*, staging",
		"hosts given to curl, wget and other HTTP clients: *.internal.example.com",
		"pulumi calls whose arguments match: *production*",
		"These run here even so:",
		"kube contexts: acme-dev",
		"These must name a kube context (--context): kubectl, helm",
		"These must name an AWS profile: aws",
		"Note: Requests can't use assume.",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("rules text lacks %q:\n%s", want, text)
		}
	}
	if text := (&Config{}).RulesText(); !strings.Contains(text, "No routing rules") {
		t.Errorf("empty rules text = %q", text)
	}
}

func TestRunTests(t *testing.T) {
	cfg := mustParse(t, testConfig+`
[route.tests]
hangman = ["kubectl --context prod get pods", "git status"]
local   = ["git status"]
blocked = ["kubectl get pods"]
`)
	results := cfg.RunTests(func(cmd string) Decision { return decide(t, cfg, cmd) })
	if len(results) != 4 {
		t.Fatalf("%d results", len(results))
	}
	var failed []string
	for _, r := range results {
		if !r.OK() {
			failed = append(failed, r.Want+" "+r.Command)
		}
	}
	if len(failed) != 1 || failed[0] != "hangman git status" {
		t.Fatalf("failed = %v, want [hangman git status]", failed)
	}
}

// TestExampleConfig pins that deploy/client.example.toml parses and passes
// its own [route.tests], so the example can't drift from what hangman does.
func TestExampleConfig(t *testing.T) {
	cfg, err := Load(filepath.Join("..", "..", "deploy", "client.example.toml"))
	if err != nil {
		t.Fatal(err)
	}
	results := cfg.RunTests(func(cmd string) Decision { return decide(t, cfg, cmd) })
	if len(results) < 20 {
		t.Fatalf("only %d tests in the example", len(results))
	}
	for _, r := range results {
		if !r.OK() {
			t.Errorf("%q went %s, want %s (matches %+v)", r.Command, r.Got.To, r.Want, r.Got.Matches)
		}
	}
}
