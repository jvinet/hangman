#!/usr/bin/env bash
# Tests integrations/claude-code/hangman-hook.sh: it feeds the hook the JSON
# Claude Code sends and checks the decision it prints. The rules are a test
# config, and the broker address is a closed port, so nothing reaches vm-ops.
# A stub hangman stands in for the failures the real one doesn't produce on
# demand: output that isn't a decision, a hang, a manifest.
#
#   bash integrations/claude-code/test/run.sh   (make test-claude-code builds hangman first)
#
# HANGMAN_TEST_BIN names the hangman binary (default: dist/hangman).
set -uo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
repo=$(cd "$here/../../.." && pwd)
hook="$repo/integrations/claude-code/hangman-hook.sh"
real=${HANGMAN_TEST_BIN:-$repo/dist/hangman}
if [ ! -x "$real" ]; then
	echo "no hangman binary at $real: run make build, or set HANGMAN_TEST_BIN" >&2
	exit 1
fi

tmp=$(mktemp -d "${TMPDIR:-/tmp}/hangman-claude-code-test.XXXXXX")
trap 'rm -rf "$tmp"' EXIT

rules='
[[route.rule]]
to       = "hangman"
contexts = ["prod"]
hosts    = ["*.internal.example.com"]
note     = "test note"

[route.require]
context = ["kubectl"]
'
good_tests='
[route.tests]
hangman = ["kubectl --context prod get pods"]
local   = ["echo hi"]
blocked = ["kubectl get pods"]
'
# A rule set whose tests fail: the local test names a context bound for hangman.
failing_tests='
[route.tests]
local = ["kubectl --context prod get pods"]
'
mkdir -p "$tmp/good/hangman" "$tmp/failing/hangman" "$tmp/unreadable/hangman"
printf 'url = "http://127.0.0.1:9"\n%s%s' "$rules" "$good_tests" >"$tmp/good/hangman/client.toml"
printf 'url = "http://127.0.0.1:9"\n%s%s' "$rules" "$failing_tests" >"$tmp/failing/hangman/client.toml"
printf 'url = "http://127.0.0.1:9"\n[[route.rule]]\nto = "hangman"\ncontxts = ["prod"]\n' >"$tmp/unreadable/hangman/client.toml"

# The stub runs the real hangman, except for what STUB_MODE changes.
mkdir -p "$tmp/stub"
cat >"$tmp/stub/hangman" <<EOF
#!/usr/bin/env bash
if [ "\$1 \$2" = "route --json" ]; then
	case \${STUB_MODE:-} in
	garbage) echo "not a decision"; exit 0 ;;
	local-exit-1) echo '{"to": "local"}'; exit 1 ;;
	hang) exec sleep 1000 ;;
	record) tee "$tmp/received" | "$real" "\$@"; exit ;;
	esac
fi
if [ "\$1" = tools ] && [ -n "\${STUB_TOOLS:-}" ]; then
	printf '%s\n' "\$STUB_TOOLS"
	exit 0
fi
exec "$real" "\$@"
EOF
chmod +x "$tmp/stub/hangman"

# A PATH with no jq on it.
mkdir -p "$tmp/nojq"
ln -s "$(command -v timeout)" "$tmp/nojq/timeout"
ln -s "$(command -v cat)" "$tmp/nojq/cat"

pass=0
fail=0
ok() { pass=$((pass + 1)); }
bad() {
	fail=$((fail + 1))
	printf 'FAIL  %s\n      %s\n' "$1" "$2"
}

# hook INPUT [VAR=VALUE...] runs the hook on INPUT with the good config,
# and sets OUT, ERR and RC. bash is named by its path, since PATH can be one
# without it.
hook() {
	local input=$1
	shift
	OUT=$(env XDG_CONFIG_HOME="$tmp/good" HANGMAN_BIN="$real" HANGMAN_WAIT=15m "$@" \
		"$BASH" "$hook" <<<"$input" 2>"$tmp/stderr")
	RC=$?
	ERR=$(cat "$tmp/stderr")
}

pre() { jq -cn --arg tool "$1" --argjson input "$2" '{session_id: "test", hook_event_name: "PreToolUse", tool_name: $tool, tool_input: $input}'; }
bash_call() { pre Bash "$(jq -cn --arg c "$1" '{command: $c}')"; }
session_start() { jq -cn '{session_id: "test", hook_event_name: "SessionStart", source: "startup"}'; }

# allowed DESC: the hook made no decision, so Claude Code's own checks apply.
allowed() {
	if [ "$RC" = 0 ] && [ -z "$OUT" ]; then ok; else bad "$1" "want no decision; got exit $RC, stdout: $OUT, stderr: $ERR"; fi
}

# denied DESC TEXT: the hook denied the call, with TEXT in the reason.
denied() {
	local decision reason
	decision=$(jq -r '.hookSpecificOutput | "\(.hookEventName) \(.permissionDecision)"' <<<"$OUT" 2>/dev/null)
	reason=$(jq -r '.hookSpecificOutput.permissionDecisionReason' <<<"$OUT" 2>/dev/null)
	if [ "$RC" = 0 ] && [ "$decision" = "PreToolUse deny" ] && [[ $reason == *"$2"* ]]; then
		ok
	else
		bad "$1" "want a deny saying '$2'; got exit $RC, stdout: $OUT, stderr: $ERR"
	fi
}

# verbatim DESC COMMAND: the hook denied the call with hangman route's own
# reason for COMMAND, unchanged.
verbatim() {
	local want got
	want=$(printf '%s' "$2" | XDG_CONFIG_HOME="$tmp/good" "$real" route --json --bash - | jq -r .reason)
	got=$(jq -r '.hookSpecificOutput.permissionDecisionReason' <<<"$OUT" 2>/dev/null)
	if [ -n "$want" ] && [ "$got" = "$want" ]; then ok; else bad "$1" "want reason: $want; got: $got"; fi
}

# blocked DESC TEXT: the hook exited 2, with TEXT on stderr.
blocked() {
	if [ "$RC" = 2 ] && [[ $ERR == *"$2"* ]]; then ok; else bad "$1" "want exit 2 saying '$2'; got exit $RC, stdout: $OUT, stderr: $ERR"; fi
}

echo "== Bash: hangman route decides"
hook "$(bash_call 'kubectl --context prod get pods')"
denied "a context bound for hangman is denied" 'kube context "prod"'
denied "the reason says how to run it" "hangman run -d"
denied "the reason carries the rule's note" "test note"
verbatim "the reason is hangman's, unchanged" 'kubectl --context prod get pods'
hook "$(bash_call 'kubectl get pods')"
denied "a kubectl call with no context is denied" "kubectl names no kube context"
verbatim "a blocked call's reason is hangman's, unchanged" 'kubectl get pods'
hook "$(bash_call 'echo hi && git status')"
allowed "a local command gets no decision"
hook "$(bash_call "hangman run -d 'list pods' -- kubectl --context prod get pods -o json | jq .")"
allowed "hangman run's own arguments are bound for the broker, so it runs here"
hook "$(bash_call $'bash <<\'EOF\'\nkubectl --context prod get pods\nEOF')"
denied "a heredoc fed to bash is read too" 'kube context "prod"'
hook "$(bash_call 'curl -s https://grafana.internal.example.com/api/health')"
denied "a host bound for hangman is denied" "grafana.internal.example.com"

echo "== Bash: the command reaches hangman route byte for byte"
tricky=$'printf \'%s\\n\' "it\'s $HOME" \\\n  \'ünï`code`\' && echo "a\\"b" # trailing\n\n'
printf '%s' "$tricky" >"$tmp/sent"
hook "$(bash_call "$tricky")" HANGMAN_BIN="$tmp/stub/hangman" STUB_MODE=record
allowed "the tricky command is local"
if cmp -s "$tmp/sent" "$tmp/received"; then ok; else bad "hangman route got the command unchanged" "$(diff <(od -c "$tmp/sent") <(od -c "$tmp/received") | head -5)"; fi

echo "== Monitor and WebFetch"
hook "$(pre Monitor '{"command": "kubectl --context prod get pods -w", "description": "pods", "timeout_ms": 60000}')"
denied "a Monitor command is routed like Bash" 'kube context "prod"'
hook "$(pre Monitor '{"command": "tail -f /var/log/app.log", "description": "log", "timeout_ms": 60000}')"
allowed "a local Monitor command gets no decision"
hook "$(pre Monitor '{"ws": {"url": "wss://events.internal.example.com/stream"}, "description": "events", "timeout_ms": 60000}')"
denied "a Monitor WebSocket URL is routed as curl URL" "routed it as \`curl wss://events.internal.example.com/stream\`"
denied "the WebSocket reason is hangman's" "events.internal.example.com"
hook "$(pre Monitor '{"ws": {"url": "wss://example.org/stream"}, "description": "events", "timeout_ms": 60000}')"
allowed "a public WebSocket gets no decision"
hook "$(pre WebFetch '{"url": "https://grafana.internal.example.com/d/x", "prompt": "summarize"}')"
denied "a WebFetch of a host bound for hangman is denied" "WebFetch fetches its URL from here"
hook "$(pre WebFetch '{"url": "https://example.com/", "prompt": "summarize"}')"
allowed "a WebFetch of a public URL gets no decision"
hook "$(pre Read '{"file_path": "/etc/hosts"}')" HANGMAN_BIN=/nonexistent/hangman
allowed "another tool is let through without asking hangman"

echo "== fails closed"
hook "$(bash_call 'echo hi')" XDG_CONFIG_HOME="$tmp/failing"
denied "rules that fail their tests block every call" "routing is not working"
denied "the reason names the failing test" "FAIL  local    kubectl --context prod get pods"
denied "the reason tells Claude to tell the user" "Tell the user"
hook "$(bash_call 'echo hi')" XDG_CONFIG_HOME="$tmp/unreadable"
denied "a config hangman can't read blocks every call" "contxts"
hook "$(bash_call 'echo hi')" HANGMAN_BIN=/nonexistent/hangman
denied "a missing hangman blocks every call" "/nonexistent/hangman"
hook "$(bash_call 'echo hi')" HANGMAN_BIN="$tmp/stub/hangman" STUB_MODE=garbage
denied "output that isn't a decision blocks the call" "could not decide"
hook "$(bash_call 'echo hi')" HANGMAN_BIN="$tmp/stub/hangman" STUB_MODE=local-exit-1
denied "a local decision with exit 1 blocks the call" "could not decide"
hook "$(bash_call 'echo hi')" HANGMAN_BIN="$tmp/stub/hangman" STUB_MODE=hang HANGMAN_HOOK_TIMEOUT=1
denied "a hangman route that never answers blocks the call" "timed out after 1s"
hook "$(pre Bash '{"description": "no command"}')"
denied "a Bash call with no command is denied" "no command or URL"
hook "$(pre WebFetch '{"prompt": "no url"}')"
denied "a WebFetch with no URL is denied" "no command or URL"
hook '{"hook_event_name": "PreToolUse", "tool_input": {"command": "echo hi"}}'
denied "a PreToolUse event with no tool name is denied" "no tool name"
hook "not json"
blocked "input that isn't JSON exits 2" "can't handle this input"
hook '{"hook_event_name": "PostToolUse", "tool_name": "Bash"}'
blocked "an event the hook doesn't handle exits 2" "hook_event_name: PostToolUse"
hook "$(bash_call 'echo hi')" PATH="$tmp/nojq"
blocked "without jq, the hook exits 2" "jq is not installed"

echo "== SessionStart: the context"
hook "$(session_start)"
if [ "$RC" = 0 ] && [[ $OUT == "<hangman>"* ]] && [[ $OUT == *"</hangman>" ]]; then ok; else bad "the section is plain text in <hangman> tags" "exit $RC, stdout: $OUT, stderr: $ERR"; fi
if [[ $OUT == *"kube contexts: prod"* ]] && [[ $OUT == *"test note"* ]]; then ok; else bad "the section carries the rules and their notes" "$OUT"; fi
if [[ $OUT == *"waits up to 15m for the operator"* ]]; then ok; else bad "the section gives HANGMAN_WAIT" "$OUT"; fi
if [[ $OUT == *'$VARS reach CMD as plain text'* ]]; then ok; else bad "the section's text is not expanded" "$OUT"; fi
if [[ $OUT == *"(hangman tools failed: "*"run it before your first request)"* ]]; then ok; else bad "an unreachable broker is reported in place of the tools" "$OUT"; fi
hook "$(session_start)" HANGMAN_BIN="$tmp/stub/hangman" STUB_TOOLS="TOOLS kubectl v1.37"
if [[ $OUT == *$'What a request finds there (hangman tools):\nTOOLS kubectl v1.37'* ]]; then ok; else bad "the section carries hangman tools" "$OUT"; fi
if [[ $OUT != *vm-ops* && $OUT != *vm-dev* ]]; then ok; else bad "the section calls no machine vm-ops or vm-dev" "$OUT"; fi
hook "$(session_start)" HANGMAN_BIN="$tmp/stub/hangman" STUB_TOOLS="$(printf 'x%.0s' {1..20000})"
if [ "${#OUT}" -le 9000 ] && [[ $OUT == *"(left out: "* ]] && [[ $OUT == *"kube contexts: prod"* ]]; then ok; else bad "a manifest too long for the context is left out, and the rules stay" "${#OUT} characters"; fi
hook "$(session_start)" XDG_CONFIG_HOME="$tmp/failing"
if [ "$RC" = 0 ] &&
	[[ $(jq -r .systemMessage <<<"$OUT" 2>/dev/null) == "hangman: routing is broken"*"FAIL  local"* ]] &&
	[[ $(jq -r .hookSpecificOutput.additionalContext <<<"$OUT" 2>/dev/null) == *"Tell the user"*"FAIL  local"* ]]; then
	ok
else
	bad "broken rules warn the user and tell Claude that calls are blocked" "exit $RC, stdout: $OUT, stderr: $ERR"
fi

echo
if [ "$fail" -gt 0 ]; then
	echo "$fail of $((pass + fail)) checks failed"
	exit 1
fi
echo "$pass checks passed"
