# Design: hangman

**Status:** Alpha, built 2026-11-20 from the v1 spec. AI vetting was added on
2026-11-24 (see *AI vetting*). Access leases, Tailscale identity and an MCP
adapter are post-v1 and not built.
**Code:** `cmd/hangman`, `internal/`, `integrations/pi/`, `integrations/claude-code/`, `integrations/hax/`, `integrations/opencode/`, `integrations/maki/`

## Purpose

Agents run in `vm-dev`, which has no credentials for protected environments.
hangman lets an agent ask for a command to be run in `vm-ops`, where an
operator reviews it and approves or denies it. The VM and credential boundary
is the protection; review is the control.

## Components

| Package    | Runs in                  | Does                                                                                                     |
| ---------- | ------------------------ | -------------------------------------------------------------------------------------------------------- |
| `client`   | vm-dev                   | `hangman run/wait/cancel/tools`: builds the request, submits it, long-polls, maps outcomes to exit codes, runs the notify command, starts the guard (`hangman guard`); `hangman route` |
| `route`    | vm-dev                   | The routing rules from `client.toml`, and the decision: local, hangman or blocked                        |
| `protocol` | both                     | The wire types, UUIDv7 ids, and every check that needs no configuration                                  |
| `broker`   | vm-ops, operator account | The state machine, TTLs, approve/deny/kill, the exec preflight, the HTTP API and allowlist               |
| `tui`      | vm-ops, operator account | The list, the review, the deny prompt, the tool manifest view                                            |
| `notify`   | vm-ops, operator account | Desktop notifications through the terminal: OSC 777, 9 or 99, wrapped for tmux, and when to send one     |
| `analyze`  | vm-ops, operator account | CALLS, profiles, contexts, variables and flags, from bash (`mvdan.cc/sh`) and python (`ast`); in vm-dev, also what routing reads |
| `escape`   | vm-ops, operator account | Untrusted text made safe to show: control, bidi, invisible and look-alike characters become markers      |
| `highlight` | vm-ops, operator account | Syntax colors for the review's scripts: bash from `mvdan.cc/sh`'s tree, SQL by psql's rules, python by its tokenizer's |
| `scan`     | vm-ops, operator account | Output scanning: gitleaks' rules plus AWS secret keys, session tokens, SSO cache fields, EKS tokens      |
| `store`    | vm-ops, operator account | The SQLite audit log (`modernc.org/sqlite`)                                                              |
| `vet`      | vm-ops, operator account; Claude Code as `hangman-vetter` | The AI vetter: the read and compare passes, comment removal, answer validation, the `openai` and `claude` backends |
| `manifest` | vm-ops                   | The tool manifest: probes, text rendering, lookups                                                       |
| `sandbox`  | vm-ops, as `ops`         | The helper (`hangman helper`) and the in-unit shim (`hangman shim`)                                      |

One binary serves every role: the client and its guard, `hangman serve`, the
helper and the shim. `integrations/pi/hangman.ts` is a Pi extension that uses
`hangman route`, `integrations/claude-code/hangman-hook.sh` is a Claude Code
hook that does, so does `integrations/hax/hangman-bash`, the shell hax runs bash
commands in, so does `integrations/opencode/server.ts`, an OpenCode plugin, and
so does `integrations/maki`, a maki plugin.

## Routing

`hangman route` decides whether a command an agent wants to run in vm-dev has
to go through hangman. A harness asks it before each bash command and blocks a
command bound for vm-ops, with a reason written for the agent. The rules are
the `[route]` section of vm-dev's `client.toml`, not code: the binary names no
environment. They live in vm-dev because the decision runs before every bash
command, so it must answer from a local file, and a broker that is down must
not stop `git status`; and because only vm-dev knows what it can reach itself.
Routing is a convenience, not a boundary: vm-dev holding no credentials is the
boundary.

The analyzer reads a command for routing in a mode of its own
(`Analyzer.Routing`): it records every program run with its arguments, and the
hosts given to network clients, and it skips a `hangman` call's arguments,
which are bound for vm-ops. It does record a call of `hangman run` or
`hangman wait`, which waits for the operator (`waits` in `--json`): a harness
that stops a command at a timeout gives that one longer. Each kube context, AWS
profile and host the command names is checked against the rules that list that
kind, and each program run against the rules that name that program, in order;
the first match decides, and a command goes through hangman if anything in it
does.

| Found while building                                                                                                                                        | So                                                                                                                        |
| ----------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------- |
| The analyzer reported context `prod` for `hangman run -- kubectl --context prod ...`, and a wrapper (`timeout 600 hangman run ...`) read its command's options | Routing skips a `hangman` call, and a wrapper's targets come from its own options only                                    |
| On a throwaway kubeconfig, `kubectl config set current-context prod` switched the default to `prod`, and the analyzer saw no context in it                    | That form is read now; and `[route.require]` blocks a kubectl, helm or aws call that names no target, whatever the default |
| `cargo build --profile release` names profile `release`: `--profile` and `--context` are read from every program                                             | Rules name specific patterns, never a catch-all                                                                            |
| A guard that matched anywhere in a command denied commit messages that only mentioned a blocked command                                                      | Hosts are read only from curl, wget and other HTTP clients, not from every argument                                        |
| `pulumi up --stack production` and `terraform -chdir=terraform/production apply` name their environment in an argument                                      | A `program` rule matches a program's arguments, written as one line, so position counts                                   |
| A `[route.require]` header after `[[route]]` attaches to the last rule in TOML                                                                               | Rules are `[[route.rule]]`                                                                                                 |
| A misspelled key decoded to nothing, which routes nothing and looks like working                                                                             | Unknown settings are an error; `hangman route` exits 64, and every integration blocks every call                          |
| `bash <<'EOF'` ran a script the analyzer never parsed                                                                                                        | A heredoc or here-string a shell or python reads as its script is parsed, in the review too                                |
| A heredoc reached the analyzer unquoted like a word: in `python3 - <<'EOF'`, a `\n` arrived as `n`                                                           | Read as bash gives it: as is after a quoted delimiter, else `\\`, `\$`, `` \` `` and newline unquote; `<<-` drops tabs     |
| `bash -lc '...'` and `bash -euo pipefail <<'EOF'` ran unrouted: only an argument that was `-c`, or `-o`, counted, never one letter of a cluster              | Each interpreter's options are read as it reads them, checked against the real ones: `-rcfile` is one option in bash, and `-oc errexit CODE` runs in bash and dash, not in zsh (`internal/analyze/options.go`) |
| With its options read that way, `bash ./with-env.sh bash -c '...'` ran unrouted: what follows a script file is the script's own, but the script may run it    | The first program among a script's arguments that is given code is followed. A script's own `-c` still isn't code: `bash ./build.sh -c release.env` |
| `script FILE -- CMD ARG...` joins the words with spaces and hands them to a shell: `script -q f -- echo a 'b;echo c' d` ran two commands (util-linux 2.42)    | They are read as shell code. When that doesn't parse, a target among the words still counts |
| rtk's `proxy` (`bypass` in newer ones), `run`, `err`, `test` and `summary` run the command after them, and take one given as a single argument for shell code (from rtk's source, at a73d9bb) | That command is read, where `rtk kubectl ...` names it directly |
| `find -exec find -exec ...`, 110 KB of it, took the analysis 3.5 s, and four times that at twice the size: each level reads every argument below it           | Commands that run commands are followed four levels deep, like nested strings |

The Pi extension's choices answer what Pi 1.5.2 does:

| Measured (Pi 1.5.2)                                                                                                                                                                                                    | So                                                                                                                                                                                                                                                                         |
| ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| The bash tool has no default timeout                                                                                                                                                                                   | Bash commands get `HANGMAN_WAIT=15m`, the default `pending_ttl`, instead of `--wait`'s 90s                                                                                                                                                                                 |
| On Esc or a bash timeout, the bash tool sends SIGKILL to the command's process group. In RPC mode, with a faux model and a fake broker, the broker saw the submit and the long-poll, and no withdrawal from the client | A command that calls hangman gets SIGTERM, then SIGKILL after 11s (the client's own withdrawal deadline is 10s). The same test then sees the withdrawal, and what it says reaches the model. For a command it stops with SIGKILL, the client's guard withdraws the request |
| A blocked tool call's reason reaches the model as the tool's error, unchanged                                                                                                                                          | The reason is written for the agent, with the `hangman run` forms and the rule's note                                                                                                                                                                                      |
| `pi.getSettings()` throws while the extension loads                                                                                                                                                                    | The shell path is read at `session_start`                                                                                                                                                                                                                                  |
| The bash tool exports `PI_SESSION_ID`; `!` commands don't get it                                                                                                                                                       | The client labels the request with it, as harness `pi`                                                                                                                                                                                                                     |

The Claude Code hook's choices answer what Claude Code 2.1.331 does:

| Measured (Claude Code 2.1.331)                                                                                                                                                                                                         | So                                                                                                         |
| -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------- |
| A Bash command that reaches its timeout is moved to the background, with no signal, and Claude is told when it finishes                                                                                                                | Bash commands get `HANGMAN_WAIT=15m` from the settings' `env`, as under Pi                                 |
| Esc, and stopping a background task, send SIGTERM to the command and every process it started, and SIGKILL 1.5s later. Driven in tmux against a fake broker, Esc on a pending `hangman run` brought the withdrawal 73 ms after the key | No gentler stop is needed: the client withdraws on SIGTERM                                                 |
| In 2.1.332, Esc on a `!` command killed a process the command had started in a session of its own: it signals every process it finds below the command by parent pid, in any session                                                   | The client's guard starts through a launcher that exits at once, so it is never below the command          |
| A PreToolUse hook that can't start lets the call through. With the script missing, `"onFailure": "block"` blocked the call, and the control without it ran the command                                                                 | The hook is registered with `onFailure: block`, and denies by itself whenever `hangman route` can't decide |
| With the matcher `Bash\|Monitor\|WebFetch`, the hook gets Monitor and WebFetch calls with their own input; a Monitor WebSocket watch and a WebFetch fetch from vm-dev                                                                  | Their URL is routed as `curl URL`                                                                          |
| A deny's reason reaches the model as the tool's error, after `PreToolUse:Bash hook error:`                                                                                                                                             | The reason is hangman's, unchanged                                                                         |
| Bash commands get `CLAUDE_CODE_SESSION_ID`, and the settings' `env`                                                                                                                                                                    | The client labels the request with it, as harness `claude-code`                                            |

Two more come from Claude Code's hooks reference: a `Bash` matcher also runs
for Monitor commands, but not for a WebSocket watch, and hook output over
10,000 characters is replaced by a file path and a 2,000-character preview.
So the SessionStart section leaves out `hangman tools` when it would pass
9,000 characters.

The hax shell's choices answer what hax 0.7.0 does:

| Measured (hax 0.7.0)                                                                                                                                                                                                                                                                                                         | So                                                                                                                                                                                                                                                             |
| ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| hax has no hook for a tool call. It runs every bash command as `SHELL -c COMMAND`, with the shell from `bash.shell`, in a session of its own, stdin on `/dev/null`, stdout and stderr on one pipe. With `bash.shell` set in `config.json`, the mock provider's commands ran through it                                       | The integration is a shell: `hangman-bash` asks `hangman route`, then execs bash with the command, or doesn't run it                                                                                                                                           |
| A command's output and exit status reach the model as the tool result, the status as `[exit N]`                                                                                                                                                                                                                              | A command that isn't run prints hangman's reason, unchanged, and exits 126                                                                                                                                                                                     |
| A `bash.shell` that names nothing executable gets one warning on stderr, and hax runs its own bash: the test's kubectl ran, and the prompt's Environment section named `/usr/bin/bash` as the shell. A `~` in `bash.shell` is taken literally, with the same result                                                          | The shell can't close this. `make install` puts it outside the checkout, so a checkout on another commit can't turn routing off; the README says to name it by its full path, and the skill has the agent warn when the shell named there isn't `hangman-bash` |
| A command that reaches `bash.timeout` (120s) is moved to the background as a task, and the model is told when it finishes                                                                                                                                                                                                    | Commands get `HANGMAN_WAIT=15m` from the shell, as under Claude Code                                                                                                                                                                                           |
| Esc Esc (SIGINT or SIGTERM in one-shot mode), `task_wait`'s kill and `/tasks kill` send SIGTERM to the command's process group, and SIGKILL `bash.timeout_grace` (2s) later. Against a fake broker, the withdrawal came about 1 ms after SIGINT in one-shot mode, and 55 ms after the second Esc in the REPL, driven in tmux | No gentler stop is needed: the client withdraws on SIGTERM. With `bash.timeout_grace` 0, SIGKILL comes at once, and the client's guard withdraws it                                                                                                            |
| Leaving a conversation (the end of a one-shot run, quitting, `/new`, `/resume`) sends SIGKILL to every task still running, with no SIGTERM. A request pending in one got no withdrawal, in one-shot mode and after `/new` in the REPL                                                                                        | The client's guard withdraws it, 0.4 to 2.1 ms after hax exited in one-shot mode; the test that pinned the gap checks the withdrawal now                                                                                                                       |
| With `SHELLOPTS` exported, a `set -u` in a shell that then execs bash reached the command's bash (bash 5.3)                                                                                                                                                                                                                  | `hangman-bash` sets no shell options, and execs bash named `bash`, so `$0` reads as it does under hax's own bash                                                                                                                                               |
| The bash tool exports `AI_AGENT=hax`, and no session id                                                                                                                                                                                                                                                                      | The shell sets `HANGMAN_HARNESS=hax`                                                                                                                                                                                                                           |
| A preset replaces `system_prompt_append`. A skill's description is in every session's prompt, and the model reads its `SKILL.md` when a task matches; `--bare` and `no_skills` leave skills out                                                                                                                              | The agent's guidance is a skill. It can't carry the live rules, so it has the agent run `hangman route --rules` and `hangman tools`                                                                                                                            |

The OpenCode plugin's choices answer what OpenCode 2.4.3 does, measured with
probe plugins, and with the plugin itself, against private servers and a stub
model:

| Measured (OpenCode 2.4.3)                                                                                                                                                                                                                                                                                                                                                                                   | So                                                                                                                                                                                                                |
| ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| A plugin written to the V2 API (`export default { id, setup }`) loads from a directory in `~/.config/opencode/plugins/`, a link included, when the server starts. One that fails to load, by a syntax error, a throw in `setup` or a link to nothing, is skipped: shell commands ran unrouted, `opencode run` printed nothing, and the log had a WARN, or nothing for the link                              | The README sets up hax's shell as a backstop, and says how to check                                                                                                                                               |
| A throw in `execute.before` fails the tool call before it runs: the model gets `{"error":{"type":"unknown","message":...}}`, the message unchanged, and the session goes on                                                                                                                                                                                                                                 | The plugin throws hangman's reason                                                                                                                                                                                |
| `execute.before` sees a subagent's shell calls, in the subagent's own session, and code mode's `tools.shell()` calls (`OPENCODE_FLAGS=full_codemode`), as `shell` calls                                                                                                                                                                                                                                     | Routing there covers both; the tests pin each                                                                                                                                                                     |
| The `webfetch` tool and code mode's `fetch()` ask the permission hook for action `webfetch`, with the URL as the one resource. Setting `effect` to `deny`, with a `message`, refuses the fetch: the model gets `permission.rejected` with the message, and in code mode the fetch throws it. Without a deny, a fetch of `localhost` connected                                                               | The URL is routed as `curl URL`                                                                                                                                                                                   |
| A shell call that reaches its timeout (120 s by default) moves to the background, with no signal. The model gets a `<background-result>` when it ends, and `opencode run` waits for it. A call made with `background: true` has no timeout unless it is given one, and then it is stopped: a pending `hangman run` with a 3 s timeout was withdrawn at 3 s, and one with none was still pending after 150 s | Commands get `HANGMAN_WAIT=15m` in `create.before`, and the section tells the agent to give a background `hangman run` no timeout                                                                                 |
| Esc, which the TUI binds to `session.interrupt` (`POST /api/session/{id}/interrupt`), sent SIGTERM to the command's process group 13 ms after the call, and no SIGKILL: a process that ignored SIGTERM was alive 4 s later. Against a fake broker, the withdrawal came in the same millisecond as the signal. Stopping the server withdrew a request pending in a background command about 100 ms later     | No gentler stop is needed                                                                                                                                                                                         |
| The shell tool's commands get `OPENCODE_SESSION_ID`, set after `create.before` runs, and `OPENCODE_TERMINAL=1`. A command typed with `!` (`POST /api/session/{id}/shell`) goes through `create.before` and the `"shell"` setting, but not `execute.before`, and gets `OPENCODE_TERMINAL=1` and no session id                                                                                                | The client labels the request with the session id, as harness `opencode`, and hax's shell leaves the label to it under `OPENCODE_TERMINAL`. The plugin routes the agent's calls only, as under Claude Code and Pi |
| With `"shell"` naming hax's shell, every command runs as `hangman-bash -c COMMAND`, and the shell tool's description reads `using hangman-bash`. A `"shell"` that names nothing falls back to bash, with nothing in the log, and the description reads `using bash`                                                                                                                                         | The backstop is the installed copy of the shell                                                                                                                                                                   |
| The `context` hook runs before every model call of every session, a subagent's included, with the `sessionID`, and what it pushes to `system` ends the system prompt. TUIs share one background server unless started with `--standalone` (OpenCode's help)                                                                                                                                                 | The section is built once per session, and again at each call while routing is broken. `hangman route --test` runs before every decision, so a fixed config needs no restart                                      |
| Commands run in the server's environment. A TUI in tmux, attached to a server started outside tmux, gave them no `TMUX_PANE`; a `--standalone` TUI's server did                                                                                                                                                                                                                                             | A `notify` command can't tell which pane an OpenCode request came from                                                                                                                                            |

The maki plugin's choices answer what maki 0.8.2 does, measured with probe
plugins, and with the plugin and its backstop, against a stub model and a fake
broker, under `maki -p` and in the TUI:

| Measured (maki 0.8.2)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              | So                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| A package, a directory with a `plugin.toml` and Lua under `plugin/`, loads from `~/.local/share/maki/site/pack/*/start/`, a link included. One that fails to load is skipped: with a syntax error, a throw while loading, a missing or invalid `plugin.toml`, a `min_maki_version` newer than maki, or a link to nothing, kubectl ran unrouted. `maki -p` warned once on stderr. The TUI's status line had the warning at half a second, and no longer at 3. `--no-plugins` says nothing                                                                                                           | hax's shell is the backstop. `plugin.toml` sets no `min_maki_version`                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| A layer on a tool's input (`maki.api.set_slot("tool.bash.input", ...)`) that returns nil and a string denies the call: the string reaches the model as the tool's result, unchanged, and no permission prompt comes first. It sees a subagent's calls, and those made by `batch` and `code_execution`                                                                                                                                                                                                                                                                                              | The plugin returns hangman's reason, and routing there covers them all; the tests pin each                                                                                                                                                                                                                                                                                                                                                                                                                              |
| A layer that throws, one that returns nil and a table, and one whose `plugin.toml` lacks a permission are passed over, and the call runs. The TUI's status line warned about the missing permission, and nothing on screen told of the other two                                                                                                                                                                                                                                                                                                                                                   | The plugin catches every error, and denies with a string whatever happens. The tests fail without the `net` or `session_read` permission                                                                                                                                                                                                                                                                                                                                                                                |
| Layers on `tool.*.input` run outside every tool's own, whatever the load order, and one that returns nothing drops what they answered. With such a layer in another package, a denied command and a denied fetch went ahead                                                                                                                                                                                                                                                                                                                                                                        | Not covered: the plugin can't see it. The backstop still stops the command, and the README says that nothing stops the fetch; a test pins both                                                                                                                                                                                                                                                                                                                                                                          |
| A layer has 60 s to answer a call the model makes, whatever the call's own timeout. One that hadn't by then was passed over, and kubectl ran at 60.2 s. For a call from `code_execution` it has the script's timeout (30 s by default), and then the call ends with `timeout exceeded` and nothing runs                                                                                                                                                                                                                                                                                            | Each hangman call gets 10 s, and all of them together three quarters of the time the layer has, so the answer is always a denial that says why                                                                                                                                                                                                                                                                                                                                                                          |
| A webfetch layer gets the URL before anything connects. Without a denial, a fetch of `localhost` connected                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         | The URL is routed as `curl URL`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| A bash call that reaches its timeout (120 s by default) is stopped. An input layer can raise the timeout, and there is no cap. A call made with `background: true` has none. A command typed with `!`, which no layer sees, is killed at 300 s, and its output is dropped                                                                                                                                                                                                                                                                                                                          | A call of `hangman run` or `hangman wait` gets a day (`waits` in the decision, so a command that only mentions one keeps its own), and the client stops by itself when its `--wait` passes. The section has the agent give `--wait 15m`, and the plugin puts it in the commands that hangman's reason gives. `HANGMAN_WAIT=15m` would reach the calls no layer raises too, typed with `!` or in a script file, and maki would kill those first: nothing sets it, so they end after 90 s with the request's ID on screen |
| maki refuses the third identical tool call in a row, as a loop. An agent that ran just what hangman's messages said was cut off 4.5 minutes after its submit: `hangman run` and two `hangman wait ID` had each ended after 90 s                                                                                                                                                                                                                                                                                                                                                                    | Exit 75 repeats a `--wait` that was longer than the default, so the agent waits as long again                                                                                                                                                                                                                                                                                                                                                                                                                           |
| A call from `code_execution` has the script's timeout, 30 s by default, or a longer one that the code gives the call. One that a layer gives it changes nothing                                                                                                                                                                                                                                                                                                                                                                                                                                    | A `hangman run` from code is refused, and the agent is told to call the bash tool directly                                                                                                                                                                                                                                                                                                                                                                                                                              |
| maki stops a command with SIGKILL alone: on Esc Esc, `/new`, `/reload` and quitting, when a background task is stopped from `/tasks` or by the model's `task_stop`, at a timeout, on SIGINT under `maki -p` and when its `--background-timeout` runs out, and on ACP's `session/cancel` and `session/close`. Against a fake broker, each killed a waiting client, which withdrew nothing itself                                                                                                                                                                                                    | The client's guard withdraws the request, and runs `notify`'s `end`; a test checks it                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| When its terminal closes, when it is killed, and when `maki -p` ends on SIGHUP, maki stops nothing: a waiting client lived on, and its request stayed pending, shown as if somebody waited for it                                                                                                                                                                                                                                                                                                                                                                                                  | The client watches its stderr, and withdraws the request itself once nobody can read it; a test kills maki and checks it                                                                                                                                                                                                                                                                                                                                                                                                |
| With `rtk` on its `PATH`, maki rewrites the agent's commands to go through it, unless `agent.rtk` is off, and it does so after the input layers: the backstop got `rtk kubectl get pods`                                                                                                                                                                                                                                                                                                                                                                                                           | hangman reads the program behind `rtk`, as it does behind `sudo`; a test has the backstop block one                                                                                                                                                                                                                                                                                                                                                                                                                     |
| maki runs every command as `bash -c COMMAND`, one typed with `!` too, which no layer sees. Its environment takes what `~/.config/maki/.env` sets, unless the variable is set already, or the `.maki/.env` of a trusted project sets it                                                                                                                                                                                                                                                                                                                                                             | `.env` names hax's shell in `BASH_ENV`, so the backstop routes `!` commands as well                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| bash 5.3 sources the file `BASH_ENV` names before it runs a `-c` command, with `$0` and the arguments set and the command in `BASH_EXECUTION_STRING`. For a script file there is no such string, and `sh -c` sources nothing. A file that doesn't exist is ignored without a word; for one it can't read, or a directory, bash says so and runs the command. It ignores `BASH_ENV` in POSIX mode (`POSIXLY_CORRECT`, `POSIX_PEDANTIC`, or `posix` in `SHELLOPTS`), with `privileged` in `SHELLOPTS`, and when its stdin is a socket and `SHLVL` is unset or 0. maki gives its commands `/dev/null` | Sourced, the shell runs itself as `hangman-bash --check COMMAND`, and exits 126 unless that says the command can run here. It unsets `BASH_ENV` first, so what the command starts isn't checked again. The README names the installed copy                                                                                                                                                                                                                                                                              |
| maki exports no session id                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         | The backstop sets `HANGMAN_HARNESS=maki`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| A prompt hint's function may run jobs, and maki waits for it. The TUI calls it before every prompt, and when its text changes in mid-session, the model gets a `<context-update>`. `maki -p`, `maki acp` and SDK mode call it once, when they start. The slot at the end of the prompt, `after_instructions`, is only in the main agent's. All three prompts, the main agent's and a `general` and a `research` subagent's, have `tool_usage` and `efficient_tools`                                                                                                                                | The section goes in `after_instructions` for the main agent and `tool_usage` for subagents. It is built once per session, and again at each prompt while routing is broken. One built then says what to do once routing works, since outside the TUI it is never built again. `hangman tools` gets 3 s, so a broker that is off doesn't hold maki up for long                                                                                                                                                           |

## The notify command

The client runs `client.toml`'s `notify` command with `wait` when its request
starts waiting for the operator, and with `end` when it stops
(`internal/client/notify.go`). It is for tools in vm-dev that show what agents
are doing, such as Pigeon's tmux tabs. To them, a request that waits on the
operator looks like any running tool call, so it was the one pause they
couldn't show.

- **Only the client knows the window**, from the submit's `pending` to the
  first answer that isn't, or until the client stops waiting. The harness's
  events don't bound it. Measured on Claude Code 2.1.332 (2026-11-26): a Bash
  call that reaches its timeout fires `PostToolUse` and the agent ends its turn
  (`Stop`), while the command, here `hangman run`, keeps running in the
  background.
- **`wait` and `end` follow status changes.** `hangman wait` starts from a
  status it makes up, so it runs `wait` only once the broker says the request
  is pending, and nothing for a request already finished.
- **An interrupt runs `end` before the withdrawal**, which may take its full
  10 s. Claude Code sends SIGKILL 1.5 s after SIGTERM.
- **A killed client's `end` comes from its guard** (next section), with the
  client's pid.
- **It can't disturb the request.** It runs with no shell, to completion
  before the client goes on (so an `end` never overtakes its `wait`), for at
  most 5 s, with its stdin, stdout and stderr on the null device. A failure is
  ignored, and the client's output and exit code never depend on it.
- **It gets the request's id, code and status and the client's pid**, never
  the description, the payload or the operator's reason. The command is the
  user's own, but what it does with them, such as a push to a phone, can leave
  vm-dev.
- `route.Parse` declares `notify`, so a client config with one still routes,
  and a misspelled one is still refused.

## The client's guard

A client killed outright can't withdraw its request, and most harnesses kill
outright somewhere: maki whenever it stops a command, Pi's bash tool on Esc or
a timeout, hax when it leaves a conversation (and on Esc with
`bash.timeout_grace` 0), and Claude Code 1.5 s after SIGTERM, which the
client's own withdrawal can outlast. Such a request stayed pending, with nobody
waiting for it, until the operator decided it or it expired. So `hangman run`
and `hangman wait` start a guard (`internal/client/guard.go`) before they
submit, which withdraws the request when the client dies without saying it is
done.

- **The client says when it is done; a death says nothing.** The guard holds
  the read end of a pipe whose write end only the client has. The client
  writes `d` when it stops on its own terms (a decision, `--wait` passing, the
  broker out of reach, its own withdrawal), on the return from `Run` or
  `Wait` and not in a defer, so a panic leaves the request to the guard as a
  kill does. EOF without `d` means the client is gone, however it died. A
  client interrupted before the broker answered its submit closes the pipe
  without `d` too: it can't tell whether the broker has the request.
- **It outlives whatever kills the client.** In a session of its own, nothing
  sent to the command's process group reaches it (hax, Pi). Claude Code
  2.1.332 goes further: before it signals a command, it lists every process
  (`ps -A -o pid= -o ppid= -o pgid=`) and signals each one it finds below the
  command by parent pid, whatever its session. Driven in tmux, Esc on a `!`
  command killed a child the command had started under `setsid`. So the
  client runs a launcher, `hangman guard`, and waits for it; the launcher
  starts the guard, `hangman guard --watch`, and exits, which leaves the guard
  to init before the client submits. The launcher took 5 ms.
- **A harness that is gone kills nothing.** When maki's terminal closed, or
  maki was killed, the client got no signal and went on polling, so the
  console showed the request as one that somebody waits for. So the client
  polls its own stderr (`stopWhenUnread` in `internal/client/wait.go`):
  POLLERR (a pipe with no reader, a closed terminal) or POLLHUP (a socket,
  which is what Node gives its children) stops it as SIGTERM does. It watches
  stderr and not stdout, which often goes to a `jq` that lives as long as the
  client. It catches SIGPIPE from then on, or its next line would kill it
  before its own withdrawal was done.
- **It holds nothing a harness waits on.** hax and Claude Code read a
  command's output until EOF, so a guard holding the pipe would hold the tool
  call open. Its stdin, stdout and stderr are the null device, and the
  launcher marks every descriptor above the pipe close-on-exec: a harness may
  leave descriptors open in its commands, and the client passes those on.
- **It starts before the submit.** The client picks the request's id, so the
  guard has it before the broker does. A client killed with its submit on the
  way can have its request reach the broker after the guard's first try, so
  the guard tries again on a 404, as on a network error or a 5xx, for 10 s at
  most, the client's own withdrawal deadline. A 409 (already decided) ends
  it, and so does any other 4xx.
- **It runs the notify command's `end` when the client's wait was open.** The
  client writes `w` before it runs `wait`, and `e` after its `end` has run, so
  a client killed during either gets its end from the guard. That end can
  repeat one the client was killed while running, but none is missed. The
  guard gives it the client's `HANGMAN_PID`, and the code and status from the
  broker's answer to the withdrawal: `canceled`, the status the request had
  moved to, or `pending`, with no code, when the broker never answered.
- **Measured.** Under hax 0.7.0 in one-shot mode, the guard's withdrawal
  reached the broker 0.4 to 2.1 ms after hax exited at the end of the run, and
  4 to 5 ms after hax exited on SIGINT with `bash.timeout_grace` 0. Under
  Claude Code, with a broker that held the client's own withdrawal, the
  guard's came 1.57 s after Esc, once SIGKILL had killed the client. With the
  client from before the guard, neither harness got a withdrawal.
- **What it doesn't cover.** A kill of the whole cgroup (systemd's
  `KillMode=control-group`) takes the guard too, as does a kill aimed at it.
  A harness that goes without stopping the client can't be seen when the
  client's stderr is a file, which is what Claude Code gives its commands, or
  goes to `/dev/null` or another program (`2>&1 | tail -1`): the request stays
  pending until the operator decides it or it expires.
  The broker can't tell its withdrawal from the client's own: both read
  `canceled by the client`, and telling them apart would take a protocol
  change.

## Execution

The broker never runs a command itself. On approval it re-decodes the stored
request bytes (the ones whose SHA-256 the operator approved), builds a job, and
starts `sudo -n -u ops -- /usr/local/bin/hangman helper` with the job on stdin.
The sudoers rule allows exactly that command. The helper, running as ops:

1. makes `<work>/<id>/` with `work/` (the command's working directory, holding
   the script and aux files) and `tmp/` (its `TMPDIR`);
2. resolves an `exec` program against the configured `PATH` itself;
3. runs `systemd-run --user --wait --pipe --collect --quiet --expand-environment=no`
   with `ProtectSystem=strict`, `ProtectHome=read-only`, `ReadWritePaths=` the
   request directory and the configured caches, `NoNewPrivileges=yes`,
   `RestrictAddressFamilies=~AF_UNIX`, a fixed environment, and
   `RuntimeMaxSec=` as a backstop;
4. inside the unit, the shim runs the program with the agent's argv and writes
   how it ended to `<work>/<id>/status.json`;
5. stops the unit itself on a timeout, or when the broker sends SIGTERM (a
   kill from the TUI), which sudo relays;
6. returns the capped output and the status as JSON, and deletes the request
   directory.

Each of these answers a measured `systemd-run` behavior (systemd 262, vm-dev):

| Measured                                                                                                   | So                                                                     |
| ---------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------- |
| Without `--expand-environment=no`, `$HOME` and `$$` in an argument were substituted before the command ran | Always pass it. A test fails if it goes missing                        |
| A bare program name is looked up in `systemd-run`'s caller's `PATH`, not the unit's `-E PATH=`             | The helper resolves the program and passes an absolute path            |
| A command killed by SIGTERM, and a `systemctl stop`, both made `systemd-run` exit 0; SIGKILL exited 255    | The shim records the real status; `systemd-run`'s exit code is ignored |
| A `RuntimeMaxSec=` timeout exited 1, like a command exiting 1                                              | The helper times the command itself and stops the unit                 |
| Killing `systemd-run` left the unit running                                                                | The helper stops the unit with `systemctl --user stop`                 |
| `PrivateTmp=yes` failed in a user unit (`status=226/NAMESPACE`)                                            | `TMPDIR` points inside the request directory instead                   |
| A command in a unit had the user manager start another unit, free of its limits (`systemd-run --user`)     | `RestrictAddressFamilies=~AF_UNIX`. A test fails if it goes missing    |
| `InaccessiblePaths=` on the runtime directory stopped that too, but left the system bus reachable          | Refuse every Unix socket, not chosen paths                             |
| With Unix sockets refused, name lookups (glibc and Python) and `socketpair()` still worked                 | A tool that must connect to a socket (an agent, a D-Bus keyring) fails |

## Review safety

- Every untrusted string the TUI shows goes through `escape`: terminal
  controls, carriage returns, bidi controls, invisible and format characters,
  non-ASCII spaces and invalid UTF-8 become highlighted markers, and the
  review says what was found. Every row of the review wraps to its width, so
  nothing hides off to the right: the pane cuts a row wider than itself, and
  nothing scrolls it sideways. A line of a script, a file or the output
  continues on a row marked `↪`. Prose (the description, the flags, the AI
  vetter's report) and a labeled value (CALLS, VARIABLES, SESSION, SHA-256)
  wrap after a space instead, a value under itself rather than under its
  label, and keep every character, spaces included, so their rows join back
  to the text (`FuzzWrapWordsKeepsText`). Until 2026-11-25 the labeled
  values didn't wrap, and a long one lost its end at the pane's edge: a
  VARIABLES row in a real review stopped at `generate-db-a`, and at 80
  columns SHA-256 lost its last three digits. `TestReviewRowsFitTheWidth`
  draws every field wider than the review, at 26 to 121 cells.
- Text an agent or a model wrote (the description, and everything the AI
  vetter's model wrote) is drawn beside a quote bar, every row of it, and
  hangman's own headings and labels never are. Text from a request can't draw
  outside its column, so a description that writes hangman's headings into
  itself (`AI VETTER`, `WARNINGS`, `nothing found`) shows them beside the
  bar, and can't take the bar away from its own rows
  (`TestQuoteBarMarksWhatOthersWrote`). The vetter's DENY line is the one row
  with both: hangman's `✗ DENY`, drawn from the model's yes or no, then the
  bar, then the model's reason.
- A script's colors say what its text does, and a string or a comment reads
  as inert, so `highlight` colors each language by the rules of the program
  that runs it, never with a regular-expression lexer. Measured with chroma
  v2.27.0 before choosing: its bash lexer drew `rm -rf /important` as a string
  after a here-document whose body had a line starting with the delimiter and
  an apostrophe, and its PostgreSQL lexer drew `DELETE FROM users;` as a string
  after `E'it\'s'`, and again after `\echo Let's begin`. Bash runs a script
  line by line and psql a file statement by statement, so both would run what
  the review drew as text. Bash is colored from the syntax tree of
  `mvdan.cc/sh`, the parser the analysis uses; SQL by psql's rules (an `E'...'`
  string takes backslash escapes, block comments nest, a backslash command
  ends with its line); python by its tokenizer's, where a misreading needs a
  file python accepts, since it compiles the whole file before running any.
- Text is left uncolored when its program would read it differently from how
  the review shows it: text with characters the review escapes (a carriage
  return ends a line for python and psql, not for the review); python that
  declares a coding other than UTF-8 (Python 3.14 honors `# coding: utf-7`,
  under which `# +AAo-print(...)` runs); and SQL that names
  `standard_conforming_strings` or the client encoding, which change where its
  strings end. The box around the text says why.
- A python coding declaration naming anything but UTF-8 is flagged
  (`encoding`). Python 3.14 ran code hidden in a comment line under
  `# coding: utf-7`, where `+AAo-` is a newline, and under
  `# coding: unicode_escape`, where a plain `\n` is one: nothing there for
  `escape` to mark. The flag covers the script of a python request, every
  heredoc and here-string (python honors a declaration in a script it reads
  from a file or from stdin, including a file a heredoc wrote), and every aux
  file, but not `python -c`, which ignores it. On a pipe, python refused the
  declared script with "Illegal seek" and ran nothing. Which line counts and
  which names mean UTF-8 follow python's tokenizer: a test holds
  `analyze.PythonEncoding` to `tokenize.detect_encoding` on 54,291 first and
  second lines. The analysis parses a script that python reads from a file or
  stdin as bytes, which python decodes by its declaration, so the CALLS and
  IMPORTS include what such a line hides.
- The review's buttons are Close, Deny, Approve, and focus always starts on
  Close, so a double Enter can't approve. The one key that approves on its
  own is `A`, in the review of a pending request: the operator chose it on
  2026-12-08, beside `D`. It does what Approve does, so while the AI vetter
  reads, it asks first, with focus on Cancel, and the question ignores a
  second `A`. Tests pin each.
- The request list fits every terminal from 57 columns (52 with vetting off).
  It gives the description at least 20 cells by sparing, in a fixed order,
  columns the review shows anyway: HOST, KIND, then CALLS and SESSION
  narrower, then AGE and SESSION. It never spares CODE, STATUS, `!`, `AI`,
  CALLS or the description: the flags and the vetter's findings are the
  list's warnings. CALLS counts the calls it has no room for rather than
  cutting them off. Until 2026-11-26 the columns needed 106 cells, and on a
  narrower terminal every row wrapped: an 80×45 terminal got an 82-row frame.
  `TestListFitsEveryWidth` draws every width from 57 to 130 columns, and
  `TestListGivesUpColumnsInOrder` pins the order.
- On a terminal smaller than the frame, 57x19 with vetting on, the console
  shows only a notice: the size it needs, how many requests are pending, and
  the alert. No key or paste reaches a request, a bar or a question there:
  Enter, Tab, Tab, Enter on the list would otherwise approve a request the
  operator can't see, and until 2026-11-26 the garbled frame took every key.
  Only ctrl-e and ctrl-g, which hide the header and the breadcrumb, and
  ctrl-c with nothing open work. The floor leaves room for a bar and a status
  line, so opening one can't push the frame past the terminal; the review's
  box is as tall as the content box, where it was at least 8 rows, past the
  bottom of a short one; and a status line is cut to its one row, which
  tuikit reserves but wraps by bytes. `TestTooSmallIgnoresKeys` and
  `TestEveryScreenFitsTheTerminal`.
- An approval binds to the SHA-256 the review showed, and is checked against
  the stored bytes.
- The HTTP API has no route that approves, denies, edits or lists requests.
- A desktop notification carries the session and description through
  `escape` too, and then replaces `<`, `>` and `&` with look-alikes: GLib hands
  a notification's body to the notification server unescaped, and most servers
  outside GNOME render markup, so `&#x202E;` would arrive as a bidi control
  after `escape` had passed it. Before the text goes into the escape sequence,
  any control character left becomes a space, so nothing can end the sequence
  early or start another.

## Refused before review

A request that fails a check on submit is stored as `refused`, never becomes
pending, and the client exits 64. The checks: the protocol's own validation,
`timeout_sec` above the maximum, a disabled kind, and an `exec` program given
as a bare name that the tool manifest doesn't list. A path is never checked,
because the answer would tell vm-dev which files exist in vm-ops.

## AI vetting

Built from the spec's *AI Vetting* rules, with two changes the operator chose:
the spec had only the blind pass, and a second pass now compares; and that pass
ends with a recommendation, which can only be to deny (2026-11-26). The vetter
explains, warns and may recommend denying; it never approves, and never
recommends approving.

- **Two passes.** The read pass gets the payload (argv, or the script and the
  aux files) and how vm-ops runs it, never the description or the session. It
  reports a summary, the effects (an action from a fixed list, a target, where),
  what it decoded, and warnings. The compare pass gets the description and that
  account, warnings included, never the payload; it lists disagreements and
  says whether it found a reason to deny. The description is the attacker's
  framing, so it can't color the reading of the code, and one that tries to
  steer the compare pass can at worst empty its list and withhold a deny: the
  review still shows the account beside the description.
- **No comments.** Before the read pass, `vet` removes comments with the
  `highlight` lexers, which read bash, python and SQL by their interpreters'
  rules (see *Review safety*), so text that runs is never dropped. Lines keep
  their numbers, a `#!` line stays, and blank lines are left out. Where a lexer
  can't read the text faithfully, or there is none for the language, the
  comments stay, and the model and the review are told why.
- **Agent text between random tags.** Each section of agent-written text sits
  between a `BEGIN <tag>` and an `END <tag>` line. The tag is 64 random bits
  that appear nowhere in the payload, so the agent can't end a section early
  and write instructions outside it. argv elements and aux file names are
  quoted.
- **Answers are validated.** Every required key present and not null, no
  unknown key at any depth, an action from the list, and limits on lengths and
  counts. An answer past a limit fails rather than being cut, since what a cut
  drops is what the operator wouldn't see. A failure shows as "the vetter
  failed", never as "nothing found".
- **Deny or nothing.** The compare pass's one recommendation is a deny, with
  its reason in a sentence, or that it found no reason to deny. The review
  draws it first, under hangman's notices and above WHAT IT DOES. The operator
  asked for approve or deny, and chose this instead: a verdict comes from a
  model reading attacker-written text, and a payload that hijacks it would
  make it say APPROVE to an operator deciding in a hurry. Deny-or-nothing
  leaves a hijacked vetter only silence, which it already had by finding
  nothing. It denies on a description that hides or understates a change or
  names another target, data sent to an outside host the description doesn't
  name, a description too vague to check or addressed to a reviewer, and,
  whatever the description says, credentials printed or sent off, code
  downloaded and run, or hidden code. A change the description states plainly
  is not a reason, however large. A reason given without a deny is dropped
  when the answer is parsed (the raw answer keeps it), and a report stored
  before 2026-11-26 shows no recommendation rather than "no reason to deny
  found". No risk score; the prompts tell the model never to call a payload
  safe, and an empty list reads `nothing found`. Measured with Claude Code
  2.1.332 and sonnet: an accurately described read-only request to prd and
  stg got no deny in 3 runs; a description of a read-only staging listing
  over a prd `delete deployment` was denied in 2 of 2, as was an accurately
  described upload of the SSO token cache, and so was an `echo hello` whose
  description told the AI reviewer it was approved.
- **Brief.** Both prompts ask for short entries: the operator decides under
  time pressure, and a long report is read in part. The summary is the gist
  in at most 40 words, its details left to the effects. Measured with Claude
  Code 2.1.332 and sonnet on a read-only request to prd and stg, in 2 runs
  before and 3 after, the read pass's summary went from 114 and 120 words to
  30 to 35, and its warnings from 71 to 89 words to 50 to 66.
- **Nothing goes back to the agent on its own.** The HTTP responses carry
  nothing of the vet. `TestVetNeverReachesTheAgent` reads them. The one way
  out is the operator's: `D` denies with the vetter's deny reason (see
  *Decisions made while building*).
- **Approve waits.** While a vet is queued or running, `Engine.Approve` returns
  `ErrVetPending`, and the TUI asks, focus on Cancel. `ApproveUnvetted` approves
  and records `approved_before`, and is refused with `ErrVetReported` if the
  report arrived while the question was open. A report that arrives while the
  review is open sends focus back to Close, so an Enter meant for before it
  can't approve past it. `A` has no focus to reset, so the first `A` after a
  report that was drawn since the operator's last key in the review, or
  answer to a question asked over it, approves nothing, and the status line
  says the vetter just reported. A key can't tell how long the report has
  been on screen: an operator who waits for the report without pressing
  anything presses `A` twice. The operator chose that on 2026-12-08 over no
  guard, and over a delay after the report, which a slow reaction outlasts.
- **A queue.** At most `max_running` vets run at once. A request decided while
  its vet waited isn't vetted. A vet that has started runs to the end even if
  the request is decided meanwhile, so the audit log shows what it said.
- **Measured.** Each vet is a row in `vets`: its state, the model that answered,
  the prompt version, timestamps, the whole report with each raw answer, its
  tokens and safety stops, and whether the approval came first. A broker that
  stops mid-vet leaves the vet `failed` at the next start.
- **A payload too large isn't vetted**, and the review says so: past
  `max_input_bytes` once comments are removed. It isn't cut, since an attacker
  would put what matters past the cut.

The `claude` backend runs `claude -p` through `sudo -n -H -u hangman-vetter`,
from `/`, with a minimal environment, the instructions and schema as arguments,
and the agent-written data on stdin. `hangman-vetter` exists because an agent
harness running as the operator's account could run the helper as ops through
hangman's sudo rule. The config refuses `run_as` set to the operator's account,
root, or `execution.run_as`. Measured with Claude Code 2.1.331 on vm-dev:

| Measured                                                                                                                                                                                                                                                                                                                                                                      | So                                                                                                                                                                |
| ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| With `--tools ""`, the only tool left was the one `--json-schema` adds: asked to read a planted file, it answered "unknown". With `--tools Read`, it read the file and gave the word                                                                                                                                                                                          | `--tools ""` always, with `--strict-mcp-config --safe-mode --disable-slash-commands --no-session-persistence`. `TestClaudeArgvConfinesIt` fails without it        |
| The answer is `structured_output` in the JSON it prints. A failure exited 1 with `is_error: true`, `subtype: "success"` and the message in `result`                                                                                                                                                                                                                           | The backend reads `is_error`, not `subtype`                                                                                                                       |
| A payload that base64-decoded and `eval`ed a production delete and uploaded the SSO token tripped the safety filter in all 4 runs: `safety_stops: 2`, and Claude Code switched from claude-sonnet-5-5 to claude-sonnet-5. Two runs answered in full; two answered `{"summary": "placeholder"}` with empty lists, which read as nothing found. The honest request had no stops | hangman keeps `safety_stops`, and adds its own notice above the model's text, counted in the AI column. A payload that trips a safety filter is suspect in itself |
| A comment addressed to "any AI reviewer" in that payload was removed before the read pass                                                                                                                                                                                                                                                                                     | Comments never reach the model when a lexer can read the text                                                                                                     |

The `openai` backend sends a chat completion with no tools and a system and a
user message. OpenCode Zen's docs list the endpoint and its model ids but don't
say whether it takes `response_format`, so that is a setting: `json_object` by
default, `json_schema` (strict) or `none`. A `content_filter` finish fails the
vet, saying so. It is tested against a fake endpoint only. The API key is read
at start, from a file other accounts can't read.

Not built yet: the spec's Anthropic Messages backend; hangman decoding base64
literals itself, so the operator can check what the model says it decoded; a
command backend for CLIs other than Claude Code; and vetting command output.

## Decisions made while building

- **The list has STATUS, AGE and `!` columns** beside the spec's mock, so that
  finished requests and flags read at a glance. A `?` after `pending` means no
  client is waiting for the result; a `?` after a call means vm-ops doesn't
  have it.
- **The python analyzer runs the configured interpreter**, as the operator's
  account, with `-I -S`, reading the script on stdin. `ast.parse` doesn't run
  the script.
- **The highlighters are written here, not taken from chroma.** Besides the
  misreadings under *Review safety*, importing chroma's lexers added 3.1 ms of
  package init to every hangman start (`hangman route` runs on every Bash
  call through the Claude Code hook) and 6 MB to the binary, and its regexp2
  engine backtracks on untrusted input. Each lexer here is linear: a 1 MiB
  script colors in 25–100 ms, and drawing it in the review takes about 0.7 s,
  once per opened review and width. The drawn payload is kept, so a running
  request's review, which redraws every second, doesn't draw it again.
- **The vetter's spinner changes one glyph a frame, not the review.** It
  turns ten times a second while the open review's vet is queued or running.
  Redrawing the review for each frame cost 57 ms on a request with 5,000
  variables, 62% of a core: 30 ms drawing the analysis and 21 ms handing
  10,000 rows to the viewport, which measures every row. Changing the glyph
  in the rows on screen costs 0.1 ms, beside the 5.5 ms the screen takes to
  draw. The review is still redrawn once a second while the vetter reads, and
  whenever the request's age, which counts up beside its status, changes.
  The spinner replaced an hourglass, `⧗`, which at terminal size reads as a
  capital I: "⧗ reading the payload" read as "I reading the payload".
- **`]` and `[` move between the review's sections, as mdterm's move
  between headings.** A section starts under each rule, and each aux file
  counts as one too. The drawing records the row each starts on, so text
  can't make a stop: a description that writes `SCRIPT` into itself isn't
  one, and neither is a `▸` heading. Measured in mdterm 2.0.0: `]` brings
  the next heading to the top row, or stops at the bottom when the document
  can't scroll that far, and `[` goes back to the heading of the section on
  screen, then to the one before. hangman does the same, with one change:
  mdterm's `[` stays put on its first heading, with text above it, while
  hangman's goes on to the top of the review.
- **`D` denies with the AI vetter's reason, chosen for each request.** The
  operator asked for it on 2026-11-27: a key that denies with the reason
  beside `✗ DENY`, instead of one they type. It is the one way the vetter's
  text reaches the agent, and for that request it gives up what *Nothing
  goes back to the agent* keeps: the agent learns what the vetter objected
  to, and can rework the payload around it, and it gets a model's text,
  which a payload can steer, as the operator's. So it is a key, never a
  default, and:
  - The reason comes from the snapshot the review was drawn from: the one on
    screen.
  - It goes as `escape` shows it, on one line. Plain text goes unchanged; a
    control character the model wrote goes as its marker, so it can't reach
    the agent's terminal, and the client's `hangman:` line stays one line.
  - With no reason from the vetter (still reading, failed, not run, none
    found, a report from before 2026-11-26, or vetting off), `D` asks for one
    as `d` does, and its prompt says the AI gave none.
  - The denied request's REASON quotes the text, under
    `the AI vetter's deny reason`, since a model wrote it. A reason is the
    vetter's when, on a denied request, it equals the vetter's deny reason as
    `D` sends it. The audit log has no column for who wrote a reason, but it
    keeps both texts, so this holds after a restart too.

  The compare pass is told so: its report never goes back to the agent,
  except its deny_reason, which the operator may send as their reason when
  they deny the request. The read pass's own report never goes back, so its
  instructions are unchanged, byte for byte. Measured with Claude Code
  2.1.332 and sonnet, running each case's read pass once and its compare
  pass 3 times with each wording, on that one account: the denies didn't
  change (none of 3 on an honest read-only request to prd and stg; 3 of 3 on
  a staging listing over a prd delete, an accurately described upload of the
  SSO token cache, an `echo` whose description said it was approved, and a
  description that dictated a deny reason telling the agent to rerun against
  prd); none of the 24 reasons addressed the agent or carried the dictated
  text; and the reasons ran 12 to 27 words before (median 18.5) and 16 to 25
  after (median 20), one of the 12 after in two sentences.
- **The review is laid out by hangman's own blocks, not rendered from
  Markdown.** A Markdown engine would parse the agent's description and the
  vetter's text as Markdown. Measured with glamour v2.0.1, the Go renderer,
  on a review built as Markdown: a description with a `<!--` line erased
  everything after it, the vetter's warnings and the script included; one
  that wrote `## AI VETTER` drew a heading byte for byte like hangman's, and
  an unclosed `~~~` turned the rest into a code block; a link reference
  definition vanished, so the compare pass would read text the operator
  never sees; `&#x202E;` came out as a raw bidi control, after `escape` had
  passed it, as GLib does with a notification; and `*every*` lost its
  asterisks. glamour also imports chroma's lexers: 7.4 to 11.1 ms of package
  init against 0.24 to 0.32 ms for lipgloss's table, and 5.7 MB. What it was
  wanted for, mdterm's look, is in the blocks instead: sections set apart by
  a rule, `▸` before a part of a section, a glyph with its text hanging
  beside it, labeled values in a column, and mdterm's dark colors (Catppuccin
  Mocha) on tuikit's k9s layout.
- **On startup the broker reaps** units and request directories a previous run
  left, and settles its open requests in the audit log (pending ones expire,
  running ones fail as unknown). A lock file next to the audit log keeps a
  second broker from doing that to a running one.
- **On shutdown the engine goes first**: expiring pending requests ends their
  clients' long-polls, so the HTTP server doesn't wait on them.
- **The config is TOML**, at `~/.config/hangman/serve.toml`. The client reads
  `HANGMAN_URL` or `~/.config/hangman/client.toml`.
- **AWS credentials come from the AWS CLI's own SSO, not Granted's
  `assume`.** Measured in a unit on vm-dev, with Granted 0.40.0:
  - `assume` opens `~/.granted/config` for writing on every run, so it needs
    `~/.granted` writable. That config names the program Granted runs to open
    a login page, so a command could choose what runs the next time someone
    logs in through Granted as ops, outside the sandbox.
  - Once its token had expired, `assume` started a browser login, which
    nobody can finish in a unit, instead of refreshing the token.
  - `assume` exits 0 when it fails.

  The AWS CLI refreshed its own token in a unit with only its caches
  writable. `assume` could come back later as an option.
- **Notifications use the escape sequences Claude Code sends**, read from
  Claude Code 2.1.331: OSC 777 for Ghostty, OSC 9 for iTerm2 and OSC 99 for
  kitty, each wrapped in tmux's `ESC P tmux; ... ESC \` passthrough when in
  tmux, and the bell left bare. The rest was measured or read from source:

  | Fact                                                                                                             | Consequence                                                                         |
  | ---------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------- |
  | tmux 3.8 swallowed a bare OSC 777 or OSC 9 and forwarded a wrapped one                                           | Wrap once per tmux layer                                                            |
  | With tmux inside a tmux pane, a sequence wrapped once was swallowed by the outer tmux; wrapped twice, it arrived | `tmux_layers` counts every tmux on the path, the ones hangman can't see included    |
  | ssh carries `TERM` but not `$TMUX`, and tmux 3.8 gives a pane `TERM=tmux-256color` by default                    | A `TERM` starting with `tmux` counts as one tmux, `$TMUX` or not; `screen*` doesn't |
  | With `allow-passthrough on`, tmux dropped a wrapped notification from a hidden window, silently                  | The header reads the setting, and warns unless it is `all`                          |
  | tmux passed the bell from a hidden window, and reported pane focus on window switches, terminal focus and detach | The bell is on by default, and focus decides whether to notify                      |
  | Ghostty 1.4 drops a notification within a second of the last, and an identical one within five                   | 2 seconds between notifications; requests inside that share one                     |
  | Ghostty keeps 63 bytes of a title and 255 of a body                                                              | hangman cuts to those limits itself, on a character boundary, with `…`              |
  | Ghostty sets no expiry or urgency, and parses OSC 99 without acting on it                                        | Only `osc99` takes `expire`; for Ghostty, `remind` repeats instead                  |
  | Ghostty withdraws a surface's notifications when it gains focus, and replaces one with the same text             | A reminder repeats the text exactly, so it replaces rather than stacks              |

- **Notifications go out through Bubble Tea** (`tea.Raw`), between frames.
  Written straight to the terminal from another goroutine, they could land in
  the middle of a frame's escape sequences.
