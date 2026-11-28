// Command hangman is an execution broker for AI agents. In vm-dev, agents
// run `hangman run` to ask for a command to be run in vm-ops; in vm-ops,
// the operator runs `hangman serve`, reviews each request in a TUI and
// approves or denies it.
package main

import (
	"fmt"
	"os"

	"github.com/jvinet/hangman/internal/client"
	"github.com/jvinet/hangman/internal/sandbox"
)

// Set by the build (see the Makefile).
var (
	version = "dev"
	commit  = "unknown"
)

const usage = `hangman: an execution broker for AI agents

For agents:
  hangman run -d DESC [OPTIONS] -- CMD [ARG]...  ask the broker to run a command
  hangman run -d DESC [OPTIONS] --bash FILE|-    ...or a bash script
  hangman run -d DESC [OPTIONS] --python FILE|-  ...or a python script
  hangman wait ID [--wait DUR] [--json]          wait longer for a result
  hangman cancel ID                              withdraw a pending request
  hangman tools [--json]                         what a request finds where it runs
  hangman tools NAME...                          is each NAME on a request's PATH?
  hangman route [--json] --bash FILE|-           run it here, or through hangman?
  hangman route --rules | --test                 the routing rules, and their tests

For the operator:
  hangman serve [--config FILE]                  the broker and review console

  hangman version

Run hangman COMMAND --help for what a command does and what each of its
options means.

The client finds the broker in HANGMAN_URL, or in the url setting of
~/.config/hangman/client.toml. hangman route reads the [route] rules in
the same file.

Exit codes other than the command's own: 64 refused before review, 69 the
broker is unreachable, 70 failed, 75 still pending (or expired, canceled),
77 denied. The hangman: line on stderr says which.
`

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return client.ExitUsage
	}
	o := client.IO{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "run":
		return client.Run(rest, o)
	case "wait":
		return client.Wait(rest, o)
	case "cancel":
		return client.Cancel(rest, o)
	case "tools":
		return client.Tools(rest, o)
	case "route":
		return client.Route(rest, o)
	case "serve":
		return serve(rest)
	case "helper":
		return sandbox.HelperMain(os.Stdin, os.Stdout)
	case "shim":
		return sandbox.ShimMain(rest)
	case "guard":
		return client.GuardMain(rest)
	case "version", "--version":
		fmt.Printf("hangman %s (%s)\n", version, commit)
		return 0
	case "help", "-h", "--help":
		fmt.Print(usage)
		return 0
	}
	fmt.Fprintf(os.Stderr, "hangman: unknown command %q\n\n%s", cmd, usage)
	return client.ExitUsage
}
