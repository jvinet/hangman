package config

import (
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func load(t *testing.T, body string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "serve.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(path)
}

const minimal = `
listen = "100.64.0.1:7700"
[[allow]]
ip = "100.64.0.2"
host = "vm-dev"
`

func TestDefaults(t *testing.T) {
	c, err := load(t, minimal)
	if err != nil {
		t.Fatal(err)
	}
	if c.Execution.RunAs != "ops" || c.Execution.HelperBinary != "/usr/local/bin/hangman" ||
		c.Requests.PendingTTL.Duration != 15*time.Minute || c.Execution.OutputCap != 1<<20 ||
		len(c.Execution.Python) != 1 || c.Audit.OutputRetention != RetainFull {
		t.Fatalf("defaults: %+v", c)
	}
}

func TestRejects(t *testing.T) {
	me, _ := user.Current()
	cases := []struct{ name, body, want string }{
		{"wildcard listen", strings.Replace(minimal, "100.64.0.1", "0.0.0.0", 1), "one address"},
		{"no allowlist", `listen = "100.64.0.1:7700"`, "allow"},
		{"same account", minimal + "[execution]\nrun_as = \"" + me.Username + "\"\n", "rewrite hangman's config"},
		{"env PATH", minimal + "[execution]\nenv = { PATH = \"/tmp\" }\n", "not a variable"},
		{"spaces", minimal + "[execution]\nwritable_paths = [\"/home/ops/a b\"]\n", "no spaces"},
		{"unknown key", minimal + "lisen = 1\n", "unknown setting"},
		{"retention", minimal + "[audit]\noutput_retention = \"some\"\n", "output_retention"},
		{"featured path", minimal + "[[tools.featured]]\nname = \"/usr/bin/x\"\n", "bare program name"},
		{"notify method", minimal + "[notify]\nmethod = \"ghostty\"\n", "notify.method"},
		{"expire, not osc99", minimal + "[notify]\nexpire = \"never\"\n", "only with method = \"osc99\""},
		{"expire value", minimal + "[notify]\nmethod = \"osc99\"\nexpire = \"soon\"\n", "\"never\" or a duration"},
		{"remind too short", minimal + "[notify]\nremind = \"5s\"\n", "at least 10s"},
		{"tmux layers", minimal + "[notify]\ntmux_layers = -1\n", "tmux_layers"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := load(t, tc.body); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want an error with %q, got %v", tc.want, err)
			}
		})
	}
}

func TestNotifyDefaults(t *testing.T) {
	c, err := load(t, minimal)
	if err != nil {
		t.Fatal(err)
	}
	n := &c.Notify
	if n.Method != "osc777" || !n.Bell || n.Remind.Duration != 0 || n.Expire.Set() ||
		n.Layers(1) != 1 || n.Layers(0) != 0 {
		t.Fatalf("defaults: %+v", n)
	}
}

func TestNotifySettings(t *testing.T) {
	c, err := load(t, minimal+
		"[notify]\nmethod = \"osc99\"\nexpire = \"never\"\nremind = \"2m\"\nbell = false\ntmux_layers = 0\n")
	if err != nil {
		t.Fatal(err)
	}
	n := &c.Notify
	if n.Method != "osc99" || n.Bell || !n.Expire.Never || n.Remind.Duration != 2*time.Minute || n.Layers(1) != 0 {
		t.Fatalf("got %+v", n)
	}
	c, err = load(t, minimal+"[notify]\nmethod = \"osc99\"\nexpire = \"30s\"\ntmux_layers = 2\n")
	if err != nil {
		t.Fatal(err)
	}
	if c.Notify.Expire.Duration != 30*time.Second || c.Notify.Expire.Never || c.Notify.Layers(0) != 2 {
		t.Fatalf("got %+v", c.Notify)
	}
}

func TestPythonCanBeDisabled(t *testing.T) {
	c, err := load(t, minimal+"[execution]\npython = []\nrun_as = \"\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Execution.Python) != 0 || c.Execution.RunAs != "" || c.Execution.HelperBinary != "" {
		t.Fatalf("got %+v", c.Execution)
	}
}

func TestEnv(t *testing.T) {
	c, err := load(t, minimal+"[execution]\nenv = { HANGMAN_TEST = \"1\" }\n")
	if err != nil {
		t.Fatal(err)
	}
	if c.Execution.Env["HANGMAN_TEST"] != "1" {
		t.Fatalf("env = %v", c.Execution.Env)
	}
}

// The shipped example must stay loadable, and must keep the AWS CLI's SSO
// cache writable: the CLI refreshes its token there from inside a unit.
func TestExampleConfig(t *testing.T) {
	c, err := Load("../../deploy/serve.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	if c.Execution.RunAs != "ops" || len(c.Tools.Featured) == 0 ||
		!slices.Contains(c.Execution.WritablePaths, "/home/ops/.aws/sso/cache") {
		t.Fatalf("example: %+v", c.Execution)
	}
}

func TestVettingDefaults(t *testing.T) {
	c, err := load(t, minimal)
	if err != nil {
		t.Fatal(err)
	}
	v := &c.Vetting
	if v.Backend != "" || v.Timeout.Duration != 3*time.Minute || v.MaxInputBytes != 128<<10 || v.MaxRunning != 2 ||
		v.OpenAI.ResponseFormat != FormatJSONObject || v.Claude.RunAs != "hangman-vetter" {
		t.Fatalf("defaults: %+v", v)
	}
	c, err = load(t, minimal+`[vetting]
backend = "openai"
[vetting.openai]
url = "http://127.0.0.1:8080/v1/chat/completions"
model = "deepseek-v4-pro"
api_key_file = "~/.config/hangman/vetter.key"
`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(c.Vetting.OpenAI.APIKeyFile, "/.config/hangman/vetter.key") ||
		strings.HasPrefix(c.Vetting.OpenAI.APIKeyFile, "~") {
		t.Fatalf("api_key_file = %q", c.Vetting.OpenAI.APIKeyFile)
	}
	c, err = load(
		t,
		minimal+"[vetting]\nbackend = \"claude\"\n[vetting.claude]\nprogram = \"/usr/bin/claude\"\nrun_as = \"\"\n",
	)
	if err != nil || c.Vetting.Claude.RunAs != "" {
		t.Fatalf("claude as hangman's own account, for testing: %+v %v", c.Vetting.Claude, err)
	}
}

func TestVettingRejects(t *testing.T) {
	me, _ := user.Current()
	openai := minimal + "[vetting]\nbackend = \"openai\"\n[vetting.openai]\n"
	okOpenAI := "url = \"https://opencode.ai/inference/openai/v1/chat/completions\"\nmodel = \"m\"\napi_key_file = \"/k\"\n"
	claude := minimal + "[vetting]\nbackend = \"claude\"\n[vetting.claude]\n"
	cases := []struct{ name, body, want string }{
		{"backend", minimal + "[vetting]\nbackend = \"opneai\"\n", "vetting.backend"},
		{"timeout", minimal + "[vetting]\nbackend = \"openai\"\ntimeout = \"-1s\"\n", "vetting.timeout"},
		{"input", minimal + "[vetting]\nbackend = \"openai\"\nmax_input_bytes = 10\n", "max_input_bytes"},
		{"no url", openai + "model = \"m\"\napi_key_file = \"/k\"\n", "vetting.openai.url"},
		{"plain http", openai + strings.Replace(okOpenAI, "https", "http", 1), "must use https"},
		{"no model", openai + "url = \"https://x.example/v1\"\napi_key_file = \"/k\"\n", "vetting.openai.model"},
		{"no key", openai + "url = \"https://x.example/v1\"\nmodel = \"m\"\n", "api_key_file"},
		{"format", openai + okOpenAI + "response_format = \"yaml\"\n", "response_format"},
		{"relative claude", claude + "program = \"claude\"\n", "absolute path"},
		{"effort", claude + "program = \"/usr/bin/claude\"\neffort = \"huge\"\n", "vetting.claude.effort"},
		{
			"same account",
			claude + "program = \"/usr/bin/claude\"\nrun_as = \"" + me.Username + "\"\n",
			"account that runs hangman",
		},
		{"root", claude + "program = \"/usr/bin/claude\"\nrun_as = \"root\"\n", "must not be root"},
		{"ops", claude + "program = \"/usr/bin/claude\"\nrun_as = \"ops\"\n", "holds the cloud credentials"},
		{"unknown key", claude + "program = \"/usr/bin/claude\"\ntools = \"Bash\"\n", "unknown setting"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := load(t, tc.body); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want an error with %q, got %v", tc.want, err)
			}
		})
	}
}

// The example's [vetting] settings must be valid for either backend, as
// they stand, once backend names it.
func TestExampleConfigVetting(t *testing.T) {
	example, err := os.ReadFile("../../deploy/serve.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	const off = `# backend = "claude"`
	if !strings.Contains(string(example), off) {
		t.Fatalf("the example no longer has %q", off)
	}
	for _, backend := range []string{VetClaude, VetOpenAI} {
		body := strings.Replace(string(example), off, `backend = "`+backend+`"`, 1)
		c, err := load(t, body)
		if err != nil {
			t.Fatalf("%s: %v", backend, err)
		}
		if c.Vetting.Backend != backend || c.Vetting.Claude.RunAs != "hangman-vetter" ||
			c.Vetting.OpenAI.Model != "deepseek-v4-pro" {
			t.Fatalf("%s: %+v", backend, c.Vetting)
		}
	}
}
