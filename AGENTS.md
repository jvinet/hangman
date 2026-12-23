# AGENTS.md — hangman

Guidance for AI coding agents (Claude Code, Cursor, Copilot, Codex, OpenCode, …)
working in this repository. This is the **cross-tool single source of truth** —
`CLAUDE.md` imports it.

## Project Overview

**hangman** is an execution broker for AI agents. Agents work in `vm-dev`, which
holds no credentials for protected environments, and run `hangman run` to ask
for a command to be run in `vm-ops`. The operator reviews each request in a
k9s-style TUI (`hangman serve`) and approves or denies it. An approved command
runs as a separate `ops` account in a sandboxed transient systemd unit, and its
output is scanned for credentials before it goes back.

Module `github.com/jvinet/hangman`, Go 1.27, one binary for every role.

## Quick Reference

```bash
make build          # dist/hangman
make install        # the client and hax's shell, to ~/.local/bin
make test           # unit tests with -race
make test-systemd   # also starts real units in your systemd user manager
make test-pi        # the Pi extension in a real Pi, with a faux model (needs pi)
make test-claude-code  # the Claude Code hook, fed the JSON Claude Code sends
make test-hax       # hax's shell, then a real hax with its mock provider (needs hax)
make test-opencode  # the OpenCode plugin in a real OpenCode (needs opencode)
make test-maki      # the maki plugin and its backstop in a real maki (needs maki)
make fmt            # golangci-lint fmt (gofumpt, gci, golines)
make lint           # golangci-lint run
make check          # fmt + lint + test
```

## Project Structure

```
cmd/hangman/            # subcommand dispatch; serve wires the broker, store, scanner and TUI
internal/
  protocol/             # wire types, UUIDv7, request validation
  client/               # hangman run/wait/cancel/tools/route, exit codes, the notify command, the guard
  route/                # routing rules from client.toml: local, hangman or blocked
  broker/               # state machine, approve/deny/kill, preflight, HTTP API, allowlist
  tui/                  # list, review, deny prompt, tools view (tuikit chrome)
  notify/               # desktop notifications through the terminal (OSC 777/9/99, tmux)
  analyze/              # CALLS, profiles, contexts, variables, flags (bash and python)
  escape/               # untrusted text made safe to show
  highlight/            # syntax colors for the review: bash, SQL, python, each by its program's rules
  scan/                 # output scanning (gitleaks rules plus vm-ops rules)
  store/                # SQLite audit log, with the AI vetter's reports
  vet/                  # the AI vetter: read and compare passes, comment removal, answer checks, backends
  manifest/             # the tool manifest: probes, rendering, lookups
  sandbox/              # the helper (as ops), the in-unit shim, the broker-side runner
integrations/pi/        # the Pi extension (hangman.ts) and its end-to-end test
integrations/claude-code/  # the Claude Code hook (hangman-hook.sh) and its test
integrations/hax/       # the shell hax runs bash commands in (hangman-bash), the skill, the test
integrations/opencode/  # the OpenCode plugin (server.ts) and its end-to-end test
integrations/maki/      # the maki plugin (a Lua package) and its end-to-end test
deploy/                 # serve.example.toml, client.example.toml, the sudoers rule
docs/                   # design and runbooks
```

## Code Conventions

- golangci-lint v2 with the config in `.golangci.yml`; `make lint` must be
  clean.
- Intentionally ignored errors carry `//nolint:errcheck // reason`.
- en-US spelling. Conventional-commit messages, no AI co-author trailers.
- Text that people or agents read never says vm-dev or vm-ops: those are the
  design's role labels, and the machines can be called anything. Comments and
  docs may use them. `TestNoStringNamesVMDevOrVMOps` checks every string in
  the Go code, the hook, Pi, OpenCode and maki tests check the session context
  and what the agent is told, and the hax test checks the skill and what the
  shell prints.
- Tests are deterministic: wait for a state (a channel, `Wait`, a unit becoming
  active), never an interval.

## Security invariants

These are the design. A change that weakens one needs the operator's explicit
agreement, not a code review alone.

- **No route approves.** The HTTP API serves only submit, get/long-poll,
  cancel-while-pending and the tool manifest. Approving, denying and killing
  exist only as engine methods the TUI calls.
- **Focus never starts on Approve**, so a double Enter can't approve
  (`TestDoubleEnterNeverApproves`). The one key that approves on its own is
  `A`, in the review of a pending request, chosen by the operator on
  2026-12-08 (`TestAApproves`). It does what Approve does: while the AI
  vetter reads, it asks first, and the question ignores a second `A`
  (`TestApproveWhileVettingAsksFirst`). A report that arrives while the
  review is open sends focus on Approve back to Close, and stops the first
  `A` after it unless another key in the review came between
  (`TestFirstAAfterAReportApprovesNothing`).
- **Nothing is approved on a screen that doesn't show it.** On a terminal
  smaller than the frame, the console shows only a notice, and no key or
  paste reaches a request, a bar or a question: only ctrl-c with nothing
  open, ctrl-e and ctrl-g work (`TestTooSmallIgnoresKeys`).
- **An approval binds to the SHA-256 the operator saw**, and the helper runs the
  stored bytes, re-decoded.
- **Everything from vm-dev is escaped before it is shown** (`internal/escape`):
  the description, the session, the payload, the aux files and their names,
  the CALLS, and everything the AI vetter's model writes about them. In a
  desktop notification, markup characters are replaced too, and any control
  character left is stripped before the text goes into the escape sequence.
- **Every row of the review fits the pane.** The pane cuts a wider row and
  nothing scrolls it sideways, so every block wraps what it draws, a labeled
  value under itself (`TestReviewRowsFitTheWidth`).
- **Text an agent or a model wrote is quoted**: every row of it sits beside
  the quote bar, and none of hangman's own rows do, so a description can't
  write a heading that passes for hangman's
  (`TestQuoteBarMarksWhatOthersWrote`). The vetter's DENY line is the one row
  with both: hangman's `✗ DENY`, then the bar, then the model's reason.
- **A script is colored by the rules of the program that runs it**
  (`internal/highlight`): bash from the analysis's own parse, SQL by psql's
  rules, python by its tokenizer's. Never by a regular-expression lexer: one
  drew commands that run as strings (docs/design/hangman.md). Text its program
  would read differently from the review stays uncolored.
  `TestBashHeredocCantHideTheNextCommand` and the SQL and python tests in that
  package fail if code that runs is drawn as a string or a comment.
- **Commands never run as the account that runs hangman** in production
  (`run_as` empty is for testing, and the TUI header says so in red).
- **`systemd-run` always gets `--expand-environment=no`**, and the helper
  resolves `exec` programs itself. See docs/design/hangman.md for the measured
  behaviors behind both; `TestRunArgumentsAreLiteral` fails without the flag.
- **A command can't open a Unix socket** (`RestrictAddressFamilies=~AF_UNIX`).
  Its account's user manager starts any unit it is asked for, with none of the
  sandbox's limits. `TestRunCannotReachUserManager` fails without it.
- **The tool manifest holds nothing secret**: names, versions, paths and the
  operator's notes. It never reads `~/.aws/config` or `~/.kube/config`.
- **The exec preflight checks bare names only**, against the published manifest,
  so a refusal reveals nothing the manifest doesn't.
- **The AI vetter only warns, or recommends denying.** It never approves or
  recommends approving, gives no score, and nothing it says goes back to the
  agent on its own (`TestVetNeverReachesTheAgent`). The one way out is the
  operator's, chosen on 2026-11-27: `D` in a review denies with the vetter's
  deny reason, the one on screen, escaped as the review shows it, on one line
  (`TestDDeniesWithTheVettersReason`), and the denied request's REASON quotes
  it as the vetter's (`TestReasonSaysWhoseItIs`,
  `TestQuoteBarMarksWhatOthersWrote`). Its one recommendation is DENY with a
  reason, or "no reason to deny found", so a hijacked vetter can at worst stay
  quiet; a reason given without a deny is dropped, never drawn
  (`TestDenyIsTheOnlyRecommendation`, `TestReviewNeverReassures`). The
  operator chose this on 2026-11-26 over an approve-or-deny verdict, which a
  prompt-injected payload could turn into APPROVE. Approve waits for its
  report unless the operator confirms
  (`TestApproveWaitsForTheVetter`, `TestApproveWhileVettingAsksFirst`). An
  answer that fails hangman's schema shows as a failure, never as "nothing
  found" (`TestInvalidAnswersFail`, `TestReviewNeverReassures`), and so does a
  safety stop (`TestSafetyStopIsReported`).
- **The vetter's model gets no tools, and the read pass never sees the
  description or the comments**; the compare pass never sees the payload
  (`TestEachPassSeesOnlyItsOwnInput`). Claude Code runs with `--tools ""` as
  `hangman-vetter`, never as the account that runs hangman
  (`TestClaudeArgvConfinesIt`).

## Testing

- `make test` runs everything that needs no systemd. The broker and TUI tests
  use a fake executor; the client tests use an `httptest` broker.
- `FuzzHighlight` (`internal/highlight`), `FuzzScriptKeepsText` and
  `FuzzWrapWordsKeepsText` (`internal/tui`) run their seeds in `make test`.
  `go test -fuzz <name>` on the package searches for a source whose colored
  runs don't join back to it, or whose colored rows read differently from the
  uncolored ones; `FuzzWrapWordsKeepsText`, for prose that, wrapped at spaces,
  loses a character, splits a word that fits on a row, or ends a row before a
  word that would fit.
- `make test-systemd` (`HANGMAN_SYSTEMD_TESTS=1`) runs the sandbox tests, which
  start real transient units in the caller's user manager: exit codes, signals,
  literal arguments, the read-only file system, the user manager out of reach,
  timeout, kill and the output cap. The test binary stands in for the hangman
  binary as helper and shim (see `TestMain` in `internal/sandbox`).
- `make test-pi` runs the Pi extension in a real Pi, in RPC mode, with a faux
  model making the bash calls and a fake broker. It needs `pi` on `PATH` and
  builds `dist/hangman` first.
- `make test-claude-code` feeds the Claude Code hook the JSON Claude Code sends
  it, with a test config and a stub hangman for the failures, and checks each
  decision. It needs `jq` and builds `dist/hangman` first. It doesn't start
  Claude Code; the README says what was checked in a live session.
- `make test-hax` runs hax's shell as hax runs it (`hangman-bash -c COMMAND`)
  and as maki's backstop does (as `BASH_ENV`), then a real hax in one-shot
  mode, with its mock provider making the bash calls and a fake broker. It
  needs `hax`, `jq` and `node`, and builds `dist/hangman` first. Two cases
  check the client's guard: hax kills a task outright when it leaves a
  conversation, and on Esc with `bash.timeout_grace` 0, and the guard's
  withdrawal reaches the broker after hax has exited. The Pi test checks the
  same under Pi's own bash tool.
- `make test-opencode` runs the OpenCode plugin in a real OpenCode: each case
  starts a private server (`opencode serve`) with config, data and cache
  directories of its own, never the background server, and runs one prompt
  (`opencode run --server`), with a stub model making the calls and a fake
  broker. It also runs hax's shell as OpenCode's `"shell"`, the backstop. It
  needs `opencode` and `jq`, and builds `dist/hangman` first. One case pins a
  gap: the plugin doesn't route a command the user types. When OpenCode
  changes a case's premise, the case fails: update the README and the design
  doc's OpenCode table.
- `make test-maki` runs the maki plugin and its backstop, hax's shell as
  `BASH_ENV`, in a real maki: each case runs one prompt (`maki -p`) with
  directories of its own, a stub model making the calls and a fake broker, four
  cases at a time. It needs `maki`, `jq` and `node`, and builds `dist/hangman`
  first. maki runs a call whose hook fails, so the plugin must catch every error
  and answer in time; the cases that set `hangman` or `HANGMAN_BIN` check that.
  maki stops a command with SIGKILL alone, so one case checks the client's guard
  there: its withdrawal reaches the broker after maki has exited. Another kills
  maki, which stops nothing, and checks that the client withdraws the request
  itself. One case pins a gap: another package's `tool.*` layer can drop the
  plugin's denial. When maki closes that, the case fails: update the README and
  the design doc's maki table.
- The guard's tests in `internal/client` run the test binary as the client,
  the launcher and the guard (`TestMain`), kill the client the way each
  harness does, and find the guard through `/proc` and a pidfd, so they need
  Linux. `TestMain` sets `GORACE=atexit_sleep_ms=0` for those processes:
  under `-race`, each would otherwise take a second to exit.
- `TestExampleConfig` checks `deploy/client.example.toml` against its own
  `[route.tests]`; change both together. `TestExampleConfigVetting` loads
  `deploy/serve.example.toml` with each vetter backend turned on.
- The vetter's tests need no model: `internal/vet` runs its own test binary
  as a fake `claude` (`TestMain`), answering as Claude Code 2.1.331 did, safety
  stops included, and the `openai` backend talks to an `httptest` endpoint.
- `TestHelpKeysWork` (`internal/tui`) presses every key the help lists, and
  fails on an entry it has no check for. tuikit's `GeneralHelp` lists k9s's
  keys whether or not the app binds them: drop a key from the help
  (`unboundGeneral`) rather than list one that does nothing.
- The TUI was also driven end to end in tmux; see the README's tested list.

## Documentation

`docs/README.md` indexes the docs: the design in `docs/design/hangman.md`, and
setting up vm-ops in `docs/runbooks/install-vm-ops.md`. When a change makes a
doc stale, update it in the same commit.
