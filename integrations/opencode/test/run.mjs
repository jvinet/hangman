// End-to-end test of integrations/opencode/server.ts in a real OpenCode.
// A stub model on localhost scripts the tool calls, a fake broker stands in
// for vm-ops, and a local server stands in for a host only vm-ops reaches, so
// nothing reaches a model, the real broker or the network. Each case starts a
// private OpenCode server (`opencode serve`) with config, data, state and
// cache directories of its own, never the background server, and runs one
// prompt against it (`opencode run --server`). Each case waits for a state (a
// request the broker or the model saw, the run's end), never for an interval.
//
//   node integrations/opencode/test/run.mjs   (make test-opencode builds hangman first)
//
// OPENCODE_BIN names the opencode binary (default: opencode on PATH);
// HANGMAN_TEST_BIN the hangman binary (default: dist/hangman).
import { spawn } from "node:child_process";
import fs from "node:fs";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const here = path.dirname(fileURLToPath(import.meta.url));
const repo = path.resolve(here, "../../..");
const plugin = path.resolve(here, "..");
const backstop = path.join(repo, "integrations/hax/hangman-bash");
const hangmanBin = process.env.HANGMAN_TEST_BIN || path.join(repo, "dist/hangman");
const opencodeBin = process.env.OPENCODE_BIN || "opencode";
const CASE_DEADLINE_MS = 90_000;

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

/** Every string in x, with JSON inside a string unpacked, so text can be searched as written. */
function leaves(x) {
	if (typeof x === "string") {
		try {
			const v = JSON.parse(x);
			if (v && typeof v === "object") return leaves(v);
		} catch {}
		return [x];
	}
	if (Array.isArray(x)) return x.flatMap(leaves);
	if (x && typeof x === "object") return Object.values(x).flatMap(leaves);
	return [];
}

/** What the model was sent in a request, the system prompt left out. */
const saw = (body) => leaves((body.messages ?? []).filter((m) => m.role !== "system")).join("\n");
const system = (body) => leaves((body.messages ?? []).filter((m) => m.role === "system")).join("\n");

/** Starts an HTTP server on localhost; resolves to it and its URL. */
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
 * first user message holds it, {"steps":[{"tool","args"}]}, and step i
 * answers a request that holds i assistant messages; past the last step, the
 * model says "done". A request with no tools, such as a title, gets text.
 * Subagents read their script from their own prompt.
 */
async function stubModel() {
	const requests = watched();
	const script = (messages) => {
		for (const m of messages) {
			if (m.role !== "user") continue;
			const t = typeof m.content === "string" ? m.content : (m.content ?? []).map((c) => c.text ?? "").join("");
			const i = t.indexOf('{"steps"');
			if (i >= 0) return JSON.parse(t.slice(i, t.lastIndexOf("}") + 1)).steps;
		}
		return [];
	};
	const server = http.createServer((req, res) => {
		let raw = "";
		req.on("data", (c) => (raw += c));
		req.on("end", () => {
			const body = raw ? JSON.parse(raw) : {};
			if (!req.url.endsWith("/chat/completions")) {
				res.statusCode = 404;
				res.end("{}");
				return;
			}
			requests.push(body);
			const messages = body.messages ?? [];
			const turn = messages.filter((m) => m.role === "assistant").length;
			const step = body.tools?.length ? script(messages)[turn] : undefined;
			const base = { id: "chatcmpl-stub", object: "chat.completion.chunk", created: 0, model: body.model ?? "stub" };
			const delta = step
				? {
						role: "assistant",
						tool_calls: [
							{ index: 0, id: `call_${turn}`, type: "function", function: { name: step.tool, arguments: JSON.stringify(step.args) } },
						],
					}
				: { role: "assistant", content: body.tools?.length ? "done" : "stub title" };
			const usage = { prompt_tokens: 1, completion_tokens: 1, total_tokens: 2 };
			res.setHeader("Content-Type", "text/event-stream");
			res.write(`data: ${JSON.stringify({ ...base, choices: [{ index: 0, delta, finish_reason: null }] })}\n\n`);
			res.write(
				`data: ${JSON.stringify({ ...base, choices: [{ index: 0, delta: {}, finish_reason: step ? "tool_calls" : "stop" }], usage })}\n\n`,
			);
			res.end("data: [DONE]\n\n");
		});
	});
	return { requests, ...(await listen(server)) };
}

/**
 * A broker that leaves every request pending, and records what it gets.
 * answer(resp) answers the long-polls held so far, and every later one, with
 * resp: the request's final state.
 */
async function fakeBroker() {
	const calls = watched();
	const posts = [];
	const held = [];
	let final;
	const reply = (res, id) => res.end(JSON.stringify({ id, ...final }));
	const server = http.createServer((req, res) => {
		let body = "";
		req.on("data", (c) => (body += c));
		req.on("end", () => {
			const p = req.url.split("?")[0];
			const id = p.split("/").pop();
			res.setHeader("Content-Type", "application/json");
			if (req.method === "POST") {
				const r = JSON.parse(body);
				posts.push(r);
				res.statusCode = 202;
				res.end(JSON.stringify({ id: r.id, status: "pending", code: "TEST" }));
			} else if (req.method === "DELETE") {
				res.end(JSON.stringify({ id, status: "canceled" }));
			} else if (p === "/v1/tools") {
				res.statusCode = 503;
				res.end(JSON.stringify({ error: "no manifest in this test" }));
			} else if (final) {
				reply(res, id);
			} else {
				held.push([res, id]);
			}
			calls.push(`${req.method} ${p.replace(/[0-9a-f-]{36}$/, "ID")}`);
		});
	});
	return {
		calls,
		posts,
		answer(resp) {
			final = resp;
			for (const [res, id] of held.splice(0)) reply(res, id);
		},
		...(await listen(server)),
	};
}

/** A server standing in for a host only vm-ops reaches: it counts connections. */
async function internalHost() {
	const server = http.createServer((_req, res) => res.end("internal"));
	let hits = 0;
	server.on("connection", () => hits++);
	const s = await listen(server);
	return { ...s, url: `http://localhost:${s.port}/secret`, hits: () => hits };
}

/** The environment of the shell the test runs in, without what an agent harness or hangman set. */
function cleanEnv() {
	const env = { ...process.env };
	for (const k of Object.keys(env)) {
		if (/^(HANGMAN_|OPENCODE|CLAUDE_CODE_|PI_|TMUX)/.test(k)) delete env[k];
	}
	for (const k of ["CLAUDECODE", "AI_AGENT", "AGENT"]) delete env[k];
	return env;
}

/** Waits for a child process to exit, for ms at most; true if it did. */
function exited(child, ms) {
	if (child.exitCode !== null || child.signalCode !== null) return Promise.resolve(true);
	return new Promise((resolve) => {
		const timer = setTimeout(() => resolve(false), ms);
		child.on("exit", () => {
			clearTimeout(timer);
			resolve(true);
		});
	});
}

/** Kills what is still running from a case's directory, such as OpenCode's pty daemon. */
function killLeftovers(dir) {
	return new Promise((resolve) => {
		const ps = spawn("ps", ["-eo", "pid=,args="], { stdio: ["ignore", "pipe", "ignore"] });
		let out = "";
		ps.stdout.on("data", (d) => (out += d));
		ps.on("close", () => {
			for (const line of out.split("\n")) {
				const m = line.trim().match(/^(\d+)\s+(.*)$/);
				if (!m || !m[2].includes(dir) || Number(m[1]) === process.pid) continue;
				try {
					process.kill(Number(m[1]), "SIGKILL");
				} catch {}
			}
			resolve();
		});
	});
}

/**
 * Runs one prompt in a private OpenCode server, with the stub model making
 * the steps: a list, or a function of the internal host that returns one.
 * withPlugin: whether the hangman plugin is installed; shell: the config's
 * "shell" setting; env: more for the server; answer: the broker's answer to
 * every long-poll, from the start; during: what to do while the prompt runs,
 * which returns the result's "during"; interrupted: the prompt is
 * interrupted, and opencode run exits 1.
 */
async function runOpenCode({ name, steps, config = rules, withPlugin = true, shell, env: more = {}, during, answer, interrupted }) {
	const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "hangman-opencode-test-"));
	const model = await stubModel();
	const broker = await fakeBroker();
	const internal = await internalHost();
	if (answer) broker.answer(answer);
	const script = typeof steps === "function" ? steps(internal) : steps;
	const bin = path.join(tmp, "bin");
	const project = path.join(tmp, "project");
	const configDir = path.join(tmp, "config");
	for (const d of [bin, project, path.join(configDir, "opencode/plugins"), path.join(configDir, "hangman")]) {
		fs.mkdirSync(d, { recursive: true });
	}
	fs.symlinkSync(hangmanBin, path.join(bin, "hangman"));
	// A kubectl that says so if it ever runs here.
	fs.writeFileSync(path.join(bin, "kubectl"), `#!/bin/sh\necho ran > "${tmp}/kubectl-ran"\necho "stub kubectl $*"\n`, {
		mode: 0o755,
	});
	fs.writeFileSync(path.join(configDir, "hangman/client.toml"), `url = "http://127.0.0.1:${broker.port}"\n${config}`);
	if (withPlugin) fs.symlinkSync(plugin, path.join(configDir, "opencode/plugins/hangman"));
	const opencodeConfig = {
		providers: {
			stub: {
				name: "Stub",
				env: ["STUB_API_KEY"],
				package: "@opencode/ai/providers/openai-compatible",
				settings: { baseURL: `http://127.0.0.1:${model.port}/v1` },
				models: { stub: { name: "Stub" } },
			},
		},
		model: "stub/stub",
		permissions: [{ action: "shell", resource: "*", effect: "allow" }],
		...(shell ? { shell } : {}),
	};
	fs.writeFileSync(path.join(configDir, "opencode/opencode.json"), JSON.stringify(opencodeConfig, null, 2));
	const password = `pw-${process.pid}-${Date.now()}`;
	const env = {
		...cleanEnv(),
		HOME: tmp,
		PATH: `${bin}:${process.env.PATH}`,
		XDG_CONFIG_HOME: configDir,
		XDG_DATA_HOME: path.join(tmp, "data"),
		XDG_STATE_HOME: path.join(tmp, "state"),
		XDG_CACHE_HOME: path.join(tmp, "cache"),
		OPENCODE_DISABLE_AUTOUPDATE: "1",
		OPENCODE_DISABLE_MODELS_FETCH: "1",
		OPENCODE_DISABLE_CLAUDE_CODE: "1",
		OPENCODE_SERVER_PASSWORD: password,
		STUB_API_KEY: "x",
		...more,
	};

	let serverOut = "";
	let runOut = "";
	let runErr = "";
	const server = spawn(opencodeBin, ["serve", "--hostname", "127.0.0.1", "--port", "0"], {
		cwd: project,
		env,
		detached: true,
		stdio: ["ignore", "pipe", "pipe"],
	});
	const listening = watched();
	const onServer = (d) => {
		serverOut += d;
		listening.push(d);
	};
	server.stdout.on("data", onServer);
	server.stderr.on("data", onServer);
	let run;
	let timer;
	let duringResult;
	const deadline = new Promise((_, reject) => {
		timer = setTimeout(
			() =>
				reject(new Error(`${name}: not finished within ${CASE_DEADLINE_MS / 1000}s\nserver: ${serverOut}\nrun: ${runErr}`)),
			CASE_DEADLINE_MS,
		);
	});
	try {
		const work = (async () => {
			await listening.until(() => /listening on http:\/\/\S+/.test(serverOut));
			const url = serverOut.match(/listening on (http:\/\/\S+)/)[1];
			const auth = `Basic ${Buffer.from(`opencode:${password}`).toString("base64")}`;
			const api = async (method, p, body = {}) => {
				const res = await fetch(`${url}${p}`, {
					method,
					headers: { Authorization: auth, "Content-Type": "application/json" },
					body: method === "POST" ? JSON.stringify(body) : undefined,
				});
				const text = await res.text();
				if (!res.ok) throw new Error(`${method} ${p}: ${res.status} ${text}`);
				return text ? JSON.parse(text) : undefined;
			};
			run = spawn(opencodeBin, ["run", "--server", url, "--format", "json", JSON.stringify({ steps: script })], {
				cwd: project,
				env,
				stdio: ["ignore", "pipe", "pipe"],
			});
			run.stdout.on("data", (d) => (runOut += d));
			run.stderr.on("data", (d) => (runErr += d));
			const ran = new Promise((resolve) => run.on("exit", resolve));
			if (during) duringResult = await during({ broker, model, api, internal });
			const code = await ran;
			if (code !== (interrupted ? 1 : 0)) throw new Error(`${name}: opencode run exited ${code}\n${runErr}`);
		})();
		await Promise.race([work, deadline]);
		const events = runOut
			.split("\n")
			.filter((l) => l.trim())
			.map((l) => JSON.parse(l));
		return {
			tools: events
				.filter((e) => e.type === "tool_use")
				.map((e) => ({ tool: e.part.tool, status: e.part.state.status, text: leaves(e.part.state.output ?? e.part.state.error).join("\n") })),
			saw: model.requests.items.map(saw).join("\n"),
			system: system(model.requests.items.find((b) => b.tools?.length) ?? {}),
			calls: [...broker.calls.items],
			posts: broker.posts,
			kubectlRan: fs.existsSync(path.join(tmp, "kubectl-ran")),
			fetched: internal.hits(),
			during: duringResult,
			stderr: `server: ${serverOut.slice(-2000)}\nrun: ${runErr.slice(-2000)}\nrun's events: ${runOut.slice(-3000)}\nmodel requests: ${model.requests.items.length}`,
		};
	} finally {
		clearTimeout(timer);
		if (run && run.exitCode === null) run.kill("SIGKILL");
		try {
			process.kill(-server.pid, "SIGTERM");
		} catch {}
		if (!(await exited(server, 10_000))) process.kill(-server.pid, "SIGKILL");
		await killLeftovers(tmp);
		model.close();
		broker.close();
		internal.close();
		fs.rmSync(tmp, { recursive: true, force: true });
	}
}

const pendingRun = "hangman run -d 'e2e test' -- kubectl --context prod get pods";
const prodReason = 'kube context "prod" (route rule 1)';
const shellStep = (command, more = {}) => ({ tool: "shell", args: { command, ...more } });
const sawRequestWait = (calls) => calls.includes("GET /v1/requests/ID");
// Runs a command as the user does with ! in the TUI, in a session of its own,
// and returns the session's text.
const typed =
	(command) =>
	async ({ api }) => {
		const session = (await api("POST", "/api/session")).data.id;
		await api("POST", `/api/session/${session}/shell`, { command });
		return leaves(await api("GET", `/api/session/${session}/message`)).join("\n");
	};

const cases = [
	{
		name: "a shell command that names a target bound for hangman is blocked before it runs",
		steps: [shellStep("kubectl --context prod get pods | head -1")],
		check: (r) => [
			[r.tools[0]?.status === "error", `the tool call failed: ${JSON.stringify(r.tools[0])}`],
			[r.saw.includes(prodReason), "the model got the reason, which names the target and the rule"],
			[r.saw.includes("Note: test note"), "the reason carries the rule's note"],
			[!r.kubectlRan, "kubectl did not run here"],
			[!r.calls.some((c) => c.startsWith("POST")), "nothing was submitted to the broker"],
			[!/vm-(ops|dev)/.test(r.saw), "the reason calls no machine vm-ops or vm-dev"],
		],
	},
	{
		name: "a local command runs, with HANGMAN_WAIT and OPENCODE_SESSION_ID set, and the system prompt has the section",
		steps: [
			shellStep("echo local-ok"),
			shellStep('echo "wait=$HANGMAN_WAIT session=${OPENCODE_SESSION_ID:+set} terminal=$OPENCODE_TERMINAL"'),
		],
		check: (r) => [
			[r.tools[0]?.status === "completed" && r.tools[0]?.text.trim() === "local-ok", `echo ran: ${JSON.stringify(r.tools[0])}`],
			// OPENCODE_TERMINAL is OpenCode's own: hax's shell leaves the label to the client under it.
			[r.tools[1]?.text.trim() === "wait=15m session=set terminal=1", `env: ${r.tools[1]?.text}`],
			[r.system.includes("Routing rules:") && r.system.includes("kube contexts: prod"), "the system prompt has the rules"],
			[r.system.includes("hangman run -d"), "the system prompt says how to use hangman"],
			[r.system.split("<hangman>").length === 2, "the section is in the system prompt once"],
			[!/vm-(ops|dev)/.test(r.system), "the system prompt calls no machine vm-ops or vm-dev"],
		],
	},
	{
		name: "a kubectl call with no --context is blocked",
		steps: [shellStep("kubectl get pods")],
		check: (r) => [
			[r.tools[0]?.status === "error" && r.saw.includes("kubectl names no kube context"), r.tools[0]?.text],
			[!r.kubectlRan, "kubectl did not run here"],
		],
	},
	{
		name: "a webfetch of a host bound for hangman is denied before it connects",
		steps: (internal) => [{ tool: "webfetch", args: { url: internal.url } }],
		check: (r) => [
			[r.tools[0]?.status === "error", `the tool call failed: ${JSON.stringify(r.tools[0])}`],
			[r.saw.includes("so hangman routed it as `curl http://localhost:"), "the model was told the URL was routed as curl"],
			[r.saw.includes("(route rule 1)"), "the reason names the rule"],
			[r.fetched === 0, `nothing connected to the host: ${r.fetched}`],
		],
	},
	{
		name: "fetch() in code mode is denied the same way",
		steps: (internal) => [
			{
				tool: "execute",
				args: { code: `return await fetch(${JSON.stringify(internal.url)}).then((r) => "status " + r.status, (e) => "error " + String(e));` },
			},
		],
		check: (r) => [
			[r.saw.includes("so hangman routed it as `curl http://localhost:"), `the fetch failed with hangman's reason: ${r.tools[0]?.text}`],
			[r.fetched === 0, `nothing connected to the host: ${r.fetched}`],
		],
	},
	{
		name: "a subagent's shell command is routed too",
		steps: [
			{
				tool: "subagent",
				args: { agent: "general", description: "e2e", prompt: JSON.stringify({ steps: [shellStep("kubectl --context prod get pods")] }) },
			},
		],
		check: (r) => [
			[r.saw.includes(prodReason), "the subagent's model got the reason"],
			[!r.kubectlRan, "kubectl did not run here"],
		],
	},
	{
		name: "a shell call made from code mode is routed too",
		env: { OPENCODE_FLAGS: "full_codemode" },
		steps: [
			{
				tool: "execute",
				args: {
					code: 'return await tools.shell({ command: "kubectl --context prod get pods" }).then((r) => JSON.stringify(r), (e) => "error " + String(e));',
				},
			},
		],
		check: (r) => [
			[r.saw.includes(prodReason), `the call failed with hangman's reason: ${r.tools[0]?.text}`],
			[!r.kubectlRan, "kubectl did not run here"],
		],
	},
	{
		name: "Esc on a pending hangman run withdraws the request",
		steps: [shellStep(pendingRun)],
		interrupted: true,
		during: async ({ broker, api }) => {
			await broker.calls.until(sawRequestWait);
			const [session] = Object.keys((await api("GET", "/api/session/active")).data);
			await api("POST", `/api/session/${session}/interrupt`);
			await broker.calls.until((calls) => calls.includes("DELETE /v1/requests/ID"));
		},
		check: (r) => [
			[r.calls.includes("DELETE /v1/requests/ID"), `the broker saw the withdrawal: ${r.calls}`],
			[/canceled: interrupted; request \S+ was withdrawn/.test(r.tools[0]?.text ?? ""), `the tool result says so: ${r.tools[0]?.text}`],
			[r.posts[0]?.session?.harness === "opencode", `the request names the harness: ${JSON.stringify(r.posts[0]?.session)}`],
			[/^ses_/.test(r.posts[0]?.session?.id ?? ""), "the request carries OpenCode's session id"],
		],
	},
	{
		name: "a shell timeout moves a pending hangman run to the background, where it waits for the operator",
		steps: [shellStep(pendingRun, { timeout: 3000 })],
		during: async ({ broker, model }) => {
			await model.requests.until((reqs) => reqs.some((b) => saw(b).includes("Command moved to the background")));
			broker.answer({ status: "denied", reason: "test denial" });
			await model.requests.until((reqs) => reqs.some((b) => saw(b).includes("denied: test denial")));
		},
		check: (r) => [
			[r.calls.includes("POST /v1/requests") && !r.calls.includes("DELETE /v1/requests/ID"), `no withdrawal: ${r.calls}`],
			[r.saw.includes("denied: test denial"), "the model was told how the request ended"],
		],
	},
	{
		name: "a background shell call's timeout stops a pending hangman run, which withdraws the request",
		steps: [shellStep(pendingRun, { background: true, timeout: 3000 })],
		during: async ({ broker }) => {
			await broker.calls.until((calls) => calls.includes("DELETE /v1/requests/ID"));
		},
		check: (r) => [
			[r.calls.includes("DELETE /v1/requests/ID"), `the broker saw the withdrawal: ${r.calls}`],
			[r.system.includes("With background: true, give it no timeout"), "the system prompt warns the agent"],
		],
	},
	{
		name: "a broken routing config blocks every shell call and web fetch",
		config: `${rules}\n[route.extra]\nx = 1\n`,
		steps: (internal) => [shellStep("echo hi"), { tool: "webfetch", args: { url: internal.url } }],
		check: (r) => [
			[r.tools.length === 2 && r.tools.every((t) => t.status === "error"), `both failed: ${JSON.stringify(r.tools)}`],
			[r.tools.every((t) => t.text.includes("routing is not working")), "each says routing is not working"],
			[r.saw.includes("unknown setting route.extra"), "the reason says what is wrong"],
			[r.system.includes("hangman routing is not working"), "the system prompt says routing is broken"],
			[!/vm-(ops|dev)/.test(r.saw + r.system), "nothing the model got calls a machine vm-ops or vm-dev"],
			[r.fetched === 0, `nothing connected to the host: ${r.fetched}`],
		],
	},
	{
		name: "without hangman, every shell call is blocked",
		env: { HANGMAN_BIN: "/nonexistent/hangman" },
		steps: [shellStep("echo hi")],
		check: (r) => [
			[r.tools[0]?.status === "error" && r.saw.includes("routing is not working"), r.tools[0]?.text],
			[r.saw.includes("ENOENT"), "the reason says hangman wasn't found"],
		],
	},
	{
		name: "control: without the plugin, the command runs here and the fetch connects",
		withPlugin: false,
		steps: (internal) => [shellStep("kubectl --context prod get pods"), { tool: "webfetch", args: { url: internal.url } }],
		check: (r) => [
			[r.kubectlRan, "kubectl ran here"],
			[r.fetched > 0, "the fetch connected to the host"],
			[!r.system.includes("<hangman>"), "the system prompt has no section"],
		],
	},
	{
		name: "the backstop shell, without the plugin, blocks the command and labels requests opencode",
		withPlugin: false,
		shell: backstop,
		answer: { status: "denied", reason: "test denial" },
		steps: [shellStep("kubectl --context prod get pods"), shellStep(pendingRun)],
		check: (r) => [
			[r.saw.includes(prodReason), "the model got hangman's reason"],
			[!r.kubectlRan, "kubectl did not run here"],
			[r.saw.includes("denied: test denial"), "hangman run ran, and was denied"],
			[r.posts[0]?.session?.harness === "opencode", `the request names the harness: ${JSON.stringify(r.posts[0]?.session)}`],
		],
	},
	{
		name: "not covered: the plugin doesn't route a command the user types, as under Claude Code and Pi",
		steps: [],
		during: typed("kubectl --context prod get pods"),
		check: (r) => [[r.kubectlRan, "kubectl ran here"]],
	},
	{
		name: "the backstop shell routes a command the user types",
		withPlugin: false,
		shell: backstop,
		steps: [],
		during: typed("kubectl --context prod get pods"),
		check: (r) => [
			[!r.kubectlRan, "kubectl did not run here"],
			[r.during.includes(prodReason), `the user saw hangman's reason: ${r.during}`],
		],
	},
	{
		name: "control: a backstop shell that names nothing runs commands in OpenCode's bash",
		withPlugin: false,
		shell: "/nonexistent/hangman-bash",
		steps: [shellStep("kubectl --context prod get pods")],
		check: (r) => [[r.kubectlRan, "kubectl ran here: OpenCode fell back to its own shell"]],
	},
];

// HANGMAN_TEST_CASE, when set, runs only the cases whose names contain it.
const only = process.env.HANGMAN_TEST_CASE;
const chosen = only ? cases.filter((c) => c.name.includes(only)) : cases;
let failed = 0;
for (const c of chosen) {
	let checks;
	try {
		const r = await runOpenCode(c);
		checks = c.check(r);
		if (checks.some(([ok]) => !ok)) checks.push([false, r.stderr]);
	} catch (err) {
		checks = [[false, String(err?.stack ?? err)]];
	}
	const bad = checks.filter(([ok]) => !ok);
	console.log(`${bad.length ? "FAIL" : "ok  "}  ${c.name}`);
	for (const [, what] of bad) console.log(`      ${what}`);
	if (bad.length) failed++;
}
console.log(failed ? `${failed} of ${chosen.length} cases failed` : `${chosen.length} cases passed`);
process.exit(failed ? 1 : 0);
