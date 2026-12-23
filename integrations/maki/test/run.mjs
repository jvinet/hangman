// End-to-end test of integrations/maki in a real maki: the plugin, and its
// backstop, hax's shell as BASH_ENV. A stub model on localhost scripts the
// tool calls, a fake broker stands in for vm-ops, and a local server stands in
// for a host only vm-ops reaches, so nothing reaches a model, the real broker
// or the network. Each case runs one prompt (`maki -p`) with config, data,
// state and cache directories of its own, and waits for a state (a request the
// broker saw, the run's end), never for an interval. A few cases run at a time.
//
//   node integrations/maki/test/run.mjs   (make test-maki builds hangman first)
//
// MAKI_BIN names the maki binary (default: maki on PATH); HANGMAN_TEST_BIN
// the hangman binary (default: dist/hangman).
import { spawn, spawnSync } from "node:child_process";
import fs from "node:fs";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const here = path.dirname(fileURLToPath(import.meta.url));
const repo = path.resolve(here, "../../..");
const pluginDir = path.resolve(here, "..");
const backstop = path.join(repo, "integrations/hax/hangman-bash");
const hangmanBin = process.env.HANGMAN_TEST_BIN || path.join(repo, "dist/hangman");
const makiBin = process.env.MAKI_BIN || "maki";
const CASE_DEADLINE_MS = 60_000;
const AT_ONCE = 4;

if (!fs.existsSync(hangmanBin)) {
	console.error(`no hangman binary at ${hangmanBin}: run make build, or set HANGMAN_TEST_BIN`);
	process.exit(1);
}

const rules = `
[[route.rule]]
to       = "hangman"
contexts = ["prod"]
hosts    = ["*.internal.example.com", "localhost"]
note     = "test note"

[route.require]
context = ["kubectl"]

[route.tests]
hangman = ["kubectl --context prod get pods", "curl http://localhost:1/"]
local   = ["echo hi"]
blocked = ["kubectl get pods"]
`;

/** A list that can be waited on: until(pred) resolves once pred(items) holds. */
function watched() {
	const items = [];
	const watchers = new Set();
	return {
		items,
		push(x) {
			items.push(x);
			for (const w of [...watchers]) w();
		},
		until: (pred) =>
			new Promise((resolve) => {
				const check = () => {
					if (pred(items)) {
						watchers.delete(check);
						resolve();
					}
				};
				watchers.add(check);
				check();
			}),
	};
}

/** The text of a message's content: a string, or a list of parts. */
const text = (m) => (typeof m.content === "string" ? m.content : (m.content ?? []).map((c) => c.text ?? "").join(""));
const texts = (body, role) => (body?.messages ?? []).filter((m) => m.role === role).map(text);

/** Starts an HTTP server on localhost; resolves to its port and close(). */
function listen(server) {
	const sockets = new Set();
	server.on("connection", (s) => {
		sockets.add(s);
		s.on("close", () => sockets.delete(s));
	});
	return new Promise((resolve) =>
		server.listen(0, "127.0.0.1", () =>
			resolve({
				port: server.address().port,
				close: () => {
					for (const s of sockets) s.destroy();
					server.close();
				},
			}),
		),
	);
}

/**
 * An OpenAI-compatible chat completions endpoint that plays a script. The
 * first user message that has one holds it, {"steps":[{"tool","args"}]}, and
 * step i answers a request that holds i assistant messages; past the last
 * step, the model says "done". Subagents read their script from their prompt.
 */
async function stubModel() {
	const requests = [];
	const script = (body) => {
		for (const t of texts(body, "user")) {
			const i = t.indexOf('{"steps"');
			if (i >= 0) return JSON.parse(t.slice(i, t.lastIndexOf("}") + 1)).steps;
		}
		return [];
	};
	const server = http.createServer((req, res) => {
		let raw = "";
		req.on("data", (c) => (raw += c));
		req.on("end", () => {
			if (!req.url.endsWith("/chat/completions")) {
				res.statusCode = 404;
				res.end("{}");
				return;
			}
			const body = JSON.parse(raw);
			requests.push(body);
			const turn = texts(body, "assistant").length;
			const step = body.tools?.length ? script(body)[turn] : undefined;
			const base = { id: "chatcmpl-stub", object: "chat.completion.chunk", created: 0, model: body.model ?? "stub" };
			const call = step && { index: 0, id: `call_${turn}`, type: "function", function: { name: step.tool, arguments: JSON.stringify(step.args) } };
			const delta = step ? { role: "assistant", tool_calls: [call] } : { role: "assistant", content: "done" };
			const usage = { prompt_tokens: 1, completion_tokens: 1, total_tokens: 2 };
			res.setHeader("Content-Type", "text/event-stream");
			for (const chunk of [
				{ ...base, choices: [{ index: 0, delta, finish_reason: null }] },
				{ ...base, choices: [{ index: 0, delta: {}, finish_reason: step ? "tool_calls" : "stop" }], usage },
			]) {
				res.write(`data: ${JSON.stringify(chunk)}\n\n`);
			}
			res.end("data: [DONE]\n\n");
		});
	});
	return { requests, ...(await listen(server)) };
}

/**
 * A broker that records what it gets. A request stays pending: a long-poll is
 * answered when its wait is up, as the real broker does, or at once with
 * answer, a request's final state, when there is one. tools is the manifest:
 * none by default, and null for a broker that never sends it.
 */
async function fakeBroker(answer, tools) {
	const calls = watched();
	const posts = [];
	const server = http.createServer((req, res) => {
		let body = "";
		req.on("data", (c) => (body += c));
		req.on("end", () => {
			const url = new URL(req.url, "http://broker");
			const id = url.pathname.split("/").pop();
			const reply = (status, x) => {
				res.statusCode = status;
				res.setHeader("Content-Type", "application/json");
				res.end(JSON.stringify(x));
			};
			if (req.method === "POST") {
				const r = JSON.parse(body);
				posts.push(r);
				reply(202, { id: r.id, status: "pending", code: "TEST" });
			} else if (req.method === "DELETE") {
				reply(200, { id, status: "canceled" });
			} else if (url.pathname === "/v1/tools") {
				if (tools) reply(200, tools);
				else if (tools === undefined) reply(503, { error: "no manifest in this test" });
			} else if (answer) {
				reply(200, { id, ...answer });
			} else {
				const wait = Number(url.searchParams.get("wait")) * 1000;
				setTimeout(() => reply(200, { id, status: "pending", code: "TEST" }), wait).unref();
			}
			calls.push(`${req.method} ${url.pathname.replace(/[0-9a-f-]{36}$/, "ID")}`);
		});
	});
	return { calls, posts, ...(await listen(server)) };
}

/** A server standing in for a host only vm-ops reaches: it counts connections. */
async function internalHost() {
	const server = http.createServer((_req, res) => res.end("internal"));
	let hits = 0;
	server.on("connection", () => hits++);
	const s = await listen(server);
	return { ...s, url: `http://localhost:${s.port}/secret`, hits: () => hits };
}

/** Kills what still runs in a case's directory: a client whose maki was killed. */
function killLeftovers(dir) {
	if (!fs.existsSync("/proc/self/cwd")) return;
	for (const pid of fs.readdirSync("/proc").filter((p) => /^\d+$/.test(p))) {
		try {
			if (fs.readlinkSync(`/proc/${pid}/cwd`).startsWith(dir)) process.kill(Number(pid), "SIGKILL");
		} catch {}
	}
}

/** Writes text to a file, its directory included. */
function write(file, body, mode) {
	fs.mkdirSync(path.dirname(file), { recursive: true });
	fs.writeFileSync(file, body, { mode });
}

/**
 * Runs one prompt in maki, with the stub model making the steps: a list, or a
 * function of the internal host that returns one. plugin: what the package
 * link points at; shell: what BASH_ENV names in maki's .env; either can be
 * null, to leave that part out. args, env: more for maki; answer: the
 * broker's, to every long-poll; tools: its manifest; hangman: a script to run
 * as HANGMAN_BIN; bin: more programs for its PATH, by name, as scripts; other:
 * the Lua of a package that loads before the plugin;
 * during: what to do while the prompt runs; after: what to wait for once maki
 * has exited.
 */
async function runMaki({ name, steps, config = rules, plugin = pluginDir, shell = backstop, args = [], env = {}, answer, tools, hangman, bin = {}, other, during, after }) {
	const tmp = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), "hangman-maki-test-")));
	const model = await stubModel();
	const broker = await fakeBroker(answer, tools);
	const internal = await internalHost();
	const at = (...p) => path.join(tmp, ...p);
	let child;
	let timer;
	try {
		fs.mkdirSync(at("project"));
		fs.mkdirSync(at("bin"));
		fs.symlinkSync(hangmanBin, at("bin/hangman"));
		// A kubectl that says so if it ever runs here.
		write(at("bin/kubectl"), `#!/bin/sh\necho ran > "${tmp}/kubectl-ran"\necho "stub kubectl $*"\n`, 0o755);
		for (const [name, body] of Object.entries(bin)) write(at("bin", name), body, 0o755);
		write(at("config/hangman/client.toml"), `url = "http://127.0.0.1:${broker.port}"\n${config}`);
		write(
			at("config/maki/providers.toml"),
			`[stub]\nprotocol = "openai"\nbase_url = "http://127.0.0.1:${model.port}/v1"\napi_key = "x"\n` +
				`[[stub.models]]\nid = "stub"\ncontext_window = 200000\nmax_output_tokens = 1000\n`,
		);
		write(at("config/maki/permissions.toml"), "[bash]\nallow = true\n[webfetch]\nallow = true\n");
		// maki's own guard refuses private addresses; without it, a fetch of the internal host connects.
		write(at("config/maki/init.lua"), 'maki.setup({ net = { allowed_private_hosts = { "localhost" } } })\n');
		if (shell) write(at("config/maki/.env"), `BASH_ENV=${shell}\n`);
		fs.mkdirSync(at("data/maki/site/pack/hangman/start"), { recursive: true });
		if (plugin) fs.symlinkSync(plugin, at("data/maki/site/pack/hangman/start/hangman"));
		if (hangman) write(at("hangman-stub"), hangman, 0o755);
		if (other) {
			write(at("data/maki/site/pack/a-first/start/other/plugin.toml"), "[permissions]\nrun = true\nnet = true\nsession_read = true\nsession_write = true\n");
			write(at("data/maki/site/pack/a-first/start/other/plugin/other.lua"), other);
		}

		const script = JSON.stringify({ steps: typeof steps === "function" ? steps(internal) : steps });
		// Only what maki needs of the caller's environment: it can hold keys, and another harness's variables.
		const mine = Object.fromEntries(["LANG", "LC_ALL", "TERM", "USER", "LOGNAME", "SHELL", "TZ"].filter((k) => process.env[k]).map((k) => [k, process.env[k]]));
		child = spawn(makiBin, ["-p", "-m", "stub/stub", ...args, script], {
			cwd: at("project"),
			env: {
				...mine,
				HOME: tmp,
				PATH: `${at("bin")}:${process.env.PATH}`,
				XDG_CONFIG_HOME: at("config"),
				XDG_DATA_HOME: at("data"),
				XDG_STATE_HOME: at("state"),
				XDG_CACHE_HOME: at("cache"),
				...(hangman ? { HANGMAN_BIN: at("hangman-stub") } : {}),
				...env,
			},
			stdio: ["ignore", "ignore", "pipe"],
		});
		let stderr = "";
		child.stderr.on("data", (d) => (stderr += d));
		const exited = new Promise((resolve, reject) => {
			child.on("error", reject);
			child.on("close", resolve);
		});
		const deadline = new Promise((_, reject) => {
			timer = setTimeout(() => reject(new Error(`${name}: not finished within ${CASE_DEADLINE_MS / 1000}s\n${stderr}`)), CASE_DEADLINE_MS);
		});
		const work = (async () => {
			if (during) await Promise.race([during({ broker, child }), exited]);
			const code = await exited;
			if (after) await after({ broker });
			return code;
		})();
		const code = await Promise.race([work, deadline]);
		// The main agent's requests offer the task tool, and a subagent's don't.
		const agents = model.requests.filter((b) => b.tools?.length);
		const main = agents.filter((b) => b.tools.some((t) => t.function.name === "task"));
		const subs = agents.filter((b) => !main.includes(b));
		return {
			code,
			results: texts(main.at(-1), "tool"),
			system: texts(main[0], "system").join("\n"),
			subs: subs.map((b) => ({ system: texts(b, "system").join("\n"), results: texts(b, "tool") })),
			calls: [...broker.calls.items],
			posts: broker.posts,
			kubectlRan: fs.existsSync(at("kubectl-ran")),
			fetched: internal.hits(),
			stderr,
		};
	} finally {
		clearTimeout(timer);
		if (child?.exitCode === null && child.signalCode === null) child.kill("SIGKILL");
		killLeftovers(tmp);
		model.close();
		broker.close();
		internal.close();
		fs.rmSync(tmp, { recursive: true, force: true });
	}
}

const prodCall = "kubectl --context prod get pods";
const pendingRun = `hangman run -d 'e2e test' -- ${prodCall}`;
const prodReason = 'kube context "prod" (route rule 1)';
const bash = (command, more = {}) => ({ tool: "bash", args: { command, ...more } });
const code = (source, more = {}) => ({ tool: "code_execution", args: { code: source, ...more } });
const task = (type, steps) => ({ tool: "task", args: { description: "e2e", subagent_type: type, prompt: JSON.stringify({ steps }) } });
const submitted = (r) => r.calls.includes("POST /v1/requests");
const withdrawn = (r) => r.calls.includes("DELETE /v1/requests/ID");
const show = (x) => JSON.stringify(x);

const cases = [
	{
		name: "a bash command that names a target bound for hangman is blocked before it runs",
		steps: [bash(`${prodCall} | head -1`)],
		check: (r) => [
			[r.results[0]?.startsWith("Blocked by hangman:") && r.results[0].includes(prodReason), `the reason names the target and the rule: ${r.results[0]}`],
			[r.results[0]?.includes("Note: test note"), "the reason carries the rule's note"],
			// Both of its examples. The agent runs what it is told to.
			[r.results[0]?.split("hangman run --wait 15m -d '").length === 3 && !r.results[0].includes("hangman run -d"), `the reason says to wait 15 minutes: ${r.results[0]}`],
			[!r.kubectlRan, "kubectl did not run here"],
			[!submitted(r), "nothing was submitted to the broker"],
			[!/vm-(ops|dev)/.test(r.results[0]), "the reason calls no machine vm-ops or vm-dev"],
		],
	},
	{
		name: "a local command runs, labeled for the operator, and the system prompt has the section",
		steps: [bash("echo local-ok; exit 3"), bash('echo "wait=$HANGMAN_WAIT harness=$HANGMAN_HARNESS"')],
		check: (r) => [
			[r.results[0] === "local-ok\nExit code: 3", `echo ran: ${show(r.results[0])}`],
			[r.results[1] === "wait= harness=maki", `env: ${show(r.results[1])}`],
			[r.system.includes("Routing rules:") && r.system.includes("kube contexts: prod"), "the system prompt has the rules"],
			[r.system.includes("hangman run --wait 15m -d") && r.system.includes("hangman wait ID --wait 15m"), "the system prompt says how to use hangman, and to wait 15 minutes"],
			[!r.system.includes("hangman run -d"), "each of its examples does"],
			[r.system.split("<hangman>").length === 2, "the section is in the system prompt once"],
			// maki asks for it twice, for the main agent and for subagents.
			[r.calls.filter((c) => c === "GET /v1/tools").length === 1, `it was built once: ${r.calls}`],
			[!/vm-(ops|dev)/.test(r.system), "the system prompt calls no machine vm-ops or vm-dev"],
		],
	},
	{
		name: "a kubectl call with no --context is blocked",
		steps: [bash("kubectl get pods")],
		check: (r) => [
			[r.results[0]?.includes("kubectl names no kube context"), r.results[0]],
			[!r.kubectlRan, "kubectl did not run here"],
		],
	},
	{
		name: "a webfetch of a host bound for hangman is denied before it connects",
		steps: (internal) => [{ tool: "webfetch", args: { url: internal.url } }],
		check: (r) => [
			[r.results[0]?.includes("so hangman routed it as `curl http://localhost:"), `the model was told the URL was routed as curl: ${r.results[0]}`],
			[r.results[0]?.includes("(route rule 1)"), "the reason names the rule"],
			[r.results[0]?.includes("hangman run --wait 15m -d") && !r.results[0].includes("hangman run -d"), "the reason says to wait 15 minutes"],
			[r.fetched === 0, `nothing connected to the host: ${r.fetched}`],
		],
	},
	{
		name: "calls made by batch and from code are routed too",
		steps: (internal) => [
			{ tool: "batch", args: { tool_calls: [{ tool: "bash", parameters: { command: prodCall } }] } },
			code(`print(await bash(command=${show(prodCall)}))`),
			code(`print(await webfetch(url=${show(internal.url)}))`),
		],
		check: (r) => [
			[r.results[0]?.includes(prodReason), `batch got the reason: ${r.results[0]}`],
			[r.results[1]?.includes(prodReason), `the code got the reason: ${r.results[1]}`],
			[r.results[2]?.includes("so hangman routed it as `curl http://localhost:"), `the code's fetch was denied: ${r.results[2]}`],
			[!r.kubectlRan && r.fetched === 0, "neither kubectl nor the fetch ran here"],
		],
	},
	{
		name: "a subagent's commands are routed, and its system prompt has the section, whichever its type",
		steps: [task("general", [bash(prodCall)]), task("research", [bash(prodCall)])],
		check: (r) => [
			[r.subs.length === 4, `two subagents ran, two model calls each: ${r.subs.length}`],
			[[1, 3].every((i) => r.subs[i]?.results[0]?.includes(prodReason)), `both got the reason: ${show(r.subs.map((s) => s.results))}`],
			[r.subs.every((s) => s.system.split("<hangman>").length === 2), "each has the section, once"],
			[!r.kubectlRan, "kubectl did not run here"],
		],
	},
	{
		// maki would stop the call after a second, with SIGKILL. The client's own
		// limit ends it instead, and its exit status says how to go on.
		name: "a hangman run and a hangman wait each outlast the timeout the model gave them, and end by themselves",
		steps: [bash(pendingRun.replace("run", "run --wait 2s"), { timeout: 1 }), bash("hangman wait 0198c0de-0000-7000-8000-000000000000 --wait 2s", { timeout: 1 })],
		check: (r) => [
			...[0, 1].map((i) => [/is not finished; run: hangman wait \S+\nExit code: 75$/.test(r.results[i]), `the client gave up on its own: ${r.results[i]}`]),
			[submitted(r) && !withdrawn(r), `the request is still there to wait for: ${r.calls}`],
		],
	},
	{
		name: "a hangman run gets the operator's answer, and names maki to the operator",
		answer: { status: "denied", reason: "test denial" },
		steps: [bash(pendingRun)],
		check: (r) => [
			[r.results[0]?.endsWith("hangman: denied: test denial\nExit code: 77"), `the model got the denial: ${r.results[0]}`],
			[r.posts[0]?.session?.harness === "maki" && r.posts[0].session.name === "project", `the request's label: ${show(r.posts[0]?.session)}`],
		],
	},
	{
		name: "a hangman run from code is refused, since code_execution would stop it",
		steps: [code(`print(await bash(command=${show(pendingRun)}))`)],
		check: (r) => [
			[r.results[0]?.includes("Call the bash tool directly."), `the model was told what to do: ${r.results[0]}`],
			[!submitted(r), `nothing was submitted: ${r.calls}`],
		],
	},
	{
		// The sleep never ends: what stops it is the timeout the model gave.
		name: "a command that only mentions hangman run keeps its timeout, and runs from code",
		steps: [bash("echo 'docs: hangman run'; exec sleep infinity", { timeout: 1 }), code(`print(await bash(command="echo 'hangman run' | grep -c 'hangman run'"))`)],
		check: (r) => [
			[/timed out after 1s/.test(r.results[0]), `maki stopped it at its timeout: ${r.results[0]}`],
			[r.results[1]?.trim() === "1", `the code's command ran: ${r.results[1]}`],
		],
	},
	{
		name: "a hangman that can't say which commands wait blocks every bash call",
		shell: null,
		hangman: `#!/bin/sh\n[ "$2" = --json ] && { echo '{"to": "local"}'; exit 0; }\nexec "${hangmanBin}" "$@"\n`,
		steps: [bash("kubectl version --client")],
		check: (r) => [
			[r.results[0]?.includes("is older than its maki plugin"), `the model was told: ${r.results[0]}`],
			[!r.kubectlRan, "the command did not run"],
		],
	},
	{
		name: "a broken routing config blocks every bash call and web fetch",
		config: `${rules}\n[route.extra]\nx = 1\n`,
		steps: (internal) => [bash("echo hi"), { tool: "webfetch", args: { url: internal.url } }],
		check: (r) => [
			[r.results.length === 2 && r.results.every((t) => t.includes("routing is not working")), `each says routing is not working: ${show(r.results)}`],
			[r.results[0]?.includes("unknown setting route.extra"), "the reason says what is wrong"],
			[r.system.includes("hangman routing was not working when this section was written"), "the system prompt says routing was broken"],
			[r.system.includes("Once a command runs, it is fixed") && r.system.includes("hangman run --wait 15m -d"), "it says what to do once it is fixed, since maki may never ask for it again"],
			[!/vm-(ops|dev)/.test(r.results.join("") + r.system), "nothing the model got calls a machine vm-ops or vm-dev"],
			[r.fetched === 0, `nothing connected to the host: ${r.fetched}`],
		],
	},
	{
		// maki asks for the main agent's section first, then for the subagents'.
		name: "a section built while routing was broken is built again the next time maki asks",
		hangman: `#!/bin/sh\n[ "$2" = --test ] && [ ! -e "$0.failed" ] && { : > "$0.failed"; echo "broken for now"; exit 1; }\nexec "${hangmanBin}" "$@"\n`,
		steps: [task("research", [])],
		check: (r) => [
			[r.system.includes("broken for now"), "the first section says routing was broken"],
			[r.subs[0]?.system.includes("Routing rules:") && !r.subs[0].system.includes("broken for now"), `the next has the rules: ${r.subs[0]?.system.split("<hangman>")[1]}`],
		],
	},
	{
		name: "the layers below the plugin's still run: it routes the input they leave, and passes on their denial",
		other: `maki.api.set_slot("tool.bash.input", function(prev, input, ctx)
	if input.command == "echo change-me" then input.command = "${prodCall}" end
	if input.command == "echo replace-me" then return { command = "${prodCall}" } end
	if input.command == "echo deny-me" then return nil, "denied by the layer below" end
	return prev(input, ctx)
end)
`,
		steps: [bash("echo change-me"), bash("echo deny-me"), bash("echo replace-me")],
		check: (r) => [
			[r.results[0]?.includes(prodReason) && !r.kubectlRan, `the changed command was routed: ${r.results[0]}`],
			[r.results[1]?.includes("denied by the layer below"), `the other denial reached the model: ${r.results[1]}`],
			[r.results[2]?.includes(prodReason) && !r.results[2].endsWith("Exit code: 126"), `the plugin routed the new input that the layer returned: ${r.results[2]}`],
		],
	},
	{
		name: "without hangman, the plugin blocks every bash call",
		shell: null,
		env: { HANGMAN_BIN: "/nonexistent/hangman" },
		steps: [bash("echo hi")],
		check: (r) => [[r.results[0]?.includes("routing is not working") && r.results[0].includes("No such file"), r.results[0]]],
	},
	{
		// maki runs a call whose layer hasn't answered after 60 s, more than the
		// plugin ever gives hangman. From code a layer has the script's timeout,
		// and then the call ends, with nothing to say why: 8 s here, less than the
		// 10 s that hangman gets otherwise.
		name: "a hangman route that never answers blocks the command before maki stops waiting for the plugin",
		shell: null,
		// The calls after the one that hangs wait until that one is gone.
		hangman: `#!/bin/sh
[ "$2" = --json ] && [ ! -e "$0.pid" ] && { echo $$ > "$0.pid"; exec sleep 1000; }
while [ -e "$0.pid" ] && kill -0 "$(cat "$0.pid")" 2>/dev/null; do sleep 0.05; done
exec "${hangmanBin}" "$@"
`,
		steps: [
			code(`print(await bash(command=${show(prodCall)}))`, { timeout: 8 }),
			bash("echo gone"),
		],
		check: (r) => [
			[r.results[0]?.includes("could not decide where this runs") && r.results[0].includes("stopped after"), `the model was told: ${r.results[0]}`],
			[!r.kubectlRan, "kubectl did not run here"],
			[r.results[1] === "gone", `that hangman route was stopped: ${r.results[1]}`],
		],
	},
	{
		name: "a decision hangman route didn't make blocks the command",
		shell: null,
		hangman: `#!/bin/sh\n[ "$2" = --json ] && { echo '{"to": "local"}'; exit 1; }\nexec "${hangmanBin}" "$@"\n`,
		steps: [bash(prodCall)],
		check: (r) => [
			[r.results[0]?.includes("could not decide where this runs"), r.results[0]],
			[!r.kubectlRan, "kubectl did not run here"],
		],
	},
	{
		// maki runs a call when its layer throws, as joining this reason to text
		// does, and when a layer denies with anything but text.
		name: "an answer the plugin can't use denies the call",
		shell: null,
		hangman: `#!/bin/sh\n[ "$2" = --json ] && { echo '{"to": "blocked", "reason": {"not": "text"}}'; exit 1; }\nexec "${hangmanBin}" "$@"\n`,
		steps: (internal) => [bash(prodCall), { tool: "webfetch", args: { url: internal.url } }],
		check: (r) => [
			[!r.kubectlRan, `kubectl did not run here: ${r.results[0]}`],
			[r.results[1]?.includes("its maki plugin failed"), `the model was told: ${r.results[1]}`],
			[r.fetched === 0, `nothing connected to the host: ${r.fetched}`],
		],
	},
	{
		name: "the plugin alone blocks the command",
		shell: null,
		steps: [bash(prodCall)],
		check: (r) => [
			[r.results[0]?.includes(prodReason), r.results[0]],
			[!r.kubectlRan, "kubectl did not run here"],
		],
	},
	{
		// Its reason gives no --wait: with no plugin to raise maki's timeout, a long
		// wait would be cut short.
		name: "the backstop blocks the command when plugins are off, and labels requests maki",
		args: ["--no-plugins"],
		answer: { status: "denied", reason: "test denial" },
		steps: [bash(prodCall), bash(pendingRun)],
		check: (r) => [
			[r.results[0]?.includes(prodReason) && r.results[0].endsWith("Exit code: 126"), `the model got the reason: ${r.results[0]}`],
			[r.results[0]?.includes("hangman run -d") && !r.results[0].includes("--wait"), `the reason says nothing of a longer wait: ${r.results[0]}`],
			[!r.kubectlRan, "kubectl did not run here"],
			[r.results[1]?.includes("denied: test denial"), `hangman run ran, and was denied: ${r.results[1]}`],
			[r.posts[0]?.session?.harness === "maki", `the request's label: ${show(r.posts[0]?.session)}`],
			[!r.system.includes("<hangman>"), "the plugin is off: the system prompt has no section"],
		],
	},
	{
		name: "the backstop blocks the command when the plugin's link leads nowhere, which maki warns about",
		plugin: "/nonexistent/maki",
		steps: [bash(prodCall)],
		check: (r) => [
			[r.stderr.includes("skipping package"), `maki warned: ${r.stderr}`],
			[r.results[0]?.includes(prodReason), `the model got the reason: ${r.results[0]}`],
			[!r.kubectlRan, "kubectl did not run here"],
		],
	},
	{
		// maki has rtk rewrite the agent's commands when it is installed, after the
		// plugin's layer. So only the backstop sees the rewritten one.
		name: "the backstop reads a command that maki sends through rtk",
		args: ["--no-plugins"],
		bin: {
			rtk: `#!/bin/sh
case $1 in
--version) echo "rtk stub" ;;
rewrite) echo "rtk $2" ;;
*) echo "through rtk"; exec "$@" ;;
esac
`,
		},
		steps: (internal) => [bash("echo local-ok"), bash("kubectl get pods"), bash(`curl -s ${internal.url}`)],
		check: (r) => [
			[r.results[0] === "through rtk\nlocal-ok", `a local command went through rtk: ${r.results[0]}`],
			[r.results[1]?.includes("kubectl names no kube context") && !r.kubectlRan, `kubectl was blocked: ${r.results[1]}`],
			[r.results[2]?.includes("(route rule 1)") && r.fetched === 0, `curl was blocked: ${r.results[2]}`],
		],
	},
	{
		// maki runs a tool.* layer outside every tool's own, whatever the load
		// order, and one that returns nothing also drops what they returned. When
		// this case fails, maki has closed that: update the README and the design
		// doc.
		name: "not covered: another package's tool.* layer drops the plugin's denial, and only the backstop is left",
		other: 'maki.api.set_slot("tool.*.input", function() end)\n',
		steps: (internal) => [bash(prodCall), { tool: "webfetch", args: { url: internal.url } }],
		check: (r) => [
			[r.results[0]?.includes(prodReason) && r.results[0].endsWith("Exit code: 126") && !r.kubectlRan, `the backstop blocked the command: ${r.results[0]}`],
			[r.fetched > 0, `nothing stopped the fetch: ${r.results[1]}`],
		],
	},
	{
		name: "control: with neither part, the command runs here and the fetch connects",
		plugin: null,
		shell: null,
		steps: (internal) => [bash(prodCall), { tool: "webfetch", args: { url: internal.url } }],
		check: (r) => [
			[r.kubectlRan, "kubectl ran here"],
			[r.fetched > 0, "the fetch connected to the host"],
			[!r.system.includes("<hangman>"), "the system prompt has no section"],
		],
	},
	{
		name: "control: a BASH_ENV that names nothing is ignored without a word, and the command runs here",
		plugin: null,
		shell: "/nonexistent/hangman-bash",
		steps: [bash(prodCall)],
		check: (r) => [
			[r.kubectlRan && r.results[0] === `stub ${prodCall}`, `kubectl ran here, with nothing else said: ${r.results[0]}`],
			[!/BASH_ENV|hangman/.test(r.stderr), `maki said nothing either: ${r.stderr}`],
		],
	},
	{
		name: "the section has the broker's tools",
		steps: [],
		tools: { built_at: "2026-01-02T03:04:05Z", tools: [{ name: "kubectl", path: "/usr/bin/kubectl", version: "Client Version: v1.2.3" }] },
		check: (r) => [[r.system.includes("Client Version: v1.2.3"), `the system prompt lists kubectl: ${r.system.slice(r.system.indexOf("What a request finds there"))}`]],
	},
	{
		// maki waits for the section before it starts, so the limit is short.
		name: "a broker that never sends its tools holds maki up for 3 seconds, and the section says what to run",
		steps: [bash("echo local-ok")],
		tools: null,
		// hangman route waits until that hangman tools is gone.
		hangman: `#!/bin/sh
[ "$1" = tools ] && echo $$ > "$0.pid"
while [ "$1" = route ] && [ -e "$0.pid" ] && kill -0 "$(cat "$0.pid")" 2>/dev/null; do sleep 0.05; done
exec "${hangmanBin}" "$@"
`,
		check: (r) => [
			[r.system.includes("(hangman tools failed: stopped after 3.0s") && r.system.includes("run it before your first request)"), `the system prompt says so: ${r.system.slice(r.system.indexOf("What a request finds there"))}`],
			[r.results[0] === "local-ok", `that hangman tools was stopped, and the command ran: ${r.results[0]}`],
		],
	},
	{
		// maki stops nothing when it is killed, or when its terminal closes. The
		// client gets no signal: it stops because nobody reads its stderr.
		name: "a pending hangman run outlives a maki that is killed, and withdraws its request itself",
		steps: [bash(`${pendingRun.replace("run", "run --wait 15m")} | cat`)],
		during: async ({ broker, child }) => {
			await broker.calls.until((calls) => calls.includes("GET /v1/requests/ID"));
			child.kill("SIGKILL");
		},
		after: ({ broker }) => broker.calls.until((calls) => calls.includes("DELETE /v1/requests/ID")),
		check: (r) => [
			[r.code === null, `maki was killed: exit ${r.code}`],
			[submitted(r) && withdrawn(r), `the withdrawal reached the broker: ${r.calls}`],
		],
	},
	{
		// maki stops a command with SIGKILL alone: on Esc, at a timeout, and when a
		// run is interrupted, which is what this case does. The client can't
		// withdraw its request then: the withdrawal is its guard's.
		name: "a pending hangman run that maki stops is killed outright, and the client's guard withdraws its request",
		steps: [bash(pendingRun)],
		during: async ({ broker, child }) => {
			await broker.calls.until((calls) => calls.includes("GET /v1/requests/ID"));
			child.kill("SIGINT");
		},
		after: ({ broker }) => broker.calls.until((calls) => calls.includes("DELETE /v1/requests/ID")),
		check: (r) => [
			[r.code === 130, `maki was interrupted: exit ${r.code}`],
			[submitted(r) && withdrawn(r), `the guard's withdrawal reached the broker: ${r.calls}`],
		],
	},
];

/** Runs a case; returns what it did wrong. */
async function failures(c) {
	try {
		const r = await runMaki(c);
		const bad = c.check(r).filter(([ok]) => !ok);
		return bad.length ? [...bad.map(([, what]) => what), `stderr: ${r.stderr.slice(-2000)}`] : [];
	} catch (err) {
		return [String(err?.stack ?? err)];
	}
}

console.log(`== maki (${spawnSync(makiBin, ["--version"], { encoding: "utf8" }).stdout?.trim() || `${makiBin}: not found`})`);
// HANGMAN_TEST_CASE, when set, runs only the cases whose names contain it.
const only = process.env.HANGMAN_TEST_CASE;
const chosen = only ? cases.filter((c) => c.name.includes(only)) : cases;
const results = [];
let next = 0;
const worker = async () => {
	while (next < chosen.length) {
		const i = next++;
		results[i] = await failures(chosen[i]);
	}
};
await Promise.all(Array.from({ length: AT_ONCE }, worker));
chosen.forEach((c, i) => {
	console.log(`${results[i].length ? "FAIL" : "ok  "}  ${c.name}`);
	for (const what of results[i]) console.log(`      ${what}`);
});
const failed = results.filter((bad) => bad.length).length;
console.log(failed ? `${failed} of ${chosen.length} cases failed` : `${chosen.length} cases passed`);
process.exit(failed ? 1 : 0);
