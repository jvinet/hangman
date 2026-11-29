/**
 * hangman for Pi: send the bash commands that need vm-ops through hangman.
 *
 * - Before each bash tool call, `hangman route` decides from the [route]
 *   rules in ~/.config/hangman/client.toml whether the command can run here.
 *   When it can't, the call is blocked and the agent gets hangman's reason,
 *   which says how to run it with `hangman run`. When hangman route can't
 *   decide (it is missing, too old, or the config is broken), every bash call
 *   is blocked: the extension fails closed.
 * - A command that calls hangman is stopped gently. On Esc or a bash timeout
 *   it gets SIGTERM, and SIGKILL only after a grace period, so the client
 *   withdraws its pending request itself, and says so in the tool result.
 *   Pi's own bash tool sends SIGKILL at once; the client's guard withdraws
 *   the request then, and the result says nothing of it.
 * - Bash commands get HANGMAN_WAIT=15m, because Pi's bash tool has no
 *   timeout: hangman run waits for the operator instead of exiting after 90s.
 * - The system prompt gets a <hangman> section: how to use hangman, the
 *   routing rules and what vm-ops has (hangman tools).
 *
 * Install: add this file's absolute path to "extensions" in
 * ~/.pi/agent/settings.json. HANGMAN_BIN names the hangman binary (default:
 * hangman on PATH).
 */
import { spawn } from "node:child_process";
import { constants as osConstants } from "node:os";
import type { BashOperations, ExtensionAPI } from "@earendil-works/pi-coding-agent";
import {
	createBashToolDefinition,
	createLocalBashOperations,
	getShellConfig,
	isToolCallEventType,
} from "@earendil-works/pi-coding-agent";

const HANGMAN = process.env.HANGMAN_BIN || "hangman";
const WAIT = process.env.HANGMAN_WAIT || "15m";
const ROUTE_TIMEOUT_MS = 10_000;
const TOOLS_TIMEOUT_MS = 20_000;
// hangman withdraws a pending request with a 10-second deadline of its own.
const GRACE_MS = 11_000;
const CALLS_HANGMAN = /\bhangman\b/;

interface Ran {
	code: number | null;
	stdout: string;
	stderr: string;
	error?: string;
}

/** Runs hangman with args, without a shell, feeding it input. */
function hangman(args: string[], input: string, timeoutMs: number): Promise<Ran> {
	return new Promise((resolve) => {
		let stdout = "";
		let stderr = "";
		let error: string | undefined;
		const child = spawn(HANGMAN, args, { stdio: ["pipe", "pipe", "pipe"] });
		const timer = setTimeout(() => {
			error = `timed out after ${timeoutMs / 1000}s`;
			child.kill("SIGKILL");
		}, timeoutMs);
		child.stdout.on("data", (d: Buffer) => (stdout += d));
		child.stderr.on("data", (d: Buffer) => (stderr += d));
		child.stdin.on("error", () => {});
		child.on("error", (err) => (error = err.message));
		child.on("close", (code) => {
			clearTimeout(timer);
			resolve({ code, stdout, stderr, error });
		});
		child.stdin.end(input);
	});
}

function failure(r: Ran): string {
	return (r.error ?? r.stderr.trim()) || `exit ${r.code}`;
}

interface Decision {
	to: "local" | "hangman" | "blocked";
	reason?: string;
}

export default function (pi: ExtensionAPI) {
	let rules = "";
	let tools = "";
	// Set when routing can't work; every bash call is blocked with it.
	let broken = "";
	// Settings can't be read while the extension loads.
	let shellPath: string | undefined;
	const live = new Set<number>();

	pi.on("session_start", async (_event, ctx) => {
		shellPath = pi.getSettings().shellPath;
		const test = await hangman(["route", "--test"], "", ROUTE_TIMEOUT_MS);
		if (test.code !== 0) {
			broken =
				"Blocked by hangman: routing is not working, so no bash command can run until it is fixed " +
				"and Pi reloads (/reload). Tell the user. " +
				`\`${HANGMAN} route --test\` failed: ${failure(test)}\n${test.stdout}`.trimEnd();
			if (ctx.hasUI) {
				ctx.ui.notify(`hangman: routing is broken, so bash is blocked; fix it, then /reload. ${failure(test)}`, "error");
			}
			return;
		}
		const r = await hangman(["route", "--rules"], "", ROUTE_TIMEOUT_MS);
		rules = r.code === 0 ? r.stdout.trim() : `(hangman route --rules failed: ${failure(r)})`;
		const t = await hangman(["tools"], "", TOOLS_TIMEOUT_MS);
		tools = t.code === 0 ? t.stdout.trim() : `(hangman tools failed: ${failure(t)}; run it before your first request)`;
	});

	pi.on("before_agent_start", (event) => {
		event.systemPromptOptions.sections.hangman = section(rules, tools);
	});

	pi.on("tool_call", async (event) => {
		if (!isToolCallEventType("bash", event)) return;
		if (broken) return { block: true, reason: broken };
		const r = await hangman(["route", "--json", "--bash", "-"], event.input.command, ROUTE_TIMEOUT_MS);
		let d: Decision | undefined;
		if (r.code === 0 || r.code === 1) {
			try {
				d = JSON.parse(r.stdout) as Decision;
			} catch {
				d = undefined;
			}
		}
		if (!d?.to) {
			return {
				block: true,
				reason: `Blocked by hangman: hangman route could not decide where this command runs, so it was not run: ${failure(r)}`,
			};
		}
		if (d.to === "local") return;
		return { block: true, reason: d.reason ?? `Blocked by hangman: ${d.to}` };
	});

	const operations: BashOperations = {
		exec: (command, cwd, options) =>
			CALLS_HANGMAN.test(command)
				? gentleOperations(shellPath, live).exec(command, cwd, options)
				: createLocalBashOperations({ shellPath }).exec(command, cwd, options),
	};
	pi.registerTool(
		createBashToolDefinition(process.cwd(), {
			operations,
			spawnHook: (ctx) => ({ ...ctx, env: { HANGMAN_WAIT: WAIT, ...ctx.env } }),
		}),
	);

	// A `!hangman ...` the user types gets the same gentle stop.
	pi.on("user_bash", (event) =>
		CALLS_HANGMAN.test(event.command) ? { operations: gentleOperations(shellPath, live) } : undefined,
	);

	pi.on("session_shutdown", () => {
		for (const pid of live) signalGroup(pid, "SIGTERM");
	});
}

function section(rules: string, tools: string): string {
	return `Commands that need a protected environment run on another machine, not here, through hangman.
An operator reviews each request and approves or denies it, so every request waits for a person.

- Run a command there: hangman run -d 'what it is for and why' -- CMD ARG...
  There is no shell for -- CMD: globs, pipes and $VARS reach CMD as plain text.
- A pipeline, redirect or loop: hangman run -d '...' --bash - <<'EOF' ... EOF
- Keep local steps local: hangman run -d '...' -- kubectl ... -o json | jq '.items[].metadata.name'
- Send a local file with --aux FILE; it lands in the command's directory under its base name.
- hangman run waits up to ${WAIT} for the operator. Don't give it a bash tool timeout:
  that withdraws the request.
- Exit 77: denied; the hangman: line gives the operator's reason. Don't resend the same request.
  Exit 75: not finished; run hangman wait ID. Exit 64: refused before review; fix the request.
  Exit 69: the broker is unreachable.
- A bash command that has to go through hangman is blocked here before it runs, with a reason.

Routing rules:
${rules || "(not loaded)"}

What a request finds there (hangman tools):
${tools || "(not loaded)"}`;
}

function signalGroup(pid: number, signal: NodeJS.Signals): void {
	try {
		process.kill(-pid, signal);
	} catch {
		// The group is gone.
	}
}

/**
 * Bash operations that stop a command with SIGTERM, then SIGKILL after
 * GRACE_MS, so hangman can withdraw its request. Otherwise they behave like
 * Pi's local operations: the command runs in its own process group, and its
 * output streams to onData.
 */
function gentleOperations(shellPath: string | undefined, live: Set<number>): BashOperations {
	return {
		exec: (command, cwd, { onData, signal, timeout, env }) =>
			new Promise((resolve, reject) => {
				if (signal?.aborted) {
					reject(new Error("aborted"));
					return;
				}
				const shell = getShellConfig(shellPath);
				const child = spawn(shell.shell, [...shell.args, command], {
					cwd,
					detached: true,
					env: env ?? process.env,
					stdio: ["ignore", "pipe", "pipe"],
				});
				const pid = child.pid;
				if (pid) live.add(pid);
				let stopping: "aborted" | "timeout" | undefined;
				let exitCode: number | null = null;
				let exited = false;
				let settled = false;
				let idle: NodeJS.Timeout | undefined;
				let kill: NodeJS.Timeout | undefined;

				const finish = (err?: Error) => {
					if (settled) return;
					settled = true;
					clearTimeout(idle);
					clearTimeout(kill);
					clearTimeout(deadline);
					signal?.removeEventListener("abort", onAbort);
					if (pid) live.delete(pid);
					child.stdout?.destroy();
					child.stderr?.destroy();
					if (err) reject(err);
					else if (stopping === "aborted") reject(new Error("aborted"));
					else if (stopping === "timeout") reject(new Error(`timeout:${timeout}`));
					else resolve({ exitCode });
				};
				// After the shell exits, a descendant can hold the pipes open.
				// Like Pi, stop waiting once they have been quiet for a moment.
				const armIdle = () => {
					clearTimeout(idle);
					idle = setTimeout(() => finish(), 100);
				};
				const stop = (why: "aborted" | "timeout") => {
					if (stopping || settled || !pid) return;
					stopping = why;
					signalGroup(pid, "SIGTERM");
					kill = setTimeout(() => {
						signalGroup(pid, "SIGKILL");
						armIdle();
					}, GRACE_MS);
				};
				const onAbort = () => stop("aborted");
				const deadline = timeout ? setTimeout(() => stop("timeout"), timeout * 1000) : undefined;
				signal?.addEventListener("abort", onAbort, { once: true });

				const onOutput = (data: Buffer) => {
					onData(data);
					if (exited && !stopping) armIdle();
				};
				child.stdout?.on("data", onOutput);
				child.stderr?.on("data", onOutput);
				child.on("error", (err) => finish(err));
				child.on("exit", (code, sig) => {
					exited = true;
					exitCode = code ?? (sig ? 128 + (osConstants.signals[sig] ?? 0) : 1);
					// While stopping, wait for the whole command, hangman's
					// withdrawal included: "close" comes when every holder of
					// the pipes has exited.
					if (!stopping) armIdle();
				});
				child.on("close", () => finish());
			}),
	};
}
