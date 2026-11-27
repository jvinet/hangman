#!/usr/bin/env bash
# hangman for Claude Code: send what needs vm-ops through hangman.
#
# Claude Code runs this script as a hook for two events. Register it for both
# in ~/.claude/settings.json; the README's "Claude Code" section has the block.
#
# - PreToolUse, matcher "Bash|Monitor|WebFetch": before a Bash or Monitor
#   command runs, `hangman route` decides from the [route] rules in
#   ~/.config/hangman/client.toml whether it can run here. When it can't, the
#   call is denied, and Claude gets hangman's reason, which says how to run it
#   with `hangman run`. A WebFetch URL and the URL of a Monitor WebSocket
#   watch are fetched from here too, so they are routed as `curl URL`.
#   The hook fails closed: when `hangman route --test` fails, or hangman route
#   can't decide, the call is denied. Register it with "onFailure": "block",
#   so that a hook that can't start, crashes or times out blocks the call too.
# - SessionStart: prints a <hangman> section, which Claude Code adds to the
#   context: how to use hangman, the routing rules, and what vm-ops has
#   (hangman tools). It runs again after /clear, a resume and a compaction.
#
# A call the hook lets through gets no decision from it, so Claude Code's own
# permission checks still apply. Calls to other tools are let through.
#
# Environment:
#   HANGMAN_BIN           the hangman binary (default: hangman on PATH)
#   HANGMAN_WAIT          the --wait default, which the section tells Claude
#                         about (default 90s); the README sets it to 15m
#   HANGMAN_HOOK_TIMEOUT  seconds each hangman call may take (default 10)

set -uo pipefail

HANGMAN=${HANGMAN_BIN:-hangman}
WAIT=${HANGMAN_WAIT:-90s}
LIMIT=${HANGMAN_HOOK_TIMEOUT:-10}
# Claude Code replaces hook output over 10,000 characters with a file path
# and a short preview, so the section stays under this.
MAX_SECTION=9000

# Without jq the hook can't read the tool call. Exit 2 blocks the call, and
# Claude sees stderr; on SessionStart, the user does.
if ! command -v jq >/dev/null 2>&1; then
	echo "Blocked by hangman: the hook needs jq to read the tool call, and jq is not installed. Tell the user." >&2
	exit 2
fi

# hm runs hangman with a time limit. Its stderr is folded into stdout.
hm() {
	local rc
	timeout -k 1 "$LIMIT" "$HANGMAN" "$@" 2>&1
	rc=$?
	if [ "$rc" = 124 ]; then
		echo "hangman $1 timed out after ${LIMIT}s"
	fi
	return "$rc"
}

# check_rules runs the rules' own tests ([route.tests]). When they fail, or
# hangman can't run them, it sets BROKEN to the lines that say why.
BROKEN=""
check_rules() {
	local out line
	out=$(hm route --test) && return 0
	while IFS= read -r line; do
		[[ $line == "ok "* ]] || BROKEN+="$line"$'\n'
	done <<<"$out"
	BROKEN=${BROKEN%$'\n'}
	if [ -z "$BROKEN" ]; then
		BROKEN="hangman route --test failed and printed nothing"
	fi
}

# deny denies the tool call, and Claude sees the reason.
deny() {
	jq -n --arg reason "$1" \
		'{hookSpecificOutput: {hookEventName: "PreToolUse", permissionDecision: "deny", permissionDecisionReason: $reason}}' &&
		exit 0
	printf '%s\n' "$1" >&2
	exit 2
}

pre_tool_use() {
	local tool out rc to reason url prefix=""
	tool=$(jq -r '.tool_name // empty' <<<"$INPUT")
	case $tool in
	Bash | Monitor | WebFetch) ;;
	"") deny "Blocked by hangman: the hook got a PreToolUse event with no tool name." ;;
	*) exit 0 ;;
	esac

	check_rules
	if [ -n "$BROKEN" ]; then
		deny "Blocked by hangman: routing is not working, so no Bash or Monitor command and no WebFetch can run until it is fixed. Tell the user. \`$HANGMAN route --test\` failed:
$BROKEN"
	fi

	if jq -e '.tool_input.command | type == "string"' >/dev/null <<<"$INPUT"; then
		out=$(jq -j '.tool_input.command' <<<"$INPUT" | hm route --json --bash -)
		rc=$?
	else
		url=$(jq -r '(if .tool_name == "WebFetch" then .tool_input.url else .tool_input.ws.url end) | strings' <<<"$INPUT")
		if [ -z "$url" ]; then
			deny "Blocked by hangman: this $tool call has no command or URL for hangman route to read."
		fi
		prefix="$tool fetches its URL from here, so hangman routed it as \`curl $url\`."
		out=$(hm route --json -- curl "$url")
		rc=$?
	fi

	to=""
	if [ "$rc" = 0 ] || [ "$rc" = 1 ]; then
		to=$(jq -r '.to // empty' <<<"$out" 2>/dev/null)
	fi
	if [ "$rc" = 0 ] && [ "$to" = local ]; then
		exit 0
	fi
	if [ "$to" = hangman ] || [ "$to" = blocked ]; then
		reason=$(jq -r '.reason // empty' <<<"$out")
		deny "${prefix:+$prefix$'\n'}${reason:-Blocked by hangman: $to}"
	fi
	deny "Blocked by hangman: hangman route could not decide where this runs, so it was not run (exit $rc): $out"
}

session_start() {
	local rules tools text
	check_rules
	if [ -n "$BROKEN" ]; then
		jq -n --arg broken "$BROKEN" --arg bin "$HANGMAN" '{
			systemMessage: ("hangman: routing is broken, so every Bash and Monitor command and every WebFetch is blocked until `\($bin) route --test` passes:\n" + $broken),
			hookSpecificOutput: {
				hookEventName: "SessionStart",
				additionalContext: ("<hangman>\nhangman routing is not working: `\($bin) route --test` failed, so every Bash and Monitor command and every WebFetch is blocked until the user fixes it. Tell the user.\n" + $broken + "\n</hangman>")
			}
		}'
		return
	fi
	rules=$(hm route --rules) || rules="(hangman route --rules failed: $rules)"
	tools=$(hm tools) || tools="(hangman tools failed: $tools; run it before your first request)"
	text=$(section "$rules" "$tools")
	if [ "${#text}" -gt "$MAX_SECTION" ]; then
		tools="(left out: it would make this section too long; run hangman tools)"
		text=$(section "$rules" "$tools")
	fi
	printf '%s\n' "$text"
}

# section is the context Claude gets at the start of a session.
section() {
	cat <<END_OF_SECTION
<hangman>
Commands that need a protected environment run on another machine, not here, through hangman.
An operator reviews each request and approves or denies it, so every request waits for a person.

- Run a command there: hangman run -d 'what it is for and why' -- CMD ARG...
  There is no shell for -- CMD: globs, pipes and \$VARS reach CMD as plain text.
- A pipeline, redirect or loop: hangman run -d '...' --bash - <<'EOF' ... EOF
- Keep local steps local: hangman run -d '...' -- kubectl ... -o json | jq '.items[].metadata.name'
- Send a local file with --aux FILE; it lands in the command's directory under its base name.
- hangman run waits up to ${WAIT} for the operator. When the Bash call reaches its timeout first,
  Claude Code moves it to the background and tells you when it finishes: wait for that, and
  don't send the request again. Stopping the task withdraws a request that is still pending.
- Exit 77: denied; the hangman: line gives the operator's reason. Don't resend the same request.
  Exit 75: not finished; run hangman wait ID. Exit 64: refused before review; fix the request.
  Exit 69: the broker is unreachable.
- A Bash or Monitor command, or a WebFetch, that has to go through hangman is blocked here
  before it runs, with a reason.

Routing rules:
$1

What a request finds there (hangman tools):
$2
</hangman>
END_OF_SECTION
}

INPUT=$(cat)
event=$(jq -r '.hook_event_name // empty' <<<"$INPUT" 2>/dev/null)
case $event in
PreToolUse) pre_tool_use ;;
SessionStart) session_start ;;
*)
	echo "Blocked by hangman: the hook can't handle this input (hook_event_name: ${event:-none})." >&2
	exit 2
	;;
esac
