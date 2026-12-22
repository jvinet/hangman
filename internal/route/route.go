// Package route decides where a command an agent wants to run in vm-dev
// should go: run it there (local), or send it through hangman to vm-ops
// (hangman). hangman route answers with it, and an agent harness blocks a
// command that has to go through hangman before it runs.
//
// The rules are the [route] section of the client's config; hangman has
// none of its own. Routing is a convenience, not a boundary: the boundary
// is that vm-dev holds no credentials for protected environments.
package route

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/jvinet/hangman/internal/analyze"
)

// Where a command goes.
const (
	Local   = "local"   // run it in vm-dev
	Hangman = "hangman" // send it through hangman, to vm-ops
	Blocked = "blocked" // can't be decided: name the target, or fix the syntax
)

// Config is the [route] section of client.toml.
type Config struct {
	Rules   []Rule  `toml:"rule"`
	Require Require `toml:"require"`
	Tests   Tests   `toml:"tests"`
}

// Rule sends what it matches to To. A rule lists targets (Contexts,
// Profiles, Hosts), matched wherever a command names them, or it names a
// Program, whose calls it matches, optionally only those whose arguments
// match Args. Note is shown to the agent when the rule sends a command
// through hangman.
type Rule struct {
	To       string   `toml:"to"`
	Contexts []string `toml:"contexts"`
	Profiles []string `toml:"profiles"`
	Hosts    []string `toml:"hosts"`
	Program  string   `toml:"program"`
	Args     []string `toml:"args"`
	Note     string   `toml:"note"`

	program                         *regexp.Regexp
	contexts, profiles, hosts, args []*regexp.Regexp
}

// Require lists the programs whose calls must name a kube context or an
// AWS profile. A call that names none would use vm-dev's default, which
// routing can't see, so it is blocked unless a rule decided it.
type Require struct {
	Context []string `toml:"context"`
	Profile []string `toml:"profile"`

	context, profile []*regexp.Regexp
}

// Tests are commands, by where each must go. hangman route --test checks
// them.
type Tests struct {
	Hangman []string `toml:"hangman"`
	Local   []string `toml:"local"`
	Blocked []string `toml:"blocked"`
}

// Kinds of what a command names.
const (
	KindContext = "context"
	KindProfile = "profile"
	KindHost    = "host"
	KindCall    = "call"
)

// Match is one thing a command names, and the rule that decided it.
type Match struct {
	Kind  string `json:"kind"`
	Value string `json:"value"`
	To    string `json:"to"`
	Rule  int    `json:"rule"` // 1 is the first [[route.rule]]
}

// Decision is where a command goes. Reason is written for the agent, and
// is empty for Local. Waits says that the command calls hangman run or
// hangman wait, so a harness that stops a command at a timeout must give it
// longer. It is always in the JSON, so a harness that needs it can tell a
// hangman from before it.
type Decision struct {
	To      string  `json:"to"`
	Reason  string  `json:"reason,omitempty"`
	Matches []Match `json:"matches,omitempty"`
	Waits   bool    `json:"waits"`
}

// Load reads the [route] section of the client config at path. A missing
// file, or a file without the section, has no rules: every command runs in
// vm-dev. A setting hangman doesn't know is an error, so that a misspelled
// rule fails loudly instead of being silently absent.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path) //nolint:gosec // the user's own config
	if errors.Is(err, fs.ErrNotExist) {
		return &Config{}, nil
	}
	if err != nil {
		return nil, err
	}
	return Parse(string(data), path)
}

// Parse reads the [route] section of a client config. name is used in
// errors.
func Parse(text, name string) (*Config, error) {
	// url and notify are the client's own settings, declared here so that
	// they count as known.
	var file struct {
		Route  *Config  `toml:"route"`
		URL    string   `toml:"url"`
		Notify []string `toml:"notify"`
	}
	md, err := toml.Decode(text, &file)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if keys := md.Undecoded(); len(keys) > 0 {
		names := make([]string, len(keys))
		for i, k := range keys {
			names[i] = k.String()
		}
		return nil, fmt.Errorf("%s: unknown setting %s", name, strings.Join(names, ", "))
	}
	cfg := file.Route
	if cfg == nil {
		cfg = &Config{}
	}
	if err := cfg.compile(); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return cfg, nil
}

func (c *Config) compile() error {
	for i := range c.Rules {
		if err := c.Rules[i].compile(); err != nil {
			return fmt.Errorf("route.rule %d: %w", i+1, err)
		}
	}
	var err error
	if c.Require.context, err = compileAll(c.Require.Context); err != nil {
		return fmt.Errorf("route.require.context: %w", err)
	}
	if c.Require.profile, err = compileAll(c.Require.Profile); err != nil {
		return fmt.Errorf("route.require.profile: %w", err)
	}
	for _, cmd := range slices.Concat(c.Tests.Hangman, c.Tests.Local, c.Tests.Blocked) {
		if strings.TrimSpace(cmd) == "" {
			return errors.New("route.tests: an empty command")
		}
	}
	return nil
}

func (r *Rule) compile() error {
	if r.To != Hangman && r.To != Local {
		return fmt.Errorf("to must be %q or %q, not %q", Hangman, Local, r.To)
	}
	targets := len(r.Contexts)+len(r.Profiles)+len(r.Hosts) > 0
	switch {
	case targets && r.Program != "":
		return errors.New("give contexts, profiles or hosts, or a program, not both")
	case !targets && r.Program == "":
		return errors.New("give contexts, profiles or hosts, or a program")
	case len(r.Args) > 0 && r.Program == "":
		return errors.New("args needs a program")
	}
	var err error
	if r.contexts, err = compileAll(r.Contexts); err != nil {
		return fmt.Errorf("contexts: %w", err)
	}
	if r.profiles, err = compileAll(r.Profiles); err != nil {
		return fmt.Errorf("profiles: %w", err)
	}
	if r.hosts, err = compileAll(r.Hosts); err != nil {
		return fmt.Errorf("hosts: %w", err)
	}
	if r.args, err = compileAll(r.Args); err != nil {
		return fmt.Errorf("args: %w", err)
	}
	if r.Program != "" {
		if r.program, err = compileGlob(r.Program); err != nil {
			return fmt.Errorf("program: %w", err)
		}
	}
	return nil
}

func compileAll(patterns []string) ([]*regexp.Regexp, error) {
	out := make([]*regexp.Regexp, 0, len(patterns))
	for _, p := range patterns {
		re, err := compileGlob(p)
		if err != nil {
			return nil, err
		}
		out = append(out, re)
	}
	return out, nil
}

// compileGlob turns a pattern into a regexp: * matches any run of
// characters, / and . included, ? matches one, and case is ignored.
func compileGlob(p string) (*regexp.Regexp, error) {
	if strings.TrimSpace(p) == "" {
		return nil, errors.New("an empty pattern")
	}
	var b strings.Builder
	b.WriteString(`(?is)\A`)
	for _, r := range p {
		switch r {
		case '*':
			b.WriteString(`.*`)
		case '?':
			b.WriteString(`.`)
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	b.WriteString(`\z`)
	return regexp.Compile(b.String())
}

func matchesAny(res []*regexp.Regexp, s string) bool {
	for _, re := range res {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

// patterns returns a rule's compiled patterns for one kind of target.
func (r *Rule) patterns(kind string) []*regexp.Regexp {
	switch kind {
	case KindContext:
		return r.contexts
	case KindProfile:
		return r.profiles
	case KindHost:
		return r.hosts
	}
	return nil
}

// target returns the first rule that matches a named target.
func (c *Config) target(kind, value string) (Match, bool) {
	for i := range c.Rules {
		if matchesAny(c.Rules[i].patterns(kind), value) {
			return Match{Kind: kind, Value: value, To: c.Rules[i].To, Rule: i + 1}, true
		}
	}
	return Match{}, false
}

// call returns the first rule that matches a program run.
func (c *Config) call(inv analyze.Invocation) (Match, bool) {
	line := strings.Join(inv.Args, " ")
	for i := range c.Rules {
		r := &c.Rules[i]
		if r.program == nil || !r.program.MatchString(inv.Program) {
			continue
		}
		if len(r.args) == 0 || matchesAny(r.args, line) {
			return Match{Kind: KindCall, Value: strings.TrimSpace(inv.Program + " " + line), To: r.To, Rule: i + 1}, true
		}
	}
	return Match{}, false
}

// Decide says where the command a routing analysis describes goes (see
// analyze.Analyzer.Routing).
func (c *Config) Decide(a *analyze.Analysis) Decision {
	if a.ParseError != "" {
		return Decision{To: Blocked, Reason: parseReason(a.ParseError)}
	}
	d := Decision{To: Local, Waits: a.Waits}
	var decided []bool
	d.Matches, decided = c.matches(a)
	if slices.ContainsFunc(d.Matches, func(m Match) bool { return m.To == Hangman }) {
		d.To = Hangman
		d.Reason = c.hangmanReason(d.Matches)
	} else if missing := c.missing(a, decided); len(missing) > 0 {
		d.To = Blocked
		d.Reason = c.requireReason(missing)
	}
	return d
}

// matches decides each target and call the analysis found, and reports
// which calls a rule decided.
func (c *Config) matches(a *analyze.Analysis) ([]Match, []bool) {
	var out []Match
	named := []struct {
		kind   string
		values []string
	}{{KindContext, a.Contexts}, {KindProfile, a.Profiles}, {KindHost, a.Hosts}}
	for _, n := range named {
		for _, v := range n.values {
			if m, ok := c.target(n.kind, v); ok {
				out = append(out, m)
			}
		}
	}
	decided := make([]bool, len(a.Invocations))
	for i, inv := range a.Invocations {
		if m, ok := c.call(inv); ok {
			out = append(out, m)
			decided[i] = true
		}
	}
	return out, decided
}

// missing lists the calls no rule decided that must name a target the
// command names none of, as "context:kubectl".
func (c *Config) missing(a *analyze.Analysis, decided []bool) []string {
	var out []string
	for i, inv := range a.Invocations {
		if decided[i] {
			continue
		}
		if len(a.Contexts) == 0 && matchesAny(c.Require.context, inv.Program) {
			out = appendUnique(out, KindContext+":"+inv.Program)
		}
		if len(a.Profiles) == 0 && matchesAny(c.Require.profile, inv.Program) {
			out = appendUnique(out, KindProfile+":"+inv.Program)
		}
	}
	return out
}

func appendUnique(list []string, s string) []string {
	if slices.Contains(list, s) {
		return list
	}
	return append(list, s)
}

func describe(m Match) string {
	switch m.Kind {
	case KindContext:
		return fmt.Sprintf("kube context %q", m.Value)
	case KindProfile:
		return fmt.Sprintf("AWS profile %q", m.Value)
	case KindHost:
		return fmt.Sprintf("host %q", m.Value)
	}
	v := m.Value
	if r := []rune(v); len(r) > 100 {
		v = string(r[:99]) + "…"
	}
	return fmt.Sprintf("the call %q", v)
}

func (c *Config) hangmanReason(matches []Match) string {
	var b strings.Builder
	b.WriteString("Blocked by hangman: this command has to run through hangman, because it names:\n")
	var notes []string
	for _, m := range matches {
		if m.To != Hangman {
			continue
		}
		fmt.Fprintf(&b, "  %s (route rule %d)\n", describe(m), m.Rule)
		if note := strings.TrimSpace(c.Rules[m.Rule-1].Note); note != "" {
			notes = appendUnique(notes, note)
		}
	}
	b.WriteString(`Run the part that needs a protected environment with hangman run, and
keep local steps (jq, grep, > FILE) outside it:
  hangman run -d 'WHAT IT IS FOR AND WHY' -- CMD ARG... | jq ...
  hangman run -d 'WHAT IT IS FOR AND WHY' --bash - <<'EOF'
  ...a script with pipes, loops or redirects...
  EOF
An operator approves or denies each request; see hangman run --help.
`)
	for _, n := range notes {
		b.WriteString("Note: " + n + "\n")
	}
	return b.String()
}

func (c *Config) requireReason(missing []string) string {
	var b strings.Builder
	b.WriteString("Blocked by hangman: this command was not run.\n")
	for _, m := range missing {
		kind, program, _ := strings.Cut(m, ":")
		switch kind {
		case KindContext:
			fmt.Fprintf(&b, "%s names no kube context, so it would use the current context,\n"+
				"which may not be the cluster you mean. Give --context NAME.\n", program)
		case KindProfile:
			fmt.Fprintf(&b, "%s names no AWS profile. Give --profile NAME, or AWS_PROFILE=NAME,\n"+
				"or assume NAME --exec '...'.\n", program)
		}
	}
	if list := c.hangmanTargets(KindContext); len(list) > 0 && slices.ContainsFunc(missing, isKind(KindContext)) {
		fmt.Fprintf(&b, "Kube contexts that go through hangman: %s.\n", strings.Join(list, ", "))
	}
	if list := c.hangmanTargets(KindProfile); len(list) > 0 && slices.ContainsFunc(missing, isKind(KindProfile)) {
		fmt.Fprintf(&b, "AWS profiles that go through hangman: %s.\n", strings.Join(list, ", "))
	}
	return b.String()
}

func isKind(kind string) func(string) bool {
	return func(m string) bool { return strings.HasPrefix(m, kind+":") }
}

// hangmanTargets lists the patterns of one kind that rules send through
// hangman.
func (c *Config) hangmanTargets(kind string) []string {
	var out []string
	for i := range c.Rules {
		r := &c.Rules[i]
		if r.To != Hangman {
			continue
		}
		switch kind {
		case KindContext:
			out = append(out, r.Contexts...)
		case KindProfile:
			out = append(out, r.Profiles...)
		case KindHost:
			out = append(out, r.Hosts...)
		}
	}
	return out
}

func parseReason(err string) string {
	return "Blocked by hangman: this command does not parse as bash (" + err + "), so hangman can't " +
		"tell whether it has to go through hangman. Fix the syntax and run it again.\n"
}

// RulesText describes the rules for an agent's instructions.
func (c *Config) RulesText() string {
	if len(c.Rules) == 0 && len(c.Require.Context)+len(c.Require.Profile) == 0 {
		return "No routing rules: every command runs here.\n"
	}
	var b strings.Builder
	for _, section := range []struct{ to, title string }{
		{Hangman, "These go through hangman:"},
		{Local, "These run here even so:"},
	} {
		lines := c.describe(section.to)
		if len(lines) == 0 {
			continue
		}
		b.WriteString(section.title + "\n")
		for _, l := range lines {
			b.WriteString("  " + l + "\n")
		}
	}
	if len(c.Require.Context) > 0 {
		fmt.Fprintf(&b, "These must name a kube context (--context): %s\n", strings.Join(c.Require.Context, ", "))
	}
	if len(c.Require.Profile) > 0 {
		fmt.Fprintf(&b, "These must name an AWS profile: %s\n", strings.Join(c.Require.Profile, ", "))
	}
	b.WriteString("In patterns, * matches anything and case is ignored. The first rule that matches decides.\n")
	for _, n := range c.notes() {
		b.WriteString("Note: " + n + "\n")
	}
	return b.String()
}

// describe lists, for the agent, what the rules that send things to `to`
// match.
func (c *Config) describe(to string) []string {
	var out []string
	for i := range c.Rules {
		if c.Rules[i].To == to {
			out = append(out, c.Rules[i].describe()...)
		}
	}
	return out
}

// notes are the notes of the rules that send commands through hangman.
func (c *Config) notes() []string {
	var out []string
	for i := range c.Rules {
		if n := strings.TrimSpace(c.Rules[i].Note); n != "" && c.Rules[i].To == Hangman {
			out = appendUnique(out, n)
		}
	}
	return out
}

func (r *Rule) describe() []string {
	var out []string
	if len(r.Contexts) > 0 {
		out = append(out, "kube contexts: "+strings.Join(r.Contexts, ", "))
	}
	if len(r.Profiles) > 0 {
		out = append(out, "AWS profiles: "+strings.Join(r.Profiles, ", "))
	}
	if len(r.Hosts) > 0 {
		out = append(out, "hosts given to curl, wget and other HTTP clients: "+strings.Join(r.Hosts, ", "))
	}
	if r.Program != "" {
		if len(r.Args) == 0 {
			out = append(out, "every "+r.Program+" call")
		} else {
			out = append(out, r.Program+" calls whose arguments match: "+strings.Join(r.Args, " | "))
		}
	}
	return out
}

// TestResult is how one of the config's tests came out.
type TestResult struct {
	Command string
	Want    string
	Got     Decision
}

// OK reports whether the command went where the test said.
func (t TestResult) OK() bool { return t.Got.To == t.Want }

// RunTests decides each test command with decide.
func (c *Config) RunTests(decide func(string) Decision) []TestResult {
	var out []TestResult
	for _, set := range []struct {
		want     string
		commands []string
	}{{Hangman, c.Tests.Hangman}, {Local, c.Tests.Local}, {Blocked, c.Tests.Blocked}} {
		for _, cmd := range set.commands {
			out = append(out, TestResult{Command: cmd, Want: set.want, Got: decide(cmd)})
		}
	}
	return out
}
