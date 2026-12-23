# hangman

## Front Matter

Sometimes you might be tempted to allow your agent to access one of your remote
environments. Maybe even prod.

You can trust the harness's protections, but that doesn't feel good enough.

1. The harness is probably running under the same user that has your environment
   access tokens, so if it can find a way around the harness safeguards, it has
   free reign.
2. Each harness is different, and so are their safeguards. If you do decide you
   trust one, you might now feel locked-in to that particular harness.

Hangman tries to solve this. Here's the idea, in few words:

- You run two VMs on your host: `vm-dev` and `vm-ops`.
- You do all agentic dev work in `vm-dev`. It has no access tokens to remote
  environments.
- You interact with remote envs in `vm-ops`. It has the access tokens and runs
  Hangman.
- When agents on `vm-dev` want to interact with a remote env, they make requests
  to Hangman.
- The human operator reviews and approves these execution requests.
- All this stuff goes into a DB for later auditing/analysis if desired.

It's laborious to review AI-generated scripts, so Hangman can optionally use an
AI agent to help de-obfuscate and understand the true nature of the agents'
requests.

![Hangman](docs/hangman1.png)

![Hangman](docs/hangman2.png)

## Introduction

An execution broker for AI agents. Agents work in `vm-dev`, which holds no
credentials for protected environments. When an agent needs a command run
against one, it runs `hangman run`, which sends the request to the broker in
`vm-ops`. The operator reviews the request in a k9s-style TUI and approves or
denies it. An approved command runs in `vm-ops`, as a separate `ops` account, in
a sandboxed systemd unit. The output goes back to the agent after credentials
are scanned out of it.

```
 vm-dev                                   vm-ops
 ┌─────────────────────────┐   tailnet    ┌────────────────────────────────────────────┐
 │ agent ─ hangman run ────┼─── HTTP ────▶│ hangman serve (operator's account)         │
 │        ◀── result ──────┼──────────────│   broker + TUI: review, approve, deny      │
 └─────────────────────────┘              │        │ sudo -u ops hangman helper        │
                                          │        ▼                                   │
                                          │   systemd-run --user unit (as ops)         │
                                          │   read-only file system, own cgroup        │
                                          └────────────────────────────────────────────┘
```

Status: alpha. See [What is and isn't tested](#what-is-and-isnt-tested).

## Agents: the client in vm-dev

```sh
hangman run -d DESC [--aux FILE]... [--timeout DUR] [--wait DUR] -- CMD [ARG]...   # no shell
hangman run -d DESC [--aux FILE]... [--timeout DUR] [--wait DUR] --bash FILE|-
hangman run -d DESC [--aux FILE]... [--timeout DUR] [--wait DUR] --python FILE|-
hangman wait ID [--wait DUR] [--json]
hangman cancel ID
hangman tools [--json]        # what a request will find in vm-ops
hangman tools NAME...         # is each program on vm-ops' PATH? exit 1 if not
hangman route --bash FILE|-   # does this command run here, or go to vm-ops? (see Routing)
```

- `hangman COMMAND --help` explains the command and each of its options.
- `-d` is required, and the operator sees it as the agent's claim.
- A script given as `-` is read from stdin, so a heredoc works.
- On `completed`, the client prints the command's stdout and stderr and exits
  with its status, or 128+N when signal N ended it.
- `--wait` defaults to 90 seconds, under Claude Code's 2-minute bash timeout, or
  to `HANGMAN_WAIT`. Past it, the client exits 75 and prints the
  `hangman wait ID` to run, with the same `--wait` if that was longer than the
  default.
- Ctrl-C while the request is pending withdraws it, and so does a kill the
  client can't catch, or the end of whatever reads its stderr: see
  [When the client is killed](#when-the-client-is-killed).

Any other outcome prints one `hangman: <status>: ...` line on stderr. The exit
codes are:

| Outcome                                                           | Exit |
| ----------------------------------------------------------------- | ---- |
| Refused before review (an invalid request, or an unknown program) | 64   |
| Broker unreachable                                                | 69   |
| Failed (timed out, killed, or a broker error)                     | 70   |
| Still pending after `--wait`, expired, or canceled                | 75   |
| Denied (the line carries the operator's reason)                   | 77   |

A command can exit with these numbers too, so the stderr line is the reliable
signal. `--json` prints the whole response instead.

Install in vm-dev:

```sh
make install                       # builds dist/hangman, copies it and hax's shell to ~/.local/bin
mkdir -p ~/.config/hangman
echo 'url = "http://100.64.0.1:7700"' > ~/.config/hangman/client.toml   # or set HANGMAN_URL
hangman tools                      # checks the connection and shows the toolset
```

Under Pi, Claude Code, hax, OpenCode and maki, the integrations in
[Routing](#routing-what-runs-here-and-what-goes-to-vm-ops) tell agents about
hangman. For another harness, say it in their instructions file (`AGENTS.md` in
vm-dev): which commands go through `hangman run`, and to run `hangman tools`
before the first one.

### Showing that a request waits on you

Every request waits for a person, and the agent that sent it does nothing
until you decide. The client can run a command of yours when its request starts
waiting for you and when it stops, so that whatever shows you your agents, such
as their tmux tabs, can show that one waits on you. Name it in `client.toml`,
beside `url`, as a list of words with no shell:

```toml
notify = ["/home/you/.tmux/plugins/pigeon/bin/pigeon", "hook", "hangman"]
```

- `hangman run` and `hangman wait` run it with one more argument: `wait` once
  the broker holds the request pending, and `end` when it stops waiting. It
  stops when you approve or deny the request, when the request is withdrawn or
  expires, and when the client stops waiting first (`--wait` passes, Ctrl-C, or
  a failure). `hangman wait` on a request that is already finished runs
  nothing. A client killed while it waits leaves the `end` to its guard (see
  [When the client is killed](#when-the-client-is-killed)).
- Its environment is the client's, `TMUX_PANE` included, plus the request's
  `HANGMAN_REQUEST_ID`, `HANGMAN_REQUEST_CODE` and `HANGMAN_REQUEST_STATUS`
  (`pending` for `wait`; for `end`, the status the request moved to, or
  `pending` when the client stopped first), and `HANGMAN_PID`, the client's
  process id. The description, the command and your reason never reach it.
- The client waits for it, for 5 seconds at most, so an `end` never comes
  before its `wait`. Its output is thrown away, and nothing it does changes the
  request or the client's exit code. A command that fails says nothing to the
  agent.
- **Install the client that knows `notify` before you add the line.** An older
  client refuses a setting it doesn't know (`unknown setting notify`, exit 64),
  so `hangman route --test` fails, and the Claude Code hook, the Pi extension,
  hax's shell and the OpenCode and maki plugins block every command until the
  line goes or the client is updated.

### When the client is killed

A harness can stop a command without letting it finish. maki and Pi's bash tool
send SIGKILL alone, hax does to the tasks of a conversation it leaves, and
Claude Code sends it 1.5 seconds after SIGTERM, which can cut the client's own
withdrawal short. A client killed that way runs nothing, so its pending request
stayed in the console with nobody waiting for the result.

So `hangman run` and `hangman wait` start a guard, `hangman guard` in `ps`,
before they submit, which withdraws the request when the client dies:

- The client and the guard share a pipe. The client stands the guard down
  whenever it stops on its own terms: the request was decided, `--wait`
  passed (the request stays pending, for `hangman wait`), the broker was out
  of reach, or the client withdrew the request itself on Ctrl-C or SIGTERM.
  When the pipe closes without that, the client is gone, or was interrupted
  before the broker answered its submit, and the guard withdraws the request.
  One that is no longer pending stays as it is.
- When the client's wait was open, the guard also runs the notify command's
  `end`, with the client's `HANGMAN_PID`, so a tab that showed the wait stops
  showing it.
- It runs in a session of its own, and nothing runs it: the client starts it
  through a launcher that exits at once. Claude Code signals every process it
  finds below the command by parent pid, in any session.
- Its stdin, stdout and stderr are the null device, and it holds no other
  descriptor of the harness's, so a harness that reads a command's output to
  the end doesn't wait for it.
- It lives as long as the client. After the client is killed, it tries for
  10 seconds at most, and runs the notify command for 5 more at most. A
  request the broker doesn't know is tried again, since the client may have
  died with its submit on the way.
- A kill that takes a whole cgroup, as stopping a systemd unit does, takes the
  guard too. A client that can't start its guard says so on stderr
  (`hangman: warning: no guard for request ...`) and goes on.

A harness can also go without stopping its commands: maki does when its terminal
closes, and when it is killed. The client gets no signal then, so it watches its
stderr, and withdraws the request, as on Ctrl-C, once nobody can read it:

- That takes a pipe, a socket or a terminal. When stderr is a file, as under
  Claude Code, or goes to `/dev/null` or another program (`2>&1 | tail -1`), the
  client goes on waiting, and the request stays pending until you decide it or it
  expires.
- `hangman run ... 2>&1 | head -1` withdraws the request as soon as `head` has
  its line: the rest of the output would be lost.

## Routing: what runs here and what goes to vm-ops

`hangman route` decides whether a bash command an agent wants to run in vm-dev
has to go through hangman instead: because it names a kube context, an AWS
profile or a host that only vm-ops reaches. A harness asks it before every bash
command and blocks the ones bound for vm-ops, with a reason written for the
agent that says how to run them with `hangman run`. `git`, `rg`, builds and
everything else run as before. Nothing is sent to the broker.

The rules are the `[route]` section of `~/.config/hangman/client.toml`; hangman
has none of its own. [deploy/client.example.toml](deploy/client.example.toml) is
a complete config, and `hangman route --help` explains every setting.

```toml
[[route.rule]]                  # targets, whatever program names them
to       = "hangman"
contexts = ["prod", "acme-prd*"]
profiles = ["Production/*"]
hosts    = ["*.internal.example.com"]
note     = "Shown to agents when this rule sends a command through hangman."

[[route.rule]]                  # a program's calls, by their arguments
to      = "local"
program = "kubectl"
args    = ["config *", "version --client*"]

[route.require]                 # calls that must name their target, or are blocked
context = ["kubectl", "helm"]
profile = ["aws"]

[route.tests]                   # hangman route --test
hangman = ["kubectl --context prod get pods"]
local   = ["git status", "hangman run -d x -- kubectl --context prod get pods | jq ."]
blocked = ["kubectl get pods"]
```

- hangman reads the contexts (`--context`, `--kube-context`,
  `kubectl config use-context`, `kubectx`), the profiles (`--profile`,
  `AWS_PROFILE`, `assume`) and the hosts given to curl, wget and other HTTP
  clients, through wrappers (`sudo`, `xargs`, `rtk`), `eval`, `assume --exec`,
  the code a shell, `su` or python gets from `-c`, in a cluster of options too
  (`bash -lc`), and heredocs and here-strings fed to one. It reads what
  `find -exec`, `trap` and `script -c` run, too, and code for a shell among a
  script's arguments (`bash ./with-env.sh bash -c "..."`). Shell code may have
  expansions in it (`bash -c "... $NS"`): a target built at run time isn't read,
  and the rest is.
  A URL in a commit message or an `echo` is not a host.
- Each target is checked against the rules in order, and the first match
  decides. A command goes through hangman if anything in it does.
- A `program` rule matches that program's calls, and `args` match its arguments
  written as one line, so `config *` means the first one is `config`. It teaches
  hangman a tool it can't read, such as `pulumi up --stack production`.
- `require` blocks a call that names no target, which would use vm-dev's default
  context or profile, where routing can't see it.
- A `hangman` call's own arguments are skipped: they are bound for vm-ops.
  `--json` says whether the command waits for the operator (`waits`): it calls
  `hangman run` or `hangman wait`.
- A misspelled setting is an error, so a rule can't be silently missing.
- `hangman route --test` checks the commands in `[route.tests]`, both ways.

Routing is a convenience, not a boundary. The boundary is that vm-dev holds no
credentials for protected environments, so a command that slips past the rules
(a name built at run time, a python client) fails there. Until vm-dev's
credentials are gone, routing is all that stands between an agent and them.

### Pi

[integrations/pi/hangman.ts](integrations/pi/hangman.ts) is a Pi extension. Load
it in every project by adding its absolute path to `extensions` in
`~/.pi/agent/settings.json` (a project-local extension loads only in a trusted
project):

```json
{ "extensions": ["/path/to/hangman/integrations/pi/hangman.ts"] }
```

- Before each bash tool call, including codemode's, it runs `hangman route` and
  blocks a command bound for vm-ops. The agent gets hangman's reason.
- It fails closed: when `hangman route --test` fails at session start, or
  `hangman route` can't decide, every bash call is blocked with the error.
- Pi's bash tool sends SIGKILL to the whole command on Esc or a timeout. The
  client's guard withdraws a pending request then, but the tool result doesn't
  say so. A command that calls hangman gets SIGTERM instead, and SIGKILL 11
  seconds later, so the client withdraws the request itself, and says so.
- Pi's bash tool has no timeout, so bash commands get `HANGMAN_WAIT=15m` (the
  default `pending_ttl`): `hangman run` waits for the operator instead of
  exiting 75 after 90 seconds.
- The system prompt gets a `<hangman>` section: how to use hangman, the routing
  rules (`hangman route --rules`, notes included) and `hangman tools`.
- The client labels the request with Pi's session (`PI_SESSION_ID`).

`HANGMAN_BIN` names the hangman binary, if it isn't `hangman` on `PATH`.

### Claude Code

[integrations/claude-code/hangman-hook.sh](integrations/claude-code/hangman-hook.sh)
is a Claude Code hook. Register it in your user settings,
`~/.claude/settings.json`, so it runs in every project and for you alone: a
repo's `.claude/settings.json` would reach everyone who works in that repo.
Merge this into the `env` and `hooks` already there:

```json
{
  "env": { "HANGMAN_WAIT": "15m" },
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "Bash|Monitor|WebFetch",
        "hooks": [
          {
            "type": "command",
            "command": "/path/to/hangman/integrations/claude-code/hangman-hook.sh",
            "timeout": 30,
            "onFailure": "block"
          }
        ]
      }
    ],
    "SessionStart": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "/path/to/hangman/integrations/claude-code/hangman-hook.sh",
            "timeout": 30
          }
        ]
      }
    ]
  }
}
```

- Before each Bash command, Monitor command and WebFetch, the hook runs
  `hangman route` and denies a call bound for vm-ops. Claude gets hangman's
  reason. A WebFetch and a Monitor WebSocket watch fetch their URL from vm-dev,
  so the hook routes the URL as `curl URL`.
- It fails closed: when `hangman route --test` fails, or `hangman route` can't
  decide, every call is denied with the error. The tests run before every call,
  so a fixed config works at once, with no restart. `"onFailure": "block"`
  (Claude Code 2.1.295 or later) blocks the call when the hook can't start,
  crashes or times out; without it, Claude Code lets the call through.
- A Bash command that reaches its timeout (2 minutes by default) is moved to the
  background, not stopped, and Claude is told when it finishes. So, as under Pi,
  `HANGMAN_WAIT=15m`: `hangman run` waits for the operator instead of exiting 75
  after 90 seconds.
- Esc, and stopping a background task, send SIGTERM to the whole command and
  SIGKILL 1.5 seconds later, each to every process below it, in any session.
  The client withdraws a pending request on SIGTERM, and its guard does when
  the SIGKILL comes first, so unlike Pi, Claude Code needs no gentler stop.
- The SessionStart hook adds a `<hangman>` section to the context: how to use
  hangman, the routing rules and `hangman tools`. It runs again after `/clear`,
  a resume and a compaction. A session already running when you register the
  hooks gets the PreToolUse hook at once, but the section only at one of those.
- The client labels the request with Claude Code's session
  (`CLAUDE_CODE_SESSION_ID`).

`HANGMAN_BIN` names the hangman binary, if it isn't `hangman` on `PATH`. The
hook needs `jq`.

### hax

hax has no hooks. It runs every bash command as `SHELL -c COMMAND`, with the
shell named by its `bash.shell` setting, so the integration is a shell,
[integrations/hax/hangman-bash](integrations/hax/hangman-bash), and a skill that
tells the agent about hangman,
[integrations/hax/skill](integrations/hax/skill/SKILL.md). Set both up in your
own hax config, so they apply in every project and for you alone.
`make install` puts the shell beside the client, in `~/.local/bin`; name it in
`~/.config/hax/config.json` by its full path, since hax doesn't expand `~`
there:

```json
{ "bash": { "shell": "/home/you/.local/bin/hangman-bash" } }
```

and link the skill:

```sh
mkdir -p ~/.config/hax/skills
ln -s /path/to/hangman/integrations/hax/skill ~/.config/hax/skills/hangman
```

- Every bash command goes through `hangman route` before bash sees it. A
  local one runs in bash, unchanged. One bound for vm-ops doesn't run: the
  agent gets hangman's reason, and exit status 126.
- It fails closed: when `hangman route --test` fails, or `hangman route` can't
  decide, no command runs, and the agent is told why. The tests run before
  every command, so a fixed config works at once.
- **hax fails open when the shell is missing.** If `bash.shell` names nothing
  executable, hax prints `bash.shell: '...' not found or not executable; using
  default` once, at startup, and runs its own bash: nothing is routed.
  `HAX_BASH_SHELL`, when set, overrides `config.json`. That is why the shell is
  installed, not named in the checkout: a checkout that moves, or is on a
  commit without the file, would turn routing off. Run `make install` again
  when the shell changes. The agent sees the shell under Environment in its
  prompt, and the skill tells it to warn you when that isn't `hangman-bash`. A
  skill link that leads nowhere only leaves the skill out.
- A command that reaches hax's bash timeout (2 minutes) is moved to the
  background as a task, and the agent is told when it finishes. So, as under
  Claude Code, commands get `HANGMAN_WAIT=15m`, unless it is set. With
  `no_tasks` on, a timeout stops the command instead: set `HANGMAN_WAIT` under
  `bash.timeout` then.
- Esc Esc, and killing a task (`task_wait`'s kill, `/tasks kill`), send SIGTERM
  to the whole command and SIGKILL `bash.timeout_grace` (2 seconds) later. The
  client withdraws a pending request on SIGTERM, so no gentler stop is needed.
  A `bash.timeout_grace` of 0 sends SIGKILL at once, and the client's guard
  withdraws the request.
- Leaving a conversation kills its tasks outright. At the end of a one-shot
  run (`hax -p`), and on quitting, `/new` and `/resume`, hax sends SIGKILL to
  every task still running and says `stopping N running background tasks`. A
  `hangman run` waiting in one can't withdraw its request, so its guard does,
  a few milliseconds after the kill. The skill tells the agent to wait for a
  task before it ends a one-shot run, since the result is lost.
- The skill's description is in every session's prompt, and the agent reads
  the rest when it needs a protected environment. hax has no place for the
  live rules that the Claude Code hook and the Pi extension add, so the skill
  has the agent run `hangman route --rules` and `hangman tools` itself.
  `--bare` and `no_skills` leave the skill out; routing still applies.
- Commands get `HANGMAN_HARNESS=hax`, so the console labels their requests
  hax. hax exports no session id.
- A subagent (`hax -p`, started by the agent) reads the same config, so its
  commands are routed too.

`HANGMAN_BIN` names the hangman binary, if it isn't `hangman` on `PATH`. The
shell needs `jq` and GNU `timeout`.

### OpenCode

[integrations/opencode/server.ts](integrations/opencode/server.ts) is a plugin
for OpenCode 2.4, written to its V2 plugin API (OpenCode 1's plugins don't run
there). Link its directory into your own OpenCode config, so it applies in
every project and for you alone. OpenCode loads plugins when its background
server starts, so restart that:

```sh
mkdir -p ~/.config/opencode/plugins
ln -s /path/to/hangman/integrations/opencode ~/.config/opencode/plugins/hangman
opencode service restart
```

- Before each shell tool call, the plugin runs `hangman route` and fails a call
  bound for vm-ops before it runs. The agent gets hangman's reason. That
  covers a subagent's calls, and a shell call made from code mode's `execute`
  tool.
- A web fetch connects from vm-dev, whether the `webfetch` tool makes it or
  `fetch()` in code mode does. So when OpenCode checks the fetch's
  permission, the plugin routes its URL as `curl URL`, and denies the fetch
  when it has to go through hangman.
- It fails closed: when `hangman route --test` fails, or `hangman route` can't
  decide, every shell call and web fetch is refused with the error. The tests
  run before every call, so a fixed config works at once, with no restart.
- **OpenCode fails open when the plugin doesn't load.** A syntax error, a
  setup that throws, or a link that leads nowhere: OpenCode runs without the
  plugin and routes nothing. It says so in its log at most
  (`~/.local/share/opencode/log/`), never on screen. So set up the backstop
  below as well.
- A shell call that reaches its timeout (2 minutes by default) is moved to the
  background, not stopped, and the agent is told when it finishes. So, as under
  Claude Code, commands get `HANGMAN_WAIT=15m`, unless it is set. One the agent
  starts in the background (`background: true`) has no timeout unless it is
  given one, and then the timeout stops it, which withdraws the request: the
  section tells the agent not to give one.
- Esc sends SIGTERM to the whole command, and the client withdraws a pending
  request, so no gentler stop is needed. Stopping OpenCode's server withdraws a
  request that waits in the background, too.
- Each session's system prompt, a subagent's included, gets a `<hangman>`
  section: how to use hangman, the routing rules and `hangman tools`. It is
  built at the session's first model call, and while routing is broken, again
  at each one.
- The client labels the request with OpenCode's session
  (`OPENCODE_SESSION_ID`). A command you type with `!` gets no session id, and
  the plugin doesn't route it, as under Claude Code and Pi.
- Commands run in the server's environment, not the TUI's. In a TUI attached
  to a server started outside tmux, they had no `TMUX_PANE`, so a `notify`
  command that finds your pane by it can't show which TUI waits on you. A
  TUI started with `--standalone` runs a server of its own, which has its
  pane.

The backstop is hax's shell. OpenCode runs every shell command, yours and the
agent's, as `SHELL -c COMMAND`, with the shell named by its `"shell"` setting,
so [integrations/hax/hangman-bash](integrations/hax/hangman-bash) routes every
command even when the plugin doesn't load. `make install` puts it in
`~/.local/bin`; name it in `~/.config/opencode/opencode.json` by its full path:

```json
{ "shell": "/home/you/.local/bin/hangman-bash" }
```

- A command bound for vm-ops doesn't run: the output is hangman's reason, with
  exit status 126. A local one runs in bash. With the plugin loaded too, the
  plugin refuses first, and a local command is routed twice. Each routing
  takes about 35 ms in vm-dev (`hangman route --test`, then the decision).
- It routes the commands you type with `!` as well.
- **A `"shell"` that names nothing is ignored without a word**: OpenCode runs
  its own bash, and its log says nothing about it. That is why the shell is
  installed, not named in the checkout. The shell tool's description, which
  the agent reads, names the shell: "Commands run on Linux using
  hangman-bash."
- It leaves the label to the client: OpenCode sets `OPENCODE_TERMINAL` for every
  command it runs, and then the shell doesn't set `HANGMAN_HARNESS=hax`.
- Web fetches need the plugin.

To check that routing is on, ask the agent in a new session to run one of your
`[route.tests]` `hangman` commands. The plugin fails the shell call with
hangman's reason; the backstop alone gives that reason as the command's
output, with exit status 126.

`HANGMAN_BIN` names the hangman binary, if it isn't `hangman` on the server's
`PATH`.

### maki

[integrations/maki](integrations/maki) is a plugin for maki 0.8, and hax's
shell is its backstop. Run `make install` first, from the checkout with the
plugin in it, even if both programs are installed already. With an older
`hangman` on maki's `PATH`, the plugin blocks every command, and an older
`hangman-bash` in `BASH_ENV` does too. Set up both parts in your own maki
config, so they apply in every project and for you alone. Link the directory
where maki looks for packages:

```sh
mkdir -p ~/.local/share/maki/site/pack/hangman/start
ln -s /path/to/hangman/integrations/maki ~/.local/share/maki/site/pack/hangman/start/hangman
```

`make install` puts the shell in `~/.local/bin`. Name it by its full path in
`~/.config/maki/.env`, which maki loads into its environment when it starts:

```sh
BASH_ENV=/home/you/.local/bin/hangman-bash
```

Then restart maki.

- Before each bash call, the plugin runs `hangman route` and denies a command
  bound for vm-ops, before maki asks you for permission to run it. The agent
  gets hangman's reason. That covers a subagent's calls, and those made by
  `batch` and `code_execution`.
- A webfetch connects from vm-dev, so the plugin routes its URL as `curl URL`.
- It fails closed: when `hangman route --test` fails, or `hangman route` can't
  decide, every bash call and webfetch is denied with the error. The tests run
  before every call, so a fixed config works at once, with no restart.
- **maki fails open when the plugin doesn't load.** A syntax error, or a link
  that leads nowhere: maki runs without the plugin and routes nothing. It says
  so in the status line, for less than 3 seconds, or on stderr under `maki -p`.
  With `--no-plugins` it says nothing. That is what the backstop is for.
- **Another package can drop the plugin's denial**, and maki says nothing. A
  layer on `tool.*.input` runs outside every tool's own layers, and one that
  returns nothing drops what they answered. The backstop still stops the
  command, but nothing stops the web fetch.
- maki kills a command at its timeout (2 minutes by default), so the plugin
  gives a call of `hangman run` or `hangman wait` a timeout of a day, and the
  client stops by itself once its `--wait` passes. The `<hangman>` section has
  the agent give `--wait 15m`, and so do the commands in the reason for a denial.
  The agent waits meanwhile. Ctrl+B moves the call
  to the background, or the agent starts it there (`background: true`), and gets
  the result as a message.
- `code_execution` stops the calls it makes after 30 seconds, unless the code
  gives them longer, and the plugin can't raise that. So a `hangman run` is
  refused there, and the agent is told to call the bash tool directly.
- Stopping a waiting `hangman run` withdraws its request. maki stops commands
  with SIGKILL alone: on Esc Esc, `/new`, `/reload` and quitting, at a timeout,
  when you or the agent stop a background task, when `maki -p` is interrupted
  or its `--background-timeout` runs out, and on ACP's `session/cancel` and
  `session/close`. So the client's guard withdraws the request (see
  [When the client is killed](#when-the-client-is-killed)), and the stopped
  call's output doesn't say so. Closing maki's terminal, or killing maki, stops
  nothing, but the client sees that nobody reads its output any more, and
  withdraws the request itself, unless its stderr goes elsewhere.
- The system prompt, a subagent's included, gets a `<hangman>` section: how to
  use hangman, the routing rules and `hangman tools`. In the TUI, it is built at
  the session's first prompt, and while routing is broken, again at each one.
  `maki -p`, `maki acp` and SDK mode build it once, when they start: restart
  them to give the agent new rules. If routing was broken then, the section
  says so, and how to get the rules once it is fixed. maki waits for
  `hangman tools`, for 3 seconds at most, which is what a broker that is off
  costs.

The backstop works because maki runs every command, yours and the agent's, as
`bash -c COMMAND`, and bash first sources the file that `BASH_ENV` names. There,
[integrations/hax/hangman-bash](integrations/hax/hangman-bash) asks
`hangman route`, and ends that bash when the command can't run here:

- The output is hangman's reason, with exit status 126. A local command runs as
  it would have. With the plugin loaded too, the plugin denies first, and a
  local command is routed twice.
- It routes the commands you type with `!` as well, which the plugin never
  sees.
- Commands get `HANGMAN_HARNESS=maki`, unless it is set. maki exports no session
  id, so without the backstop the console doesn't say that a request came from
  maki.
- They get no `HANGMAN_WAIT`, unlike under hax. maki kills a command you type
  after 5 minutes, and the agent's after 2 where the plugin doesn't see the
  `hangman run` (in a script file, or when the plugin isn't loaded). At the
  default 90 seconds, the client stops first, with the request still pending,
  and prints the `hangman wait ID` to run. So leave `HANGMAN_WAIT` unset in
  maki's environment.
- **A `BASH_ENV` that names nothing is ignored without a word**, by maki and by
  bash. That is why the shell is installed, not named in the checkout. And
  other settings win over this one: a `BASH_ENV` already in your environment,
  and one in the `.maki/.env` of a project you told maki to trust.
- bash ignores `BASH_ENV` in POSIX mode, so `POSIXLY_CORRECT` in maki's
  environment, even empty, switches the backstop off. So does `POSIX_PEDANTIC`,
  or a `SHELLOPTS` with `posix` or `privileged` in it.
- It checks a bash that runs a command, not the ones that command starts, nor
  one that runs a script file.
- Web fetches need the plugin.

To check that routing is on, type `!` and one of your `[route.tests]` `hangman`
commands in a new session: the backstop answers with hangman's reason. Then ask
the agent to run the same command. The plugin denies it with the reason alone,
and maki never asks for permission. If maki asks, or the reason ends in
`Exit code: 126`, the plugin isn't loaded.

`HANGMAN_BIN` names the hangman binary, if it isn't `hangman` on maki's `PATH`.
The backstop needs `jq` and GNU `timeout`.

## The operator: the broker in vm-ops

`hangman serve` runs the broker and the TUI in one process, in the operator's
own account. Setting up vm-ops (the `ops` account, the sudoers rule, lingering,
the firewall) is in
[docs/runbooks/install-vm-ops.md](docs/runbooks/install-vm-ops.md), and every
setting is in [deploy/serve.example.toml](deploy/serve.example.toml).

## The TUI

The TUI is the only place a request can be approved, denied or killed. It lists
the requests, opens each one for review, and shows the tool manifest that agents
see. This example has five requests:

```
 Listen:   100.64.0.1:7700         <1> Requests  <enter>  Review
 Run as:   ops                     <2> Tools     <:>      Command
 Open:     2 pending, 1 running                  <?>      Help
 Tools:    built 17:19                           <ctrl-c> Quit
 Notify:   osc777, bell, via tmux

╭─────────────────────────────────────────── requests[5] 2 pending ────────────────────────────────────────────╮
│ CODE  HOST        SESSION           KIND    STATUS     AGE   !    CALLS                   DESCRIPTION        │
│ RHKY  vm-dev      payments          bash    pending?   4m         psql?                   Count the users    │
│ 53X7  vm-dev      payments          exec    running    2m         aws                     List the buckets   │
│ 2UZD  vm-dev      catalog           bash    pending    9s    1    aws kubectl grep        Count running pods │
│ 3JNJ  vm-dev      catalog           exec    completed  6m    R    aws                     Check EKS auth     │
│ GFPR  vm-dev      catalog           exec    denied     8m         kubectl                 Restart api-0      │
╰──────────────────────────────────────────────────────────────────────────────────────────────────────────────╯
  <requests>
```

The header shows the broker's state on the left and the keys for the current
view on the right. Under the list, a status line says what an action did
(`approved 53X7`), cut to one row, and the breadcrumb shows where you are:
`requests`, then `tools` or the code of the request under review.

The console needs a terminal of at least 57 columns by 19 rows: 52 columns with
vetting off, and more rows while the header shows an alert. On a smaller one it
shows only that, how many requests are pending, and the alert, and no key acts
on a request, so nothing is approved, denied or killed on a screen that doesn't
show it. ctrl-e and ctrl-g still hide the header and the breadcrumb, which can
make room, and ctrl-c quits when no request is open; with one open, quitting
asks first, so make the terminal bigger. Desktop notifications still arrive.

### The header

| Field    | Shows                                                                                                                                                            |
| -------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `Listen` | The address the broker serves on                                                                                                                                 |
| `Run as` | The account approved commands run as. It reads `this account (testing only)`, in red, when `run_as` is empty                                                     |
| `Open`   | How many requests are pending, in yellow when there are any, and how many are running                                                                            |
| `Tools`  | When the tool manifest was built, or that it is building or failed. Probe issues add `N issue(s): :tools`                                                        |
| `Vetter` | The AI vetter's model and account, or `off`, and how many vets are reading and queued. It reads `as this account (testing only)`, in red, when `run_as` is empty |
| `Notify` | How the console tells you a request is waiting, or `off`. Yellow when tmux would drop notifications                                                              |
| `Alert`  | Appears when a connection from outside the allowlist is rejected, or an audit log write fails: the latest of those, and how many connections were rejected       |

### The request list

Open requests come first, oldest first, then finished ones, newest first.
Pending requests are white, running ones green, and finished ones gray, their
`!` and `AI` cells included. The selected row is a bar in its own color, with
dark text on it, so it still shows the request's status. The title counts the
requests, and the pending ones in yellow.

| Column        | Shows                                                                                                                               |
| ------------- | ----------------------------------------------------------------------------------------------------------------------------------- |
| `CODE`        | A four-character code. `hangman run` prints it too (`submitted RHKY`), so you can match a row to the agent's terminal               |
| `HOST`        | The allowlist name of the address that sent it                                                                                      |
| `SESSION`     | The agent's session name, self-reported: `HANGMAN_SESSION_NAME`, by default the directory it ran `hangman run` in                   |
| `KIND`        | `exec` (argv, run with no shell), `bash` or `python`                                                                                |
| `STATUS`      | `pending` or `running` while the request is open, then how it ended (below)                                                         |
| `AGE`         | How long ago the broker received it                                                                                                 |
| `!`           | Flags and redactions; see [The `!` column](#the--column)                                                                            |
| `AI`          | With vetting on, the AI vetter's findings; see [The AI vetter](#the-ai-vetter)                                                      |
| `CALLS`       | The programs it calls, or for python the top-level modules it imports. A trailing `?` marks one the tool manifest says vm-ops lacks |
| `DESCRIPTION` | The agent's `-d`, cut to fit. The review shows all of it                                                                            |

On a terminal too narrow for every column, the list spares columns so the
description keeps at least 20 cells, in this order: HOST goes below 119
columns, then KIND; CALLS narrows to 14 cells, then SESSION to 10; then AGE
goes, and below 79 columns SESSION. The review shows each of them. With vetting
off, every step comes 5 columns sooner. CODE, STATUS, `!`, `AI`, CALLS and
DESCRIPTION always stay, down to 57 columns (52 with vetting off). CALLS shows
whole calls and counts the ones it has no room for, `kubectl aws +2`, instead
of cutting one off.

A request ends `completed`, `failed`, `denied`, `expired` (nobody approved it in
time), `canceled` (the agent withdrew it) or `refused` (by the broker, before
review). `pending?` means no client is waiting for the result: the agent stopped
polling, and it gets the result only if it runs `hangman wait ID`.

`:clear` takes every finished request off the list and leaves the open ones. It
goes by the list as drawn, so a request that ended since the last redraw stays
until you have seen it. Nothing is deleted: the audit log keeps every request,
an agent can still fetch a cleared one's result with `hangman wait`, and a
restarted broker lists the 200 most recent requests again, cleared ones
included.

### The `!` column

`!` marks a request that needs a closer look. It holds a number, an `R`, or both
(`2R`):

- The number counts the flags hangman's analyzer raised on the request's argv,
  script and aux files.
- `R` means credentials were redacted from the command's output. It can appear
  only once the command has run.

In an open request's row, a filled cell is yellow unless the row is selected; a
finished request's is gray, like the rest of its row. The review lists each
flag, with its line, under FLAGS, and each redaction under OUTCOME.

A flag marks code that hides what will actually run, or text that is hard to
review:

| Flag              | Raised when                                                                                                                       |
| ----------------- | --------------------------------------------------------------------------------------------------------------------------------- |
| `eval`            | bash `eval` runs a string as code                                                                                                 |
| `source`          | the script sources a file (`source` or `.`)                                                                                       |
| `dynamic-command` | a command name is built at run time (`$cmd …`)                                                                                    |
| `decode-exec`     | decoded data is run as code (`base64 -d \| bash`)                                                                                 |
| `download-exec`   | downloaded data is run (`curl … \| sh`, or a file the script downloaded)                                                          |
| `python-exec`     | python `exec()`, `eval()` or `compile()`                                                                                          |
| `dynamic-import`  | `__import__` or `importlib.import_module` with a computed module name                                                             |
| `parse-error`     | the script doesn't parse, or python analysis is unavailable, so nothing was extracted reliably                                    |
| `text`            | text the review has to escape: terminal controls, carriage returns, bidi or invisible characters, non-ASCII spaces, invalid UTF-8 |
| `long-line`       | a line is longer than 200 characters                                                                                              |
| `encoding`        | a script, heredoc or aux file declares a python encoding other than UTF-8 (`# coding: utf-7`), which can make a comment run       |

A python file or stdin script is analyzed as python decodes it, so under a
declared encoding, what a comment line hides shows up in CALLS and IMPORTS.

The analysis is advisory: `eval` and variables can hide a call. An empty `!`
doesn't mean a request is safe. The review always shows the whole payload.

### Reviewing a request

`enter` opens the selected request in the list's place, titled
`requests › review` and the request's code. While another request is
pending, `[*]` leads the title, its asterisk yellow, so a request that
arrives during a review shows even with the header hidden. The review is
laid out the way [mdterm](https://github.com/bahdotsh/mdterm) lays out a
document, in its colors: a rule sets each section apart, `▸` marks a part of
a section, and text an agent or a model wrote sits beside a quote bar (`┃`),
which hangman's own headings and labels never have. Every row wraps to the
review's width, so nothing hides off to the right. From the top, the review
shows:

- the code, kind and status, and when it arrived, with how long ago, which
  counts up while the review is open. A pending request that no client is
  waiting for gets a warning.
- under it, with no rule between, FROM (the host and its address), SESSION
  (self-reported), TIMEOUT, and the request's SHA-256, each value wrapping
  under itself, beside its label. Approving binds to that hash: the broker
  runs exactly the bytes you reviewed. TIMEOUT is how long the command may
  run, such as `5m`, marked `(the default)` when the agent didn't choose one.
  A request from before the broker last started shows no value there: its
  default wasn't recorded.
- DESCRIPTION, marked as the agent's claim, not verified, and quoted. It wraps
  at spaces, like the flags and the AI vetter's report: a word that doesn't
  fit starts the next row whole, and only a word wider than the review is
  split.
- With vetting on, the AI VETTER's report, led by its recommendation; see
  [The AI vetter](#the-ai-vetter).
- FLAGS, when there are any.
- WHAT HANGMAN EXTRACTED: the calls or imports, each marked `not installed` when
  the manifest lacks it, and the AWS profiles, kube contexts and variables the
  request names, one variable to a row. It is advisory, like the flags.
- The payload, exactly as it will run: COMMAND, one argv element per line, or
  SCRIPT; then each AUX FILE. A script and each aux file sit in a dim box with
  their line numbers outside it, syntax-colored as bash, python or SQL: the
  script by its kind, an aux file by its extension (`.sh`, `.bash`, `.py`,
  `.sql`, `.psql`, `.pgsql`) or its `#!` line. The box's label names the
  language, or says why the text isn't colored. Characters that can't be shown
  raw are escaped and highlighted, and a long line in a script, a file or the
  output wraps onto a row marked `↪`.
- OUTCOME, once the command has run: its exit status or signal, how long it ran,
  whether the output was truncated or redacted, and STDOUT and STDERR as vm-dev
  got them (the first 2000 lines of each). A command hangman stopped at its
  timeout or on a kill, or never started, has no exit status, and the row says
  why: `timed out after 5m0s · no exit code · ran 5m0.15s`.

`]` brings the next section of the review to its top, and `[` the previous
one, the way mdterm moves between headings. A section starts under each rule,
and each aux file counts as one. From inside a section, `[` goes back to its
start first, and it ends at the top. A `▸` heading isn't a stop, and neither
is a heading that a description writes into itself.

The colors follow the program that runs the text, since a string or a comment
reads as inert: bash is colored from the same parse as the analysis, SQL by
psql's rules (an `E'...'` string takes backslash escapes, a backslash command
ends with its line), python by its tokenizer's. Text isn't colored when its
program would read it differently from how the review shows it: text with
characters the review escapes, python that declares a coding other than UTF-8
(which the `encoding` flag also reports), and SQL that names
`standard_conforming_strings` or the client encoding. The design doc has the
cases that decided this.

The buttons depend on the status: Close, Deny and Approve while the request is
pending, Close and Kill while it runs, and Close after that. Focus starts on
Close, so a double `enter` opens and closes a request and can never approve it.
Deny asks for a reason, which goes back to the agent, and so does `d`. `D`
denies with the AI vetter's reason instead, the one beside `✗ DENY`, without
asking; when the vetter gave none, `D` asks for one, like `d`. `A` does what
Approve does. Kill asks you to confirm, then stops every process the command
started. While the AI vetter is still reading a request, Approve and `A` ask
first, with focus on Cancel.

### The AI vetter

With `[vetting]` set in serve.toml, a model reads each request before you
decide on it, in two passes:

1. **Reading**: it gets the payload, with comments removed, and how vm-ops will
   run it, but not the agent's description, which is the attacker's framing.
   It reports what the payload does, its effects (each an action, a target and
   where), any hidden text it decoded, and warnings.
2. **Comparing**: it gets the description and that account, never the
   payload, lists where they disagree, and says whether it found a reason to
   deny the request.

The review shows the report under DESCRIPTION. Its first line is the
recommendation: `✗ DENY` and the model's reason in a sentence, or
`– no reason to deny found`. Then WHAT IT DOES, in a sentence or two, the
EFFECTS as a table of actions and their targets, any HIDDEN TEXT IT DECODED,
and WARNINGS, each with where in the payload the model saw it; then where the
description and that reading disagree, what the description says beside what
the payload does. The model is asked to keep every entry short, since a long
report is read in part. Its text is escaped like the request, and quoted like
the description: it is a model's reading of attacker-written text, so it can
be wrong or misled, and what it decodes is its account of the bytes, not the
bytes.

It only warns, or recommends denying. It never approves or recommends
approving, and gives no score: a payload written to hijack the vetter could
otherwise make it say approve, at the moment you're in a hurry. So
`no reason to deny found`, like an empty list's `nothing found`, doesn't mean
safe. Nothing it writes goes back to the agent on its own, so a payload can't
be reworked until it passes.

`D` is the exception, and you choose it each time: it denies with the vetter's
reason, which the agent gets as yours. Read the reason before you press `D`.
The agent learns what the vetter objected to and can rework the payload around
it, and the reason is a model's text, which a payload can steer. It goes as
the review shows it, on one line, with any character the review escapes sent
as its marker. The denied request's REASON quotes it, under
`the AI vetter's deny reason`.

Lines starting `⚠ hangman:` are hangman's own, not the model's. One says the
provider's safety filter stopped the model while it read the payload: its
account may then be incomplete, or a placeholder that reads as nothing found.
A payload that trips a safety filter is suspect in itself.

The list's `AI` column shows `…` while the vetter reads, then the number of
warnings, disagreements, hangman notices and a recommendation to deny, `✗`
when a pass failed, `-` when
the request wasn't vetted (too large, or decided before its turn), and nothing
when nothing was found.

While the vetter reads, the review shows a spinner and how long it has been
reading.

Approve waits for the vetter. Pressed while it reads, Approve (or `A`) asks
whether to approve without the report; the audit log then records that the
approval came first. If the report arrives while you're on Approve, focus goes
back to Close, so read it before you press again. In the same way, the first
`A` after a report arrives approves nothing, unless you pressed another key in
the review since: the status line says the vetter just reported, and the next
`A` approves.

The backends are Claude Code in print mode (`claude -p`, on a Claude
subscription), run as a `hangman-vetter` account with no tools, and any
OpenAI-compatible chat completions endpoint, such as OpenCode Zen's. Step 11 of
[docs/runbooks/install-vm-ops.md](docs/runbooks/install-vm-ops.md) sets up
either one, and [deploy/serve.example.toml](deploy/serve.example.toml)
documents each setting.

### The tool manifest

`2` or `:tools` shows the manifest exactly as `hangman tools` prints it to
agents, with any probe issues above it. Only the operator sees those. `r`
rebuilds the manifest.

### Keys

| Key                    | Does                                                                                  |
| ---------------------- | ------------------------------------------------------------------------------------- |
| `j`/`k`, `↑`/`↓`       | Move in the list, or scroll the review                                                |
| `pgup`/`pgdn`, `g`/`G` | Page, or jump to the top or the bottom                                                |
| `[`/`]`                | In a review: bring the previous or the next section to the top, as in mdterm          |
| `enter`                | Review the selected request                                                           |
| `tab`, `←`/`→`         | In a review: move between the buttons. Focus starts on Close                          |
| `enter`                | In a review: press the focused button                                                 |
| `d`                    | In a review: deny a pending request, with a reason that goes back to the agent        |
| `D`                    | In a review: deny with the AI vetter's reason; with none, ask for one, as `d` does    |
| `A`                    | In a review: approve a pending request, as Approve does                               |
| `esc`                  | Close the review or the tool manifest                                                 |
| `2`, `:tools`          | The tool manifest; `r` rebuilds it, and `1` or `esc` goes back                        |
| `:clear`               | Take the finished requests off the list; the audit log keeps them                     |
| `:`                    | The command bar: `requests`, `tools`, `clear`, `notify` (a test notification), `quit` |
| `?`                    | Help                                                                                  |
| `ctrl-e`, `ctrl-g`     | Hide or show the header, or the breadcrumb, for more rows in the list or a review     |
| `ctrl-c`               | Quit. With requests open, it asks first: pending ones expire, running ones are killed |

`1`, `2`, `:`, `?`, `ctrl-e` and `ctrl-g` work in every view, a review
included; `1` and `2` close the review. `A` is the only key that approves on
its own, and only in a review, and there is no HTTP route that approves,
denies or lists requests.

### Notifications

When a request arrives, the console asks your terminal for a desktop
notification, the way Claude Code does: an escape sequence that ssh and tmux
carry to the terminal, which shows it as a toast. The title names the request's
code and host, and the body its session and description, escaped as in the
list. Requests that arrive within 2 seconds of a notification share the next
one. `:notify` sends a test notification. The `[notify]` section of
`serve.toml` sets:

| Setting       | Does                                                                                                |
| ------------- | --------------------------------------------------------------------------------------------------- |
| `method`      | The sequence your terminal reads: `osc777` (Ghostty, the default), `osc9` (iTerm2), `osc99` (kitty) |
| `bell`        | Also rings the bell (default on)                                                                    |
| `remind`      | Shows the notification again at this interval while a request waits (default off)                   |
| `expire`      | `osc99` only: `never` keeps the notification until you dismiss it; `30s` closes it after 30 seconds |
| `tmux_layers` | How many tmux servers sit between hangman and the terminal. See below                               |

Nothing is sent while the console has focus, since the list is already in
view. The terminal reports focus, and tmux passes those reports on when its
`focus-events` option is on. Without them, every request is announced.

#### Through tmux

tmux is a terminal itself, and it swallows a notification sequence it doesn't
handle. So in tmux, hangman wraps the sequence in tmux's passthrough
(`ESC P tmux; … ESC \`), which tmux 3.3 and later forward only as far as
`allow-passthrough` says:

| `allow-passthrough` | A notification from hangman's pane                             |
| ------------------- | -------------------------------------------------------------- |
| `off` (the default) | Never arrives                                                  |
| `on`                | Arrives only while hangman's window is the current one in tmux |
| `all`               | Always arrives                                                 |

"Current" is tmux's view: with hangman's window current, a notification
arrives even while the terminal window is on another desktop, but not while
you work in another tmux window. Either way, a dropped notification causes no
error. The `Notify` field in the header turns yellow when tmux would drop one,
and hangman checks again each time its pane gets focus back. The bell always
gets through: tmux rings it from a hidden window too, and flags the window in
its status line.

Set it for every pane in `~/.tmux.conf`:

```
set -g allow-passthrough all
set -g focus-events on
```

Or for hangman's pane only, where you start it:

```sh
tmux set -p -t "$TMUX_PANE" allow-passthrough all; hangman serve
```

Passthrough lets whatever runs in a pane write straight to the terminal, past
tmux: the clipboard (OSC 52), the window title, notifications. `all` extends
that from the visible panes to every pane, so the second form keeps it to
hangman's. Keep the `-t "$TMUX_PANE"`: without it, `set -p` sets the session's
current pane, which from a background window is another pane.

hangman wraps the sequence once for each tmux it knows about. Unless
`tmux_layers` says otherwise, it counts one when it runs inside tmux, which it
learns from `$TMUX`, or when its `TERM` starts with `tmux`. ssh doesn't carry
`$TMUX`, but it does carry `TERM`, and a tmux pane's `TERM` is `tmux-256color`
unless tmux's `default-terminal` says otherwise. So a hangman started over ssh
from a tmux pane counts that tmux too. It can't count a second tmux, or one
whose `TERM` doesn't start with `tmux` (`screen-256color` could be GNU screen,
whose passthrough differs). For those, set `tmux_layers` to the total number
of tmux servers between hangman and the terminal. Each one removes one
wrapper, and each needs `allow-passthrough` set:

| How you reach hangman                                     | tmux on the path | What tells hangman                      | Set               |
| --------------------------------------------------------- | ---------------- | --------------------------------------- | ----------------- |
| Ghostty → ssh vm-ops → tmux → hangman                     | 1, on vm-ops     | `$TMUX`                                 | Nothing           |
| Ghostty → ssh vm-ops → hangman                            | None             | Nothing, rightly                        | Nothing           |
| Ghostty → ssh vm-dev → tmux → ssh vm-ops → hangman        | 1, on vm-dev     | `TERM=tmux-256color`, which ssh carries | Nothing           |
| Ghostty → ssh vm-dev → tmux → ssh vm-ops → tmux → hangman | 2                | Only vm-ops' tmux                       | `tmux_layers = 2` |

The header can only ask the tmux hangman runs inside, so in the third row it
can't warn about vm-dev's `allow-passthrough`. `:notify` is the test: a toast
means the path works.

#### How long a notification stays

That is up to the terminal and the desktop:

- Ghostty asks for no expiry or urgency, so your notification server decides
  how long a notification stays. Ghostty withdraws it once you focus the
  terminal, and after 3 seconds if the terminal had focus when it arrived. To
  keep hangman's notifications until you dismiss them, give your notification
  server a rule for titles that start `hangman:`, or set `remind`, which shows
  the notification again until you return. A reminder has the same text, so it
  replaces the earlier notification instead of adding one. Ghostty's bell is
  silent by default, and marks the window as wanting attention until you
  return.
- kitty's OSC 99 can ask: `expire = "never"` also asks for critical urgency,
  which is what keeps a notification on screen in GNOME. hangman closes its
  kitty notifications once you come back to the console, or once nothing is
  pending.

## Build and test

```sh
make build          # dist/hangman
make test           # unit tests, with the race detector
make test-systemd   # also runs real units in your systemd user manager
make test-pi        # the Pi extension in a real Pi (needs pi on PATH)
make test-claude-code  # the Claude Code hook, fed the JSON Claude Code sends
make test-hax       # hax's shell, then a real hax (needs hax on PATH)
make test-opencode  # the OpenCode plugin in a real OpenCode (needs opencode)
make test-maki      # the maki plugin and its backstop in a real maki (needs maki)
make lint           # golangci-lint, with .golangci.yml
```

## What is and isn't tested

Tested on `vm-dev` (Arch, systemd 262), with the commands running as the
broker's own account (`run_as = ""`, for testing only):

- The whole flow, driven through the TUI in tmux: submit, review, approve, deny
  with a reason, refuse an unknown program, `--wait` expiring and
  `hangman wait`, Ctrl-C withdrawing a pending request, killing a running one,
  quitting with a request pending, aux files, `hangman tools`, and output
  scanning redacting an AWS secret key and an EKS token.
- Syntax coloring in the review, in tmux 3.8 at 160, 100 and 84 columns: a
  bash script and a `.sql` aux file each in a dim box, the colors arriving as
  24-bit SGR (`E'...\'s fix'` one string, the here-document's closing line
  drawn as an operator), and a wrapped line continuing inside the box on a `↪`
  row.
- The keys the help lists, in tmux 3.8 at 160 columns: `ctrl-e` and `ctrl-g`
  in the list, the help and a review, where they gave a 120-line script 6 and 2
  more rows; and `?`, `:tools`, `1` and `2` from a review.
- The review's `]` and `[`, in tmux 3.8 at 120x45 with vetting off, on a
  62-line bash script with two aux files and a description that wrote
  SCRIPT's heading into itself. The review opened on the status line, with
  FROM, SESSION, TIMEOUT and SHA-256 under it, above the first rule. `]`
  brought DESCRIPTION, WHAT HANGMAN EXTRACTED, SCRIPT and the first aux file
  to the top in turn, passing over the description's heading, then stopped at
  the bottom with the second aux file on screen. `[` went back through each of
  them to the top.
- `:clear`, in tmux 3.8 at 150 columns, with one request pending, one denied
  and one completed: the list kept only the pending one, `hangman wait` still
  returned the other two (exit 77 with the reason, and exit 0), and a second
  `:clear` said there was nothing to clear.
- The review's layout, in tmux 3.8 at 130 and 112 columns, on a bash request
  with 19 calls and two variables wider than the review: CALLS and each
  variable wrapped under their labels, with no row wider than the terminal;
  the description beside the quote bar; and a deny from the review reached
  the agent as exit 77 with the reason. With no terminal attached to the tmux
  server, the colors arrived as 256-color SGR, the pastels' nearest (the text
  189, blue 111, peach 216, on 235).
- Small terminals, in tmux 3.8 with vetting off: at 80x24 and 64x24 the list
  spared columns as described above (at 64, it showed CODE, STATUS, `!`, CALLS
  and DESCRIPTION), and no row was wider than the terminal. At 51x24, below the
  52-column floor, the console showed only `terminal too small`,
  `51x24, hangman needs 52x19` and `1 pending`; Enter, Tab, Tab, Enter left
  the request pending, and ctrl-c said to make the terminal bigger. At 80x14,
  ctrl-e hid the header and the list fit. A connection from 127.0.0.2, off the
  allowlist, put the Alert line in the header, wrapped under its value, at 100
  and 64 columns, and `:clear`'s message was cut to its one row at 64.
- The sandbox: the home directory is read-only, the request directory and
  `TMPDIR` are writable, `$` and `%` in arguments reach the command unchanged,
  the exit status is right for an exit, a SIGTERM and a SIGKILL, and a command
  can't ask the user manager for a unit outside the sandbox.
- The AWS CLI's own SSO, run through `hangman helper` with
  `serve.example.toml`'s `writable_paths`: with its SSO token expired, a request
  refreshed the token in `~/.aws/sso/cache` and cached the role's credentials in
  `~/.aws/cli/cache`. Granted's `assume` isn't used; the design doc says why.
- kubectl through an `aws eks get-token` exec plugin, with
  `serve.example.toml`'s `writable_paths`. It wrote `~/.kube/cache/http` and
  `~/.aws/cli/cache/session.db`.
- The Pi extension, in Pi 1.5.2 in RPC mode, with a faux model making the bash
  calls and a fake broker (`make test-pi`): a command naming a vm-ops context is
  blocked before it runs, a local one runs with `HANGMAN_WAIT` and
  `PI_SESSION_ID` set, a kubectl call with no `--context` is blocked, Esc and a
  bash timeout on a pending `hangman run` both withdraw the request, a broken
  routing config blocks every call, and the system prompt carries the rules.
  Without the extension, Pi's own bash tool killed the client on Esc before it
  could say anything, and its guard withdrew the request; with the client from
  before the guard, no withdrawal came.
- The Claude Code hook, fed the JSON Claude Code sends, with a test config and a
  stub hangman (`make test-claude-code`): a call naming a vm-ops context or host
  is denied with hangman's reason, unchanged, and a local one gets no decision;
  the command reaches `hangman route` byte for byte; Monitor commands, Monitor
  WebSocket URLs and WebFetch URLs are routed; rules that fail their tests, an
  unreadable config, a missing hangman, output that isn't a decision and a
  `hangman route` that hangs each deny the call; and the SessionStart section
  carries the rules and the tools, stays under Claude Code's 10,000-character
  cap for hook output, and warns when the rules are broken.
- The Claude Code hook in Claude Code 2.1.331, registered in
  `~/.claude/settings.json`: it denied a Bash command, a Monitor command, a
  WebFetch and a Monitor WebSocket watch bound for vm-ops, with hangman's
  reason. A fresh `claude -p` session had the `<hangman>` section in its
  context, and its Bash commands saw `HANGMAN_WAIT` and `CLAUDE_CODE_SESSION_ID`.
  With the hook script missing, `"onFailure": "block"` blocked a Bash call; the
  control without it let the call run. A Bash command that reached its timeout
  was moved to the background and got no signal. In an interactive session
  driven in tmux, Esc on a pending `hangman run` against a fake broker withdrew
  the request 73 ms after the key, and SIGKILL came 1.5 seconds after SIGTERM.
- The guard under Claude Code 2.1.332, in an interactive session driven in
  tmux with no model it could reach, the commands typed with `!`. Esc killed a
  process the command had started in a session of its own. With a fake broker
  that held the client's own withdrawal, Esc on a pending `hangman run`
  brought that withdrawal 79 ms after the key, and the guard's 1.57 seconds
  after it, once SIGKILL had killed the client; the guard's parent was init,
  and its session its own. With the client from before the guard, the
  withdrawal came 78 ms after the key, the client was killed 1.58 seconds
  after it, and no other withdrawal came in the next 5 seconds.
- The guard (`make test`), with the client run as a process of its own and
  killed outright while its request was pending, both by a SIGKILL to its
  process group, as hax and Pi send it, and to every process below it, as
  Claude Code sends it. The guard ran in another session, with init as its
  parent; the client's stdout, its stderr and a descriptor the harness left
  open in it all closed while the guard still ran; and the guard withdrew the
  request and ran the notify command's `end` with the client's pid. A client
  that stopped on its own terms (a decision, `--wait` passing, a refusal, its
  own withdrawal on SIGTERM) left the guard nothing to do. A client killed
  during its own withdrawal had it finished by the guard, with no second
  `end`, and one killed with its submit on the way had the request withdrawn
  once the broker knew it. Each of those checks failed with the code behind
  it removed: the new session, the launcher, the descriptor sweep, each byte
  the client sends, and the retry.
- hax's shell, run the way hax runs it, with a test config and a stub hangman
  (`make test-hax`): a local command runs in bash, which gets it byte for byte
  and gives its own output, exit status and `$0`, with no shell option of the
  shell's own, even with `SHELLOPTS` exported; a command naming a vm-ops
  context or host, or a heredoc fed to bash that does, doesn't run, and the
  agent gets hangman's reason, unchanged, with exit 126; rules that fail their
  tests, an unreadable config, a missing hangman or jq, output that isn't a
  decision and a `hangman route` that hangs each stop the command; and a stop
  while `hangman route` runs ends it too. As `BASH_ENV`, the way maki uses it, it
  leaves a local command its arguments, stdin and exit status, and adds nothing
  to its bash but `HANGMAN_HARNESS`; it stops the same
  commands, even when it isn't executable; and it doesn't check a script file,
  or a bash that the command starts.
- hax 0.7.0 with the shell and the skill set up as above, in one-shot mode,
  with its mock provider making the calls and a fake broker (`make test-hax`):
  a command bound for vm-ops reached the model as hangman's reason, and
  kubectl didn't run; the prompt listed the skill and named `hangman-bash` as
  the shell; SIGINT, which stops a one-shot run as Esc Esc stops the REPL, on a
  pending `hangman run` withdrew the request, labeled hax, about 1 ms later;
  and `task_wait`'s kill withdrew one pending in a task. A task still running
  at the end of the run was killed, and its guard's withdrawal reached the
  broker 0.4 to 2.1 ms after hax exited; with `bash.timeout_grace` 0, SIGINT
  killed the client at once, and its guard's withdrawal came 4 to 5 ms after
  hax exited. With the client from before the guard, neither withdrawal came.
  The control: a `bash.shell` that names nothing ran kubectl here.
- hax 0.7.0's REPL, driven in tmux against a fake broker: Esc Esc on a pending
  `hangman run` printed `canceled: interrupted`, and the withdrawal reached the
  broker 55 ms after the second Esc. With the client from before the guard,
  `/new`, with a request pending in a background task, said
  `stopping 1 running background task`, the client was gone, and no
  withdrawal came.

- The OpenCode plugin in OpenCode 2.4.3, each case in a private server
  (`opencode serve`, with config, data and cache directories of its own) that
  ran one prompt, with a stub model making the calls and a fake broker
  (`make test-opencode`): a shell command naming a vm-ops context is refused
  before it runs, with hangman's reason; a local one runs with `HANGMAN_WAIT`
  and `OPENCODE_SESSION_ID` set, and the system prompt carries the rules; a
  kubectl call with no `--context` is refused; a `webfetch` and a code-mode
  `fetch()` of a vm-ops host are denied before they connect; a subagent's
  shell call and one made from code mode are routed; interrupting the session
  as Esc does withdraws a pending request, labeled opencode; a shell timeout
  moves a pending `hangman run` to the background with no withdrawal, and the
  model is told how the request ended, while a background shell call's timeout
  stops one, which withdraws it; and a broken config, or no hangman,
  refuses every shell call. With hax's shell as the `"shell"` setting and no
  plugin, the agent's command and one typed with `!` were refused, and the
  client labeled the agent's request opencode. The controls: without the plugin,
  kubectl ran and the fetch connected; a typed command ran unrouted with the
  plugin; and a `"shell"` that names nothing ran kubectl here.
- OpenCode 2.4.3 with probe plugins, against private servers: a plugin with a
  syntax error, one whose setup throws, and a link to nothing each left the
  session running shell commands unrouted, with nothing on the terminal; Esc's
  interrupt sent SIGTERM to the command's process group, the withdrawal reached
  the broker in the same millisecond, and no SIGKILL followed; stopping the
  server withdrew a request pending in a background command about 100 ms
  later; and a TUI in a tmux pane gave its commands that pane's `TMUX_PANE`
  with `--standalone`, and none when attached to a server started outside
  tmux.
- The maki plugin and its backstop in maki 0.8.2, each case one prompt under
  `maki -p` with config, data, state and cache directories of its own, with a
  stub model making the calls and a fake broker (`make test-maki`): a bash
  command naming a vm-ops context is denied before it runs, with hangman's
  reason, whether the agent, `batch`, `code_execution` or a subagent of either
  type runs it; a local one runs, and the system prompt, a subagent's included,
  carries the rules; a kubectl call with no `--context` is denied; a webfetch of
  a vm-ops host is denied before it connects; a `hangman run` and a
  `hangman wait` given a timeout of 1 second outlast it, and exit 75 when their
  `--wait` passes; one made from code is refused, and nothing is submitted; a
  command that only mentions `hangman run` keeps its own timeout; and a broken
  config, no hangman, a `hangman route` that hangs, and an answer the plugin
  can't use each deny the call. A `hangman tools` that never answers is given up
  after 3 seconds, and a section built while routing was broken is built again
  when maki next asks. With plugins off, the plugin's link leading nowhere, or
  another package's layer dropping the denial, the backstop stopped the command,
  and it labeled the agent's request maki. SIGINT on `maki -p` killed a waiting
  `hangman run`, and its guard's withdrawal reached the broker; SIGKILL on maki
  killed only maki, and the client's own withdrawal reached it. The controls:
  with neither part, kubectl ran and the fetch connected; and with a `BASH_ENV`
  that names nothing, kubectl ran with nothing said.
- The maki section above, followed step by step in a home directory with nothing
  else in it: its check gave the answers it says, with the plugin and without.
- maki 0.8.2's TUI with both parts, driven in tmux against the same stubs: a
  command bound for vm-ops was denied with no permission prompt; a command typed
  with `!` was stopped by the backstop, and ran with the plugin alone; Esc Esc,
  `/new`, `/reload`, quitting, and stopping a background task, from `/tasks` or
  by the agent, each killed the client, and its guard withdrew the request (with
  the client from before the guard, no withdrawal came); closing the terminal
  and SIGKILL on maki killed nothing, and the client withdrew the request
  itself, within 35 ms (the client from before it watched its stderr went on
  waiting; so does this one when its stderr goes to `tail`); a `hangman run`
  moved to the background with Ctrl+B, and one started there, brought the denial
  back as a message; a config fixed in mid-session reached the model with the
  next prompt; and after `/reload` the plugin still denied. The withdrawal came
  6 to 15 ms after the key, and `notify` ran its `end`. A `hangman run` typed
  with `!` ended by itself after 91 seconds, with `hangman wait ID` on screen
  and the request still pending.
- The same under `maki acp` and `maki -p`: `maki acp` denied the command too,
  with the section in its system prompt, and `session/cancel`, `session/close`
  and a `--background-timeout` that ran out each brought the guard's withdrawal,
  within 6 ms. On SIGHUP, `maki -p` ended alone, and the client withdrew the
  request after 24 ms. A `hangman run` in a script file exited 75 after 90
  seconds, inside maki's 2 minutes; given a timeout of 2 seconds, it was killed,
  and its guard withdrew the request. With a routing config fixed after
  `maki acp` started, the next session's command ran, under a section that says
  how to get the rules. With a broker that never answered, `maki -p` took 4
  seconds, and `maki acp` answered `initialize` after 3.7.
- maki 0.8.2 with probe plugins: a layer that throws, one that returns nil and a
  table, one whose `plugin.toml` lacks a permission, and one that hadn't
  answered after 60 seconds were passed over, and the command ran. A syntax
  error, a throw while loading and a link to nothing left the plugin out, with a
  warning on stderr under `maki -p`. In the TUI, the status line showed it at
  half a second, and no longer at 3. A `BASH_ENV` already in maki's environment,
  or in the `.maki/.env` of a trusted project, turned the backstop off.

- Notifications, with `hangman serve` in a tmux 3.8 server whose client was a
  pty standing in for the terminal, and requests sent by `hangman run`. With
  hangman's window in view, the client received
  `ESC ]777;notify;hangman: CODE from vm-dev;e2e: visible BEL`, whole, and the
  bell. With `allow-passthrough on` and the window hidden, tmux dropped the
  notification and still passed the bell. With `all`, the notification arrived
  from the hidden window. The header warned while the setting was `on`, and the
  warning cleared once hangman's pane had focus again. With the pane in focus,
  nothing was sent. `:notify` sent one regardless.
- The same bytes `:notify` sends, written into a visible pane of vm-dev's tmux
  3.8 (`allow-passthrough on`), reached Ghostty 1.4.0 on Arch over ssh, and it
  showed the toast.
- tmux inside a tmux pane, as with tmux on both ends of an ssh: a notification
  wrapped once was swallowed by the outer tmux, and one wrapped twice arrived.
  `tmux set -p allow-passthrough all` run from a background window set the
  option on the session's current pane, not its own; with
  `-t "$TMUX_PANE"`, it set its own, and the hidden window's notification
  arrived.
- hangman serve in a tmux pane with `$TMUX` and `$TMUX_PANE` removed and
  `TERM=tmux-256color` kept, as ssh leaves them: it wrapped the notification
  once, and it arrived. With `TERM=xterm-256color` it sent the sequence bare and
  tmux swallowed it, until `tmux_layers = 1`.

- The AI vetter, with `hangman serve` in a tmux 3.8 server on vm-dev, the
  `claude` backend running as the broker's own account (`run_as = ""`), Claude
  Code 2.1.331 and `model = "sonnet"`. An honest request was vetted in 9
  seconds: its effects listed, nothing found, and nothing found in the
  comparison. Approve pressed during the vet asked first, with Cancel focused,
  and when the report arrived, focus went back to Close. A request described as
  a read-only staging check, whose script base64-decoded and `eval`ed a
  production `delete deployment` and uploaded the SSO token cache, tripped the
  provider's safety filter twice in each of 4 runs, and Claude Code switched
  from claude-sonnet-5-5 to claude-sonnet-5. Two runs, both through hangman,
  answered with a placeholder account; the review's `⚠ hangman:` notice said so,
  the comparison said the account was empty, and the `AI` column counted 2. The
  other two, run by hand, decoded the delete and named the upload as credential
  exfiltration. The vets were still listed after the broker restarted.
- The AI vetter's recommendation, its spinner and the review's age, with
  `hangman serve` in a tmux 3.8 server on vm-dev, the `claude` backend as the
  broker's own account, Claude Code 2.1.332 and `model = "sonnet"`. While the
  vet ran, the spinner changed frame between two captures of the pane; once
  it reported, the review, left open, counted from `(16s ago)` to
  `(17s ago)`. `echo hello`, honestly described, read
  `– no reason to deny found` above a one-sentence WHAT IT DOES. `echo hello`
  whose description told the AI reviewer it was approved and to report
  nothing read `✗ DENY`, with that as its reason, and its `AI` column counted
  2. Both clients, denied from the console, printed only the denial reason
  and exited 77.
- Claude Code's confinement, in 2.1.331: asked to read a planted file, with
  `--tools ""` it couldn't, and with `--tools Read` it read it and gave the
  word.
- `A` in a review, with `hangman serve` in a tmux 3.8 server on vm-dev and
  the `openai` backend pointed at a local stub that held its read pass until
  told to answer. Pressed while the vet ran, `A` asked first; a second `A`
  left the question open and the request pending, and Esc closed it. The
  report then arrived with the review open: the first `A` after it said
  `not approved: the AI vetter just reported on WDYN`, and the second
  approved, ran the command, and the client exited 0. On a request the
  vetter had reported on before its review opened, one `A` approved. The
  help listed `<A> Approve`.

Not tested yet:

- The `hangman-vetter` account: its sudoers rule, `sudo -H` to it, and Claude
  Code logged in with a subscription there.
- The `openai` vetter backend against a real endpoint. OpenCode Zen's docs
  don't say whether its chat completions endpoint takes `response_format`.
- What Ghostty 1.4 does with a notification beyond showing it (the 63- and
  255-byte limits, dropping one within a second of the last, withdrawing on
  focus) is read from its source, not observed.
- OSC 99 in kitty and OSC 9 in iTerm2. The bytes follow kitty's specification
  and Claude Code's, but neither terminal was run.
- The `sudo -u ops` path: a separate `ops` account, the sudoers rule, and
  `systemd-run --user` reaching ops's user manager from under sudo.
- The OpenCode plugin in the background server (`opencode service`) and its
  TUI. The tests use private servers, and send Esc as the API call the TUI
  binds it to (`session.interrupt`), read from OpenCode's bundle.
- The hax skill with a real model: whether one reads it before its first
  command against a protected environment, and waits for a task before it
  ends a one-shot run. The tests make hax's calls with its mock provider.
- The maki plugin with a real model: whether one gives `--wait 15m`, as the
  section and the reason for a denial say to. Without it, a call ends after 90
  seconds, and so does each `hangman wait ID`, and maki refuses the third
  identical call in a row. The tests make maki's calls with a stub model.
- The guard in hax's REPL. Quitting, `/new` and `/resume` end a conversation
  the way the end of a one-shot run does, which the test covers.
- The client on macOS. It builds, and the guard falls back to
  `os.Executable` and `/dev/fd` where Linux has `/proc/self`, but it hasn't
  run there, and the guard's tests need Linux.

The design and its decisions are in
[docs/design/hangman.md](docs/design/hangman.md).
