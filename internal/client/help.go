package client

import (
	"errors"
	"flag"
)

// helpText is one command's help. A usage error prints the synopsis on
// stderr; -h or --help prints the synopsis and the body on stdout.
type helpText struct {
	command  string // as typed after "hangman"
	synopsis string
	body     string
}

// newFlagSet makes a command's flag set. The flag package reports a bad
// flag on stderr itself; the command then prints its own synopsis or help
// through helpOrUsage, so the package's generated usage is never printed.
func newFlagSet(name string, o IO) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(o.Stderr)
	fs.Usage = func() {}
	return fs
}

// helpOrUsage ends a command whose flags did not parse. -h or --help asked
// for the help, which succeeds; anything else is a usage error.
func helpOrUsage(err error, h *helpText, o IO) int {
	if errors.Is(err, flag.ErrHelp) {
		write(o.Stdout, h.synopsis+"\n"+h.body)
		return 0
	}
	return usageError(h, o)
}

// usageError prints the synopsis on stderr, and where the rest of the help is.
func usageError(h *helpText, o IO) int {
	write(o.Stderr, h.synopsis+"Run hangman "+h.command+" --help for details.\n")
	return ExitUsage
}

var runHelp = helpText{
	command: "run",
	synopsis: `usage:
  hangman run -d DESC [OPTIONS] -- CMD [ARG]...
  hangman run -d DESC [OPTIONS] --bash FILE|-
  hangman run -d DESC [OPTIONS] --python FILE|-
`,
	body: `Asks the broker to run a command, and waits for its result. The operator
reviews the request and approves or denies it. An approved command runs
on the broker's machine as the ops account, starting in a new directory
that holds only the script and the --aux files; the rest of the file
system is read-only. When it ends, its stdout and stderr are printed
here, after credentials are scanned out of them, and hangman exits with
its exit status.

What to run (exactly one):
  -- CMD [ARG]...  Run CMD with exactly these arguments, without a shell:
                   a glob, $VAR, ~, pipe or redirect that reaches hangman
                   is passed to CMD as plain text (your own shell acts on
                   unquoted ones here first). Use --bash for a shell. CMD
                   must be on the PATH that hangman tools shows, or a full
                   path. Options go before the --.
  --bash FILE      Run FILE as a bash script, for pipes, redirects,
                   variables and loops. FILE can be - to read the script
                   from stdin, so a heredoc works.
  --python FILE    Run FILE as a python script. FILE can be - for stdin.
                   Refused if the operator has turned python off.

Options:
  -d, --description DESC
                   Required. What the command is for and why. The operator
                   weighs it against the command itself before approving.
  --aux FILE       Send a local text file along. It lands in the command's
                   directory under its base name, so sql/q.sql becomes
                   q.sql. Repeat it for more files, up to 32.
  --timeout DUR    How long the command may run once it starts, after
                   approval. When it runs out, the command is stopped
                   and hangman exits 70. Without --timeout the broker's
                   default applies, and a value above the broker's maximum
                   is refused before review; hangman tools shows both.
  --wait DUR       How long hangman waits here for the result, counting
                   both the wait for approval and the run. When it runs
                   out, hangman exits 75 but cancels nothing: the request
                   carries on, and hangman wait ID picks it up.
                   Default 90s, under Claude Code's 2-minute bash timeout,
                   or HANGMAN_WAIT.
  --json           Print the whole response as JSON on stdout instead: the
                   status, exit code, output, redactions and any reason.

--timeout limits the command; --wait limits how long you wait for it. For
a command that may take 20 minutes, give --timeout 30m and keep the
default --wait. hangman exits 75 after 90 seconds; then each run of
hangman wait ID waits up to 90 seconds more, until the command ends.

DUR is a number and a unit: 90s, 5m, 1h30m.

Ctrl-C or SIGTERM while the request is pending withdraws it, and so does
SIGKILL: hangman starts a process beside itself, hangman guard, that
withdraws the request when hangman dies with it still pending. hangman
also withdraws it once nobody can read its stderr: the terminal closed,
or the harness is gone. Don't pipe stderr into head -1, which ends after
the first line. Once a request is approved, the command carries on;
hangman wait ID picks it up.
A request that nobody approves expires, after 15 minutes by default.

Exit status: the command's own, or 128+N when signal N ended it. Otherwise:
  64  refused before review (an invalid request or an unknown program), or
      a usage error
  69  the broker is unreachable
  70  failed: timed out, killed by the operator, or a broker error
  75  not finished within --wait, expired, or canceled
  77  denied; the "hangman:" line on stderr carries the operator's reason
A command can exit with these numbers too, so the "hangman:" line on
stderr is the reliable signal.

Environment:
  HANGMAN_URL      The broker's address, such as http://100.64.0.1:7700.
                   Without it, the url setting in
                   ~/.config/hangman/client.toml.
  HANGMAN_WAIT     The default for --wait, such as 15m, for an agent
                   harness whose bash tool has no timeout, or moves a
                   command that reaches it to the background, as Claude
                   Code's does.
  HANGMAN_SESSION_NAME, HANGMAN_SESSION, HANGMAN_HARNESS
                   How the operator's console labels this session: its
                   name (default: the current directory's name), its id
                   (default: CLAUDE_CODE_SESSION_ID, PI_SESSION_ID or
                   OPENCODE_SESSION_ID) and the agent harness
                   (claude-code, pi or opencode, from the first of those
                   that is set).
`,
}

var waitHelp = helpText{
	command:  "wait",
	synopsis: "usage: hangman wait ID [--wait DUR] [--json]\n",
	body: `Waits for a request's result, such as one hangman run stopped waiting for,
and prints it the way hangman run does.

  ID          The request's ID, as hangman run printed it, not its
              four-letter code.
  --wait DUR  How long to wait. When it runs out, hangman exits 75 again,
              and the request carries on. Default 90s, or HANGMAN_WAIT.
  --json      Print the whole response as JSON on stdout instead.

Ctrl-C, SIGTERM, SIGKILL or a stderr that nobody can read any more
withdraws the request while it is pending, as for hangman run. The exit
status is the same as hangman run's: see hangman run --help.
`,
}

var cancelHelp = helpText{
	command:  "cancel",
	synopsis: "usage: hangman cancel ID\n",
	body: `Withdraws a request that is still pending, so it can't be approved. Once a
request is approved, only the operator can stop it.

  ID  The request's ID, as hangman run printed it.

Exit status: 0 withdrawn, 1 no longer pending, 64 an unknown ID or a usage
error, 69 the broker is unreachable.
`,
}

var toolsHelp = helpText{
	command: "tools",
	synopsis: `usage:
  hangman tools [--json]
  hangman tools NAME...
`,
	body: `Shows what a request finds where it runs: the kinds of request the broker
takes, the main tools and their versions, the python packages, the PATH,
the timeouts and output cap, and the operator's notes. Read it before
your first hangman run.

  NAME...  Only say whether each NAME is on a request's PATH, with its
           version when the manifest has one. Exits 1 if any is not.
  --json   Print the whole manifest as JSON, including every program on
           the PATH.
`,
}

var routeHelp = helpText{
	command: "route",
	synopsis: `usage:
  hangman route [--json] -- CMD [ARG]...
  hangman route [--json] --bash FILE|-
  hangman route --rules
  hangman route --test
`,
	body: `Decides whether a command an agent wants to run here has to go through
hangman instead, because it names a kube context, an AWS profile or a
host that only the broker's machine reaches. An agent harness asks before
each bash command and blocks the ones that have to go through hangman,
with a reason written for the agent. Nothing is sent to the broker. The
rules are the [route] section of ~/.config/hangman/client.toml; hangman
has none of its own, and with no rules every command runs here.

What to decide for (exactly one):
  -- CMD [ARG]...  A command, run without a shell.
  --bash FILE      A bash command line or script. FILE can be - for stdin.
  --rules          Print the rules instead, for an agent's instructions.
  --test           Check the rules against the commands in [route.tests].

Options:
  --json           Print the decision as JSON: to, reason, matches, and
                   waits: whether the command calls hangman run or hangman
                   wait, so that it lasts until the operator answers.

The decision is one of:
  local    run it here
  hangman  run it with hangman run, for the operator to approve
  blocked  a call that must name its target names none ([route.require]),
           or the command does not parse

How a command is read: the kube contexts it names (--context,
--kube-context, kubectl config use-context, kubectx), the AWS profiles
(--profile, AWS_PROFILE, assume), the hosts it gives curl, wget and other
HTTP clients, and every program it runs with its arguments. Wrappers
(sudo, env, timeout, xargs...), bash -c, eval, assume --exec and heredocs
fed to bash or python are followed. A hangman call's own arguments are
skipped: they are bound for the broker. A name built at run time ($VAR)
is no name.

The rules are [[route.rule]] tables, checked in order. Each context,
profile and host a command names is checked against the rules that list
that kind, and each program it runs against the rules that name that
program and, if they give args, match its arguments written as one line.
The first rule that matches decides; nothing matching means local. A
command goes through hangman if anything in it does. In patterns, *
matches any run of characters and ? one, and case is ignored. A setting
hangman doesn't know is an error.

  [[route.rule]]
  to       = "hangman"
  contexts = ["prod", "acme-prd*"]
  profiles = ["Production/*"]
  hosts    = ["*.internal.example.com"]
  note     = "Shown to agents when this rule sends a command through hangman."

  [[route.rule]]
  to      = "local"
  program = "kubectl"
  args    = ["config *", "version --client*"]

  [route.require]
  context = ["kubectl", "helm"]
  profile = ["aws"]

  [route.tests]
  hangman = ["kubectl --context prod get pods"]
  local   = ["git status"]
  blocked = ["kubectl get pods"]

Exit status: 0 when it can run here, 1 when it can't or a --test failed,
64 a usage error or a config hangman can't read.
`,
}
