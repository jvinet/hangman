// End-to-end test of integrations/pi/hangman.ts in a real Pi, in RPC mode.
// A faux model (faux.ts) scripts the bash tool calls and a fake broker on
// localhost stands in for vm-ops, so nothing reaches a model or the real
// broker. Each case waits for a state (a request the broker saw, a Pi event),
// never for an interval.
//
//   node integrations/pi/test/run.mjs     (make test-pi builds hangman first)
//
// PI_BIN names the pi binary (default: pi on PATH); HANGMAN_TEST_BIN the
// hangman binary (default: dist/hangman).
import { spawn } from "node:child_process";
import fs from "node:fs";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const here = path.dirname(fileURLToPath(import.meta.url));
const repo = path.resolve(here, "../../..");
const extension = path.join(repo, "integrations/pi/hangman.ts");
const faux = path.join(here, "faux.ts");
const hangmanBin = process.env.HANGMAN_TEST_BIN || path.join(repo, "dist/hangman");
const piBin = process.env.PI_BIN || "pi";
const CASE_DEADLINE_MS = 60_000;

const rules = `
[[route.rule]]
to       = "hangman"
contexts = ["prod"]
hosts    = ["*.internal.example.com"]
note     = "test note"

[route.require]
context = ["kubectl"]

[route.tests]
hangman = ["kubectl --context prod get pods"]
local   = ["echo hi"]
blocked = ["kubectl get pods"]
`;

/** A broker that leaves every request pending and records what it gets. */
function fakeBroker() {
	const calls = [];
	const posts = [];
	const watchers = new Set();
	const sockets = new Set();
	const server = http.createServer((req, res) => {
		let body = "";
		req.on("data", (c) => (body += c));
		req.on("end", () => {
			const p = req.url.split("?")[0];
			calls.push(`${req.method} ${p.replace(/[0-9a-f-]{36}$/, "ID")}`);
			res.setHeader("Content-Type", "application/json");
			if (req.method === "POST") {
				const r = JSON.parse(body);
				posts.push(r);
				res.statusCode = 202;
				res.end(JSON.stringify({ id: r.id, status: "pending", code: "TEST" }));
			} else if (req.method === "DELETE") {
				res.end(JSON.stringify({ id: p.split("/").pop(), status: "canceled" }));
			} else if (p === "/v1/tools") {
				res.statusCode = 503;
				res.end(JSON.stringify({ error: "no manifest in this test" }));
			}
			// GET /v1/requests/ID is never answered: the request stays pending.
			for (const w of watchers) w();
		});
	});
	server.on("connection", (s) => {
		sockets.add(s);
		s.on("close", () => sockets.delete(s));
	});
	return {
		calls,
		posts,
		listen: () => new Promise((r) => server.listen(0, "127.0.0.1", () => r(`http://127.0.0.1:${server.address().port}`))),
		until: (pred) =>
			new Promise((resolve) => {
				const check = () => {
					if (pred(calls)) {
						watchers.delete(check);
						resolve();
					}
				};
				watchers.add(check);
				check();
			}),
		close: () => {
			for (const s of sockets) s.destroy();
			server.close();
		},
	};
}

/** Runs Pi in RPC mode on one prompt, with the faux model making steps. */
async function runPi({ name, steps, config = rules, extensions = [extension, faux], during, after }) {
	const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "hangman-pi-test-"));
	const broker = fakeBroker();
	const url = await broker.listen();
	const bin = path.join(tmp, "bin");
	fs.mkdirSync(bin);
	fs.symlinkSync(hangmanBin, path.join(bin, "hangman"));
	// A kubectl that says so if it ever runs here.
	fs.writeFileSync(path.join(bin, "kubectl"), `#!/bin/sh\necho ran > "${tmp}/kubectl-ran"\n`, { mode: 0o755 });
	fs.mkdirSync(path.join(tmp, "xdg/hangman"), { recursive: true });
	fs.writeFileSync(path.join(tmp, "xdg/hangman/client.toml"), `url = "${url}"\n${config}`);
	fs.mkdirSync(path.join(tmp, "agent"));
	const env = {
		...process.env,
		PATH: `${bin}:${process.env.PATH}`,
		PI_CODING_AGENT_DIR: path.join(tmp, "agent"),
		PI_OFFLINE: "1",
		PI_TELEMETRY: "0",
		PI_SKIP_VERSION_CHECK: "1",
		XDG_CONFIG_HOME: path.join(tmp, "xdg"),
		HANGMAN_URL: url,
		HANGMAN_PI_TEST_STEPS: JSON.stringify(steps),
		HANGMAN_PI_TEST_CONTEXT: path.join(tmp, "context.json"),
	};
	for (const k of ["HANGMAN_WAIT", "HANGMAN_BIN", "HANGMAN_SESSION", "HANGMAN_HARNESS", "CLAUDE_CODE_SESSION_ID"]) delete env[k];
	const args = ["--mode", "rpc", "--no-session", "--provider", "faux", "--model", "faux-1"];
	for (const e of extensions) args.push("-e", e);
	const pi = spawn(piBin, args, { cwd: tmp, env, stdio: ["pipe", "pipe", "pipe"] });
	const events = [];
	const watchers = new Set();
	let stderr = "";
	let buf = "";
	pi.stderr.on("data", (d) => (stderr += d));
	pi.stdout.on("data", (d) => {
		buf += d;
		let i;
		while ((i = buf.indexOf("\n")) >= 0) {
			const line = buf.slice(0, i).replace(/\r$/, "");
			buf = buf.slice(i + 1);
			if (!line) continue;
			events.push(JSON.parse(line));
			for (const w of watchers) w();
		}
	});
	const exited = new Promise((r) => pi.on("exit", r));
	const event = (pred) =>
		new Promise((resolve) => {
			const check = () => {
				const e = events.find(pred);
				if (e) {
					watchers.delete(check);
					resolve(e);
				}
			};
			watchers.add(check);
			check();
		});
	const send = (cmd) => pi.stdin.write(`${JSON.stringify(cmd)}\n`);
	let timer;
	const deadline = new Promise((_, reject) => {
		timer = setTimeout(() => reject(new Error(`${name}: no result within ${CASE_DEADLINE_MS / 1000}s\n${stderr}`)), CASE_DEADLINE_MS);
	});
	try {
		send({ id: "p", type: "prompt", message: "go" });
		const work = (async () => {
			if (during) await during({ broker, send, event });
			await event((e) => e.type === "agent_settled");
		})();
		const died = exited.then((code) => {
			throw new Error(`${name}: pi exited (${code}) before the prompt settled\n${stderr}`);
		});
		await Promise.race([work, deadline, died]);
		if (after) await settle(after({ broker }));
		const results = events.filter((e) => e.type === "tool_execution_end");
		const text = (r) => (r.result?.content ?? []).map((c) => c.text ?? "").join("");
		const context = fs.existsSync(env.HANGMAN_PI_TEST_CONTEXT) ? fs.readFileSync(env.HANGMAN_PI_TEST_CONTEXT, "utf8") : "";
		return {
			results: results.map((r) => ({ isError: r.isError, text: text(r) })),
			calls: [...broker.calls],
			posts: broker.posts,
			kubectlRan: fs.existsSync(path.join(tmp, "kubectl-ran")),
			context,
			stderr,
		};
	} finally {
		clearTimeout(timer);
		pi.stdin.end();
		await Promise.race([exited, new Promise((r) => setTimeout(r, 10_000))]);
		if (pi.exitCode === null) pi.kill("SIGKILL");
		broker.close();
		fs.rmSync(tmp, { recursive: true, force: true });
	}
}

/** Resolves to what P resolves to, or to false once MS have passed. */
function settle(p, ms = CASE_DEADLINE_MS) {
	let timer;
	return Promise.race([p, new Promise((r) => (timer = setTimeout(r, ms, false)))]).finally(() => clearTimeout(timer));
}

const pendingRun = "hangman run -d 'e2e test' -- kubectl --context prod get pods";
const sawLongPoll = (calls) => calls.includes("GET /v1/requests/ID");
const abortAfterLongPoll = async ({ broker, send, event }) => {
	await broker.until(sawLongPoll);
	send({ type: "abort" });
	await event((e) => e.type === "tool_execution_end");
};

const cases = [
	{
		name: "a command that names a target bound for hangman is blocked before it runs",
		steps: [{ command: "kubectl --context prod get pods | head -1" }],
		check: (r) => [
			[r.results[0]?.isError, "the tool call is an error"],
			[r.results[0]?.text.includes('kube context "prod" (route rule 1)'), "the reason names the target and the rule"],
			[r.results[0]?.text.includes("Note: test note"), "the reason carries the rule's note"],
			[!r.kubectlRan, "kubectl did not run here"],
			[!r.calls.some((c) => c.startsWith("POST")), "nothing was submitted to the broker"],
		],
	},
	{
		name: "a local command runs, with HANGMAN_WAIT and PI_SESSION_ID set",
		steps: [{ command: "echo local-ok" }, { command: 'echo "wait=$HANGMAN_WAIT session=${PI_SESSION_ID:+set}"' }],
		check: (r) => [
			[r.results[0]?.text.trim() === "local-ok" && !r.results[0]?.isError, `echo ran: ${r.results[0]?.text}`],
			[r.results[1]?.text.trim() === "wait=15m session=set", `env: ${r.results[1]?.text}`],
			[r.context.includes("Routing rules:") && r.context.includes("kube contexts: prod"), "the system prompt has the rules"],
			[r.context.includes("hangman run -d"), "the system prompt says how to use hangman"],
			[!/vm-(ops|dev)/.test(r.context), "the system prompt calls no machine vm-ops or vm-dev"],
		],
	},
	{
		name: "a kubectl call with no --context is blocked",
		steps: [{ command: "kubectl get pods" }],
		check: (r) => [
			[r.results[0]?.isError && r.results[0]?.text.includes("kubectl names no kube context"), r.results[0]?.text],
			[!r.kubectlRan, "kubectl did not run here"],
		],
	},
	{
		name: "Esc on a pending hangman run withdraws the request",
		steps: [{ command: pendingRun }],
		during: abortAfterLongPoll,
		check: (r) => [
			[r.calls.includes("DELETE /v1/requests/ID"), `the broker saw the withdrawal: ${r.calls}`],
			[r.posts[0]?.session?.harness === "pi", `the request names the harness: ${JSON.stringify(r.posts[0]?.session)}`],
			[Boolean(r.posts[0]?.session?.id), "the request carries Pi's session id"],
		],
	},
	{
		name: "a bash timeout on a pending hangman run withdraws the request",
		steps: [{ command: pendingRun, timeout: 3 }],
		check: (r) => [
			[r.results[0]?.isError && r.results[0]?.text.includes("timed out"), r.results[0]?.text],
			[r.calls.includes("DELETE /v1/requests/ID"), `the broker saw the withdrawal: ${r.calls}`],
		],
	},
	{
		// Pi's own bash tool sends SIGKILL, so the client withdraws nothing
		// itself: the withdrawal is its guard's, which may come after Pi's
		// tool call has ended.
		name: "without the extension, Pi's bash tool kills the command on Esc, and the client's guard withdraws the request",
		steps: [{ command: pendingRun }],
		extensions: [faux],
		during: abortAfterLongPoll,
		after: ({ broker }) => broker.until((calls) => calls.includes("DELETE /v1/requests/ID")),
		check: (r) => [
			[r.calls.includes("POST /v1/requests"), `the request was submitted: ${r.calls}`],
			[r.calls.includes("DELETE /v1/requests/ID"), `the guard's withdrawal reached the broker: ${r.calls}`],
			[!r.results[0]?.text.includes("was withdrawn"), `the client didn't withdraw it itself: ${r.results[0]?.text}`],
		],
	},
	{
		name: "a broken routing config blocks every bash call",
		steps: [{ command: "echo hi" }],
		config: `${rules}\n[route.extra]\nx = 1\n`,
		check: (r) => [
			[r.results[0]?.isError && r.results[0]?.text.includes("routing is not working"), r.results[0]?.text],
			[r.results[0]?.text.includes("unknown setting route.extra"), "the reason says what is wrong"],
		],
	},
];

let failed = 0;
for (const c of cases) {
	let checks;
	try {
		const r = await runPi(c);
		checks = c.check(r);
		if (checks.some(([ok]) => !ok)) checks.push([false, `stderr: ${r.stderr.slice(-2000)}`]);
	} catch (err) {
		checks = [[false, String(err?.stack ?? err)]];
	}
	const bad = checks.filter(([ok]) => !ok);
	console.log(`${bad.length ? "FAIL" : "ok  "}  ${c.name}`);
	for (const [, what] of bad) console.log(`      ${what}`);
	if (bad.length) failed++;
}
console.log(failed ? `${failed} of ${cases.length} cases failed` : `${cases.length} cases passed`);
process.exit(failed ? 1 : 0);
