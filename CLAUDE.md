# CLAUDE.md

@AGENTS.md

<!--
AGENTS.md (imported above) is the cross-tool single source of truth for every AI
coding agent. Claude Code does not read AGENTS.md natively, so this file imports
it and holds only Claude Code-specific extras. Put repo guidance in AGENTS.md,
not here.
-->

## Claude Code-specific notes

- `GOWORK=off` is set in `.claude/settings.json`, so a go.work in a parent
  directory doesn't take this module over.
- `make test-systemd` starts transient units in your own systemd user manager
  (`hangman-*`); they are stopped and collected when each test ends.
