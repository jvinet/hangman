package client

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os/exec"
	"strings"

	"github.com/jvinet/hangman/internal/analyze"
	"github.com/jvinet/hangman/internal/protocol"
	"github.com/jvinet/hangman/internal/route"
)

// routeOpts are hangman route's flags.
type routeOpts struct {
	bash  string
	json  bool
	rules bool
	test  bool
}

// define declares hangman route's flags. routeHelp explains each one.
func (opts *routeOpts) define(fs *flag.FlagSet) {
	fs.StringVar(&opts.bash, "bash", "", "decide for this bash script (- for stdin)")
	fs.BoolVar(&opts.json, "json", false, "print the decision as JSON")
	fs.BoolVar(&opts.rules, "rules", false, "print the routing rules")
	fs.BoolVar(&opts.test, "test", false, "check the rules against their tests")
}

// Route is `hangman route`: does a command run here, or go through
// hangman to vm-ops? It never contacts the broker.
func Route(args []string, o IO) int {
	var opts routeOpts
	fs := newFlagSet("route", o)
	opts.define(fs)
	if err := fs.Parse(args); err != nil {
		return helpOrUsage(err, &routeHelp, o)
	}
	if !opts.valid(fs.NArg()) {
		return usageError(&routeHelp, o)
	}
	path, err := ConfigPath()
	if err != nil {
		o.say("failed: finding the config: %v", err)
		return ExitUsage
	}
	cfg, err := route.Load(path)
	if err != nil {
		o.say("refused: %v", err)
		return ExitUsage
	}
	z := routingAnalyzer()
	switch {
	case opts.rules:
		write(o.Stdout, cfg.RulesText())
		return 0
	case opts.test:
		return routeTests(cfg, z, path, o)
	}
	req := protocol.Request{Kind: protocol.KindExec, Argv: fs.Args()}
	if opts.bash != "" {
		script, err := readSource(opts.bash, o.Stdin)
		if err != nil {
			o.say("refused: %v", err)
			return ExitUsage
		}
		req = protocol.Request{Kind: protocol.KindBash, Script: script}
	}
	a := z.Analyze(context.Background(), &req)
	d := cfg.Decide(&a)
	printDecision(&d, opts.json, o)
	if d.To == route.Local {
		return 0
	}
	return 1
}

// valid reports whether exactly one thing to do was given, and --json only
// with a decision.
func (opts *routeOpts) valid(nargs int) bool {
	modes := 0
	for _, set := range []bool{nargs > 0, opts.bash != "", opts.rules, opts.test} {
		if set {
			modes++
		}
	}
	return modes == 1 && (!opts.json || (!opts.rules && !opts.test))
}

func printDecision(d *route.Decision, asJSON bool, o IO) {
	if asJSON {
		enc := json.NewEncoder(o.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(d) //nolint:errcheck // nowhere to report it
		return
	}
	write(o.Stdout, d.To+"\n")
	for _, m := range d.Matches {
		write(o.Stdout, fmt.Sprintf("  %s %q: %s (route rule %d)\n", m.Kind, m.Value, m.To, m.Rule))
	}
	write(o.Stdout, d.Reason)
}

// routingAnalyzer reads commands as hangman route needs them. It parses a
// python snippet with the python3 on PATH, if there is one; ast.parse never
// runs the snippet.
func routingAnalyzer() *analyze.Analyzer {
	z := &analyze.Analyzer{Routing: true}
	if py, err := exec.LookPath("python3"); err == nil {
		z.Python = []string{py}
	}
	return z
}

func routeTests(cfg *route.Config, z *analyze.Analyzer, path string, o IO) int {
	results := cfg.RunTests(func(cmd string) route.Decision {
		a := z.Analyze(context.Background(), &protocol.Request{Kind: protocol.KindBash, Script: cmd})
		return cfg.Decide(&a)
	})
	if len(results) == 0 {
		write(o.Stdout, fmt.Sprintf("no tests: add them to [route.tests] in %s\n", path))
		return 0
	}
	failed := 0
	for _, r := range results {
		cmd := strings.ReplaceAll(r.Command, "\n", `\n`)
		if r.OK() {
			write(o.Stdout, fmt.Sprintf("ok    %-7s  %s\n", r.Want, cmd))
			continue
		}
		failed++
		var why []string
		for _, m := range r.Got.Matches {
			why = append(why, fmt.Sprintf("%s %q: %s (rule %d)", m.Kind, m.Value, m.To, m.Rule))
		}
		detail := ""
		if len(why) > 0 {
			detail = "; " + strings.Join(why, ", ")
		}
		write(o.Stdout, fmt.Sprintf("FAIL  %-7s  %s\n      went %s%s\n", r.Want, cmd, r.Got.To, detail))
	}
	if failed > 0 {
		o.say("failed: %d of %d routing tests in %s", failed, len(results), path)
		return 1
	}
	write(o.Stdout, fmt.Sprintf("%d routing tests passed\n", len(results)))
	return 0
}
