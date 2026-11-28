---
name: hangman
description: Commands that need a protected environment (the kube contexts, cloud profiles and hosts that `hangman route --rules` lists) run on another machine through `hangman run`, after an operator approves each one, and are blocked here. Read this before the first one, and whenever a command is blocked by hangman.
---

# hangman

Commands that need a protected environment run on another machine, not here, through hangman.
An operator reviews each request and approves or denies it, so every request waits for a person.

Before the first request, run `hangman route --rules` for which commands go through hangman, and
`hangman tools` for what a request finds where it runs.

- Run a command there: hangman run -d 'what it is for and why' -- CMD ARG...
  There is no shell for -- CMD: globs, pipes and $VARS reach CMD as plain text.
- A pipeline, redirect or loop: hangman run -d '...' --bash - <<'EOF' ... EOF
- Keep local steps local: hangman run -d '...' -- kubectl ... -o json | jq '.items[].metadata.name'
- Send a local file with --aux FILE; it lands in the command's directory under its base name.
- hangman run waits for the operator for up to 15 minutes, unless HANGMAN_WAIT says otherwise.
  When the bash call reaches its timeout first, the command continues as a background task:
  wait for it with task_wait, and don't send the request again.
- To give up on a request, kill its task with task_wait's kill: that withdraws it. In a
  one-shot run (hax -p), don't give your final answer with one still running: the run's end
  kills it without the withdrawal, and the request stays in the operator's queue.
- Exit 77: denied; the hangman: line gives the operator's reason. Don't resend the same request.
  Exit 75: not finished; run hangman wait ID. Exit 64: refused before review; fix the request.
  Exit 69: the broker is unreachable.
- A command that has to go through hangman is not run here: it exits 126, with a reason that
  starts "Blocked by hangman".

The blocking is done by the shell your bash commands run in, hangman-bash: it is the Command
shell under Environment. If another shell is named there, nothing is blocked: tell the user
before you run a command that needs a protected environment.
