/**
 * hangman for OpenCode: send the shell commands and web fetches that need
 * vm-ops through hangman.
 *
 * - Before each shell tool call, `hangman route` decides from the [route]
 *   rules in ~/.config/hangman/client.toml whether the command can run here.
 *   When it can't, the call fails before it runs, and the agent gets
 *   hangman's reason, which says how to run it with `hangman run`. The hook
 *   sees every shell call: the agent's, a subagent's, and one made from code
 *   mode's execute tool.
 * - A web fetch, by the webfetch tool or by fetch() in code mode, reaches its
 *   URL from here. When OpenCode checks the fetch's permission, the plugin
 *   routes the URL as `curl URL`, and denies the fetch when it has to go
 *   through hangman.
 * - It fails closed: `hangman route --test` runs before every decision, and
 *   when it fails, or hangman route can't decide, the call is refused, and the
 *   agent is told why. OpenCode keeps plugins loaded in a long-lived server,
 *   so the tests run each time, and a fixed config works at once.
 * - Shell commands get HANGMAN_WAIT=15m, unless it is set: OpenCode moves a
 *   command that reaches its timeout to the background, and tells the agent
 *   when it finishes, so hangman run waits for the operator instead of
 *   exiting 75 after 90s.
 * - Each session's system prompt gets a <hangman> section: how to use hangman,
 *   the routing rules and what vm-ops has (hangman tools).
 *
 * When a plugin fails to load, OpenCode runs without it, and says so in its
 * log at most: nothing is routed then. The README's "OpenCode" section has a
 * backstop for that.
 *
 * Install: link this directory as ~/.config/opencode/plugins/hangman, then
 * restart OpenCode's background server. HANGMAN_BIN names the hangman binary
 * (default: hangman on the server's PATH).
 */
import { spawn } from "node:child_process";

const HANGMAN = process.env.HANGMAN_BIN || "hangman";
const WAIT = process.env.HANGMAN_WAIT || "15m";
const ROUTE_TIMEOUT_MS = 10_000;
const TOOLS_TIMEOUT_MS = 20_000;
// The tools that run a shell command. OpenCode 2.4 has one, "shell";
// "bash", its name in OpenCode 1, is here in case it comes back.
const SHELL_TOOLS = new Set(["shell", "bash"]);
// OpenCode asks for the system prompt before every model call, so each
// session's section is kept, for this many of the latest sessions.
const MAX_SESSIONS = 256;

// The parts of OpenCode's hook events this plugin reads and sets, as
// OpenCode 2.4.3 passes them.
interface ToolCall {
	tool: string;
	input?: { command?: unknown };
}
interface ShellCreate {
	env?: Record<string, string | undefined>;
}
interface Permission {
	action: string;
	resources?: string[];
	effect: string;
	message?: string;
}
interface Context {
	sessionID: string;
	system: { type: "text"; text: string }[];
}
interface Hooks {
	tool: { hook(name: "execute.before", fn: (e: ToolCall) => Promise<void>): Promise<unknown> };
	shell: { hook(name: "create.before", fn: (e: ShellCreate) => void): Promise<unknown> };
	permission: { hook(name: "evaluate", fn: (e: Permission) => Promise<void>): Promise<unknown> };
	session: { hook(name: "context", fn: (e: Context) => Promise<void>): Promise<unknown> };
}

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

/**
 * Runs the rules' own tests ([route.tests]). It returns "" when they pass,
 * and otherwise the lines that say why.
 */
async function brokenRules(): Promise<string> {
	const r = await hangman(["route", "--test"], "", ROUTE_TIMEOUT_MS);
	if (r.code === 0 && !r.error) return "";
	const lines = `${r.stdout}\n${r.stderr}`.split("\n").filter((l) => l.trim() !== "" && !l.startsWith("ok "));
	if (r.error) lines.push(`hangman route --test: ${r.error}`);
	return lines.join("\n") || `hangman route --test failed (exit ${r.code}) and printed nothing`;
}

const BROKEN =
	"Blocked by hangman: routing is not working, so no shell command and no web fetch can run " +
	`until it is fixed. Tell the user. \`${HANGMAN} route --test\` failed:`;

interface Decision {
	to?: string;
	reason?: string;
}

/**
 * Asks hangman route where a command runs. It returns undefined when it runs
 * here, and otherwise the reason it can't, which is written for the agent.
 */
async function refusal(args: string[], input: string): Promise<string | undefined> {
	const r = await hangman(["route", "--json", ...args], input, ROUTE_TIMEOUT_MS);
	let d: Decision | undefined;
	if ((r.code === 0 || r.code === 1) && !r.error) {
		try {
			d = JSON.parse(r.stdout) as Decision;
		} catch {
			d = undefined;
		}
	}
	if (r.code === 0 && d?.to === "local") return undefined;
	if (d?.to === "hangman" || d?.to === "blocked") return d.reason || `Blocked by hangman: ${d.to}`;
	return `Blocked by hangman: hangman route could not decide where this runs, so it was not run: ${failure(r)}`;
}

/** The <hangman> section for a session's system prompt, and whether routing works. */
async function buildSection(): Promise<{ text: string; broken: boolean }> {
	const broken = await brokenRules();
	if (broken) {
		return {
			broken: true,
			text: `<hangman>
hangman routing is not working: \`${HANGMAN} route --test\` failed, so every shell command and every web fetch is blocked until the user fixes it. Tell the user.
${broken}
</hangman>`,
		};
	}
	const r = await hangman(["route", "--rules"], "", ROUTE_TIMEOUT_MS);
	const rules = r.code === 0 && !r.error ? r.stdout.trim() : `(hangman route --rules failed: ${failure(r)})`;
	const t = await hangman(["tools"], "", TOOLS_TIMEOUT_MS);
	const tools =
		t.code === 0 && !t.error ? t.stdout.trim() : `(hangman tools failed: ${failure(t)}; run it before your first request)`;
	return { broken: false, text: section(rules, tools) };
}

function section(rules: string, tools: string): string {
	return `<hangman>
Commands that need a protected environment run on another machine, not here, through hangman.
An operator reviews each request and approves or denies it, so every request waits for a person.

- Run a command there: hangman run -d 'what it is for and why' -- CMD ARG...
  There is no shell for -- CMD: globs, pipes and $VARS reach CMD as plain text.
- A pipeline, redirect or loop: hangman run -d '...' --bash - <<'EOF' ... EOF
- Keep local steps local: hangman run -d '...' -- kubectl ... -o json | jq '.items[].metadata.name'
- Send a local file with --aux FILE; it lands in the command's directory under its base name.
- hangman run waits up to ${WAIT} for the operator. When the shell call reaches its timeout first,
  OpenCode moves it to the background and tells you when it finishes: wait for that, and
  don't send the request again. With background: true, give it no timeout: a background
  command's timeout stops it, and that withdraws the request.
- Exit 77: denied; the hangman: line gives the operator's reason. Don't resend the same request.
  Exit 75: not finished; run hangman wait ID. Exit 64: refused before review; fix the request.
  Exit 69: the broker is unreachable.
- A shell command or a web fetch that has to go through hangman is blocked here before it runs,
  with a reason.

Routing rules:
${rules}

What a request finds there (hangman tools):
${tools}
</hangman>`;
}

export default {
	id: "hangman",
	async setup(ctx: Hooks) {
		await ctx.tool.hook("execute.before", async (e) => {
			if (!SHELL_TOOLS.has(e.tool)) return;
			const command = e.input?.command;
			if (typeof command !== "string") {
				throw new Error(`Blocked by hangman: this ${e.tool} call has no command for hangman route to read.`);
			}
			const broken = await brokenRules();
			if (broken) throw new Error(`${BROKEN}\n${broken}`);
			const why = await refusal(["--bash", "-"], command);
			if (why) throw new Error(why);
		});

		await ctx.permission.hook("evaluate", async (e) => {
			if (e.action !== "webfetch" || e.effect === "deny") return;
			const deny = (message: string) => {
				e.effect = "deny";
				e.message = message;
			};
			const urls = e.resources ?? [];
			if (urls.length === 0) {
				deny("Blocked by hangman: this web fetch has no URL for hangman route to read.");
				return;
			}
			const broken = await brokenRules();
			if (broken) {
				deny(`${BROKEN}\n${broken}`);
				return;
			}
			for (const url of urls) {
				const why = await refusal(["--", "curl", url], "");
				if (why) {
					deny(`OpenCode fetches this URL from here, so hangman routed it as \`curl ${url}\`.\n${why}`);
					return;
				}
			}
		});

		await ctx.shell.hook("create.before", (e) => {
			if (e.env && !e.env.HANGMAN_WAIT) e.env.HANGMAN_WAIT = WAIT;
		});

		const sections = new Map<string, Promise<{ text: string; broken: boolean }>>();
		await ctx.session.hook("context", async (e) => {
			let s = sections.get(e.sessionID);
			if (!s) {
				s = buildSection();
				sections.set(e.sessionID, s);
				for (const old of sections.keys()) {
					if (sections.size <= MAX_SESSIONS) break;
					sections.delete(old);
				}
			}
			const { text, broken } = await s;
			// Until the rules pass, each model call checks them again.
			if (broken) sections.delete(e.sessionID);
			e.system.push({ type: "text", text });
		});
	},
};
