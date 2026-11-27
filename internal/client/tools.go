package client

import (
	"context"
	"errors"
	"flag"
	"time"
)

// toolsOpts are hangman tools' flags.
type toolsOpts struct {
	json bool
}

// define declares hangman tools' flags. toolsHelp explains each one.
func (opts *toolsOpts) define(fs *flag.FlagSet) {
	fs.BoolVar(&opts.json, "json", false, "print the whole manifest as JSON")
}

// Tools is `hangman tools [--json] [NAME]...`: what a request will find in
// vm-ops, or whether each NAME is on its PATH.
func Tools(args []string, o IO) int {
	var opts toolsOpts
	fs := newFlagSet("tools", o)
	opts.define(fs)
	if err := parseInterspersed(fs, args); err != nil {
		return helpOrUsage(err, &toolsHelp, o)
	}
	c, err := FromEnv()
	if err != nil {
		o.say("%v", err)
		return ExitUsage
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	m, raw, err := c.Tools(ctx)
	if err != nil {
		var he *HTTPError
		if errors.As(err, &he) {
			o.say("unavailable: %s", he.Message)
		} else {
			o.say("unreachable: %v", err)
		}
		return ExitUnreachable
	}
	switch {
	case opts.json:
		write(o.Stdout, string(raw)+"\n")
	case fs.NArg() > 0:
		text, all := m.Lookup(fs.Args())
		write(o.Stdout, text)
		if !all {
			return 1
		}
	default:
		write(o.Stdout, m.Text())
	}
	return 0
}
