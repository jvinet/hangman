// Tests integrations/hax/hangman-bash, the shell hax runs bash commands in.
//
// The first cases run the shell as hax does, `hangman-bash -c COMMAND`, and as
// maki's backstop does, as BASH_ENV, with a test config whose broker address
// is a closed port, and a stub hangman for the failures the real one doesn't
// produce on demand. The rest run the real
// hax in one-shot mode: its mock provider scripts the bash calls, and a fake
// broker on localhost stands in for vm-ops, so nothing reaches a model or the
// real broker. Each case waits for a state (a request the broker saw, a
// process's exit), never for an interval.
//
//   node integrations/hax/test/run.mjs     (make test-hax builds hangman first)
//
// HAX_BIN names the hax binary (default: hax on PATH); HANGMAN_TEST_BIN the
// hangman binary (default: dist/hangman).
import { spawn, spawnSync } from "node:child_process";
import fs from "node:fs";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const here = path.dirname(fileURLToPath(import.meta.url));
const repo = path.resolve(here, "../../..");
const shell = path.join(repo, "integrations/hax/hangman-bash");
const skill = path.join(repo, "integrations/hax/skill");
const hangmanBin = process.env.HANGMAN_TEST_BIN || path.join(repo, "dist/hangman");
const haxBin = process.env.HAX_BIN || "hax";
const CASE_DEADLINE_MS = 60_000;

if (!fs.existsSync(hangmanBin)) {
	console.error(`no hangman binary at ${hangmanBin}: run make build, or set HANGMAN_TEST_BIN`);
	process.exit(1);
}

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
// Rules whose tests fail: the local test names a context bound for hangman.
const failingRules = rules.replace('local   = ["echo hi"]', 'local   = ["kubectl --context prod get pods"]');

/** The environment, without what the user's own session would add. */
function cleanEnv(extra) {
	const env = { ...process.env };
	for (const k of Object.keys(env)) {
		if (k.startsWith("HANGMAN_") || k.startsWith("HAX_") || k.startsWith("OPENCODE")) delete env[k];
	}
	for (const k of ["CLAUDE_CODE_SESSION_ID", "PI_SESSION_ID", "AI_AGENT"]) delete env[k];
	return { ...env, ...extra };
}

function which(name) {
	return spawnSync("bash", ["-c", `command -v ${name}`], { encoding: "utf8" }).stdout.trim();
}

/** Writes an executable file. */
function script(file, text) {
	fs.writeFileSync(file, text, { mode: 0o755 });
}

/** Waits for PRED to return something truthy and returns it, or false once
 * MS have passed. It polls: no event announces a file or a process's end. */
async function until(pred, ms = CASE_DEADLINE_MS) {
	const end = Date.now() + ms;
	for (;;) {
		const v = pred();
		if (v) return v;
		if (Date.now() >= end) return false;
		await new Promise((r) => setTimeout(r, 10));
	}
}

function alive(pid) {
	try {
		process.kill(pid, 0);
		return true;
	} catch {
		return false;
	}
}

/** A client.toml under DIR/hangman, with the broker at URL. */
function clientConfig(dir, url, body) {
	fs.mkdirSync(path.join(dir, "hangman"), { recursive: true });
	fs.writeFileSync(path.join(dir, "hangman/client.toml"), `url = "${url}"\n${body}`);
}

// ---------------------------------------------------------------------------
// The shell, run as hax runs it.

/** What the shell cases share: configs, stubs and a PATH. */
function shellFixture() {
	const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "hangman-hax-shell-test-"));
	const closed = "http://127.0.0.1:9";
	clientConfig(path.join(tmp, "good"), closed, rules);
	clientConfig(path.join(tmp, "failing"), closed, failingRules);
	clientConfig(path.join(tmp, "unreadable"), closed, '[[route.rule]]\nto = "hangman"\ncontxts = ["prod"]\n');
	// What a command finds on PATH: a kubectl that says so if it ever runs,
	// and a hangman that prints its arguments.
	const bin = path.join(tmp, "bin");
	fs.mkdirSync(bin);
	script(path.join(bin, "kubectl"), `#!/bin/sh\necho ran > "${tmp}/kubectl-ran"\n`);
	script(path.join(bin, "hangman"), '#!/bin/sh\necho "hangman-stub $*"\n');
	// The stub runs the real hangman, except for what STUB_MODE changes.
	const stub = path.join(tmp, "stub-hangman");
	script(
		stub,
		`#!/usr/bin/env bash
if [ "$1 $2 \${STUB_MODE:-}" = "route --test read-stdin" ]; then
	cat >/dev/null
fi
if [ "$1 $2" = "route --json" ]; then
	case \${STUB_MODE:-} in
	garbage) echo "not a decision"; exit 0 ;;
	local-exit-1) echo '{"to": "local"}'; exit 1 ;;
	hang) echo $$ > "${tmp}/hang.pid"; exec sleep 1000 ;;
	record) tee "${tmp}/received" | "${hangmanBin}" "$@"; exit ;;
	esac
fi
exec "${hangmanBin}" "$@"
`,
	);
	// A PATH with bash and timeout on it, and no jq.
	const nojq = path.join(tmp, "nojq");
	fs.mkdirSync(nojq);
	for (const p of ["bash", "timeout"]) fs.symlinkSync(which(p), path.join(nojq, p));
	return {
		tmp,
		stub,
		nojq,
		// Everything the shell printed, for the last case.
		outputs: [],
		env: (extra) =>
			cleanEnv({ PATH: `${bin}:${process.env.PATH}`, XDG_CONFIG_HOME: path.join(tmp, "good"), HANGMAN_BIN: hangmanBin, ...extra }),
		ran: () => fs.existsSync(path.join(tmp, "ran")) || fs.existsSync(path.join(tmp, "kubectl-ran")),
	};
}

/** Runs PROGRAM with ARGS and INPUT on its stdin, or none, as hax closes it. */
function run(fx, program, args, extra, input) {
	fs.rmSync(path.join(fx.tmp, "ran"), { force: true });
	fs.rmSync(path.join(fx.tmp, "kubectl-ran"), { force: true });
	const r = spawnSync(program, args, {
		cwd: fx.tmp,
		env: fx.env(extra),
		encoding: "utf8",
		input,
		stdio: [input === undefined ? "ignore" : "pipe", "pipe", "pipe"],
		timeout: CASE_DEADLINE_MS,
	});
	fx.outputs.push(r.stdout + r.stderr);
	return { status: r.status, stdout: r.stdout, stderr: r.stderr, ran: fx.ran(), error: r.error };
}

/** Runs the shell with ARGS. */
const sh = (fx, args, extra = {}) => run(fx, shell, args, extra);
/** Runs bash with ARGS and the shell as its BASH_ENV, as maki runs a command. */
const viaBashEnv = (fx, args, extra = {}, input) => run(fx, "bash", args, { BASH_ENV: shell, ...extra }, input);

/** hangman route's own reason for COMMAND, under the good config. */
function routeReason(fx, command) {
	const r = spawnSync(hangmanBin, ["route", "--json", "--bash", "-"], { env: fx.env(), input: command, encoding: "utf8" });
	return JSON.parse(r.stdout).reason;
}

// A command that would leave a mark if it ran.
const touch = (fx) => `touch "${fx.tmp}/ran"`;
const show = (r) => `exit ${r.status}, stdout: ${JSON.stringify(r.stdout)}, stderr: ${JSON.stringify(r.stderr)}`;
// notRun: the command didn't run, and the agent was told, with TEXT.
const notRun = (r, text) => [
	[r.status === 126 && r.stdout === "" && r.stderr.includes(text), `want exit 126 saying '${text}'; got ${show(r)}`],
	[!r.ran, "the command did not run"],
];

const tricky = "printf '%s\\n' \"it's $HOME\" \\\n  'ünï`code`' && echo \"a\\\"b\" # trailing\n\n";

const shellCases = [
	{
		name: "a local command runs in bash: its output, exit status and $0 are bash's",
		check: (fx) => {
			const r = sh(fx, ["-c", 'echo "local-ok from $0"; exit 3']);
			return [[r.status === 3 && r.stdout === "local-ok from bash\n" && r.stderr === "", show(r)]];
		},
	},
	{
		name: "bash and hangman route each get the command byte for byte",
		check: (fx) => {
			const r = sh(fx, ["-c", tricky], { HANGMAN_BIN: fx.stub, STUB_MODE: "record" });
			const plain = spawnSync("bash", ["-c", tricky], { env: fx.env(), encoding: "utf8" });
			const received = fs.existsSync(path.join(fx.tmp, "received")) ? fs.readFileSync(path.join(fx.tmp, "received"), "utf8") : "";
			return [
				[r.status === plain.status && r.stdout === plain.stdout, `want ${JSON.stringify(plain.stdout)}; got ${show(r)}`],
				[received === tricky, `hangman route got ${JSON.stringify(received)}`],
			];
		},
	},
	{
		name: "the command's bash gets no shell options of the routing shell's, even with SHELLOPTS exported",
		check: (fx) => {
			const cmd = 'echo "$SHELLOPTS"';
			const env = { SHELLOPTS: "braceexpand:hashall:interactive-comments" };
			const r = sh(fx, ["-c", cmd], env);
			const plain = spawnSync("bash", ["-c", cmd], { env: fx.env(env), encoding: "utf8" });
			return [[r.stdout === plain.stdout, `want ${JSON.stringify(plain.stdout)}; got ${show(r)}`]];
		},
	},
	{
		name: "a command that runs gets HANGMAN_WAIT=15m and HANGMAN_HARNESS=hax, unless they are set or OpenCode runs it",
		check: (fx) => {
			const cmd = 'echo "$HANGMAN_WAIT $HANGMAN_HARNESS"';
			const unset = sh(fx, ["-c", cmd]);
			const set = sh(fx, ["-c", cmd], { HANGMAN_WAIT: "2m", HANGMAN_HARNESS: "other" });
			// OpenCode sets OPENCODE_TERMINAL for every command it runs; the
			// client labels its agent's requests from OPENCODE_SESSION_ID.
			const opencode = sh(fx, ["-c", cmd], { OPENCODE_TERMINAL: "1" });
			return [
				[unset.stdout === "15m hax\n", show(unset)],
				[set.stdout === "2m other\n", show(set)],
				[opencode.stdout === "15m \n", show(opencode)],
			];
		},
	},
	{
		name: "a command bound for hangman is not run, and the agent gets hangman's reason, unchanged",
		check: (fx) => {
			const cmd = "kubectl --context prod get pods | head -1";
			const r = sh(fx, ["-c", cmd]);
			const want = routeReason(fx, cmd).replace(/\n*$/, "\n");
			return [
				...notRun(r, 'kube context "prod" (route rule 1)'),
				[r.stderr === want, `want the reason ${JSON.stringify(want)}; got ${JSON.stringify(r.stderr)}`],
				[r.stderr.includes("hangman run -d") && r.stderr.includes("Note: test note"), "the reason says how to run it, with the rule's note"],
			];
		},
	},
	{
		name: "a kubectl call with no context is not run",
		check: (fx) => notRun(sh(fx, ["-c", "kubectl get pods"]), "kubectl names no kube context"),
	},
	{
		name: "a heredoc fed to bash, and a host bound for hangman, are read too",
		check: (fx) => [
			...notRun(sh(fx, ["-c", "bash <<'EOF'\nkubectl --context prod get pods\nEOF"]), 'kube context "prod"'),
			...notRun(sh(fx, ["-c", "curl -s https://grafana.internal.example.com/api/health"]), "grafana.internal.example.com"),
		],
	},
	{
		name: "hangman run's own arguments are bound for the broker, so it runs here",
		check: (fx) => {
			const r = sh(fx, ["-c", "hangman run -d 'list pods' -- kubectl --context prod get pods | cat"]);
			return [[r.status === 0 && r.stdout === "hangman-stub run -d list pods -- kubectl --context prod get pods\n", show(r)]];
		},
	},
	{
		name: "rules that fail their tests block every command",
		check: (fx) => {
			const r = sh(fx, ["-c", touch(fx)], { XDG_CONFIG_HOME: path.join(fx.tmp, "failing") });
			return [
				...notRun(r, "routing is not working"),
				[r.stderr.includes("FAIL  local    kubectl --context prod get pods"), "the reason names the failing test"],
				[r.stderr.includes("Tell the user"), "the reason tells the agent to tell the user"],
			];
		},
	},
	{
		name: "a config hangman can't read blocks every command",
		check: (fx) => notRun(sh(fx, ["-c", touch(fx)], { XDG_CONFIG_HOME: path.join(fx.tmp, "unreadable") }), "contxts"),
	},
	{
		name: "a missing hangman blocks every command",
		check: (fx) => notRun(sh(fx, ["-c", touch(fx)], { HANGMAN_BIN: "/nonexistent/hangman" }), "/nonexistent/hangman"),
	},
	{
		name: "output that isn't a decision, or a local one with exit 1, blocks the command",
		check: (fx) => [
			...notRun(sh(fx, ["-c", touch(fx)], { HANGMAN_BIN: fx.stub, STUB_MODE: "garbage" }), "could not decide"),
			...notRun(sh(fx, ["-c", touch(fx)], { HANGMAN_BIN: fx.stub, STUB_MODE: "local-exit-1" }), "could not decide"),
		],
	},
	{
		name: "a hangman route that never answers blocks the command",
		check: (fx) =>
			notRun(sh(fx, ["-c", touch(fx)], { HANGMAN_BIN: fx.stub, STUB_MODE: "hang", HANGMAN_ROUTE_TIMEOUT: "1" }), "timed out after 1s"),
	},
	{
		name: "a stop while hangman route runs ends it too: it runs in the process group hax signals",
		check: async (fx) => {
			const pidFile = path.join(fx.tmp, "hang.pid");
			fs.rmSync(pidFile, { force: true });
			// Like hax: the shell leads a session and process group of its own.
			const child = spawn(shell, ["-c", "true"], {
				cwd: fx.tmp,
				env: fx.env({ HANGMAN_BIN: fx.stub, STUB_MODE: "hang", HANGMAN_ROUTE_TIMEOUT: "60" }),
				detached: true,
				stdio: "ignore",
			});
			const exited = new Promise((r) => child.on("exit", (code, signal) => r({ code, signal })));
			const pid = await until(() => fs.existsSync(pidFile) && Number(fs.readFileSync(pidFile, "utf8")));
			process.kill(-child.pid, "SIGTERM");
			const exit = await exited;
			const gone = await until(() => !alive(pid), 5_000);
			if (!gone) process.kill(pid, "SIGKILL");
			return [
				[exit.signal === "SIGTERM", `the shell ended on the signal: ${JSON.stringify(exit)}`],
				[gone, `hangman route (pid ${pid}) ended with it`],
			];
		},
	},
	{
		name: "without jq, every command is blocked",
		check: (fx) => notRun(sh(fx, ["-c", touch(fx)], { PATH: fx.nojq }), "jq is not installed"),
	},
	{
		name: "arguments other than -c COMMAND run nothing",
		check: (fx) =>
			[[], ["-c"], ["-lc", touch(fx)], ["-c", touch(fx), "extra"], [touch(fx)]].flatMap((args) =>
				notRun(sh(fx, args), "nothing was run"),
			),
	},
	{
		name: "as BASH_ENV, a local command runs in its own bash, with its arguments, stdin and exit status",
		check: (fx) => {
			const r = viaBashEnv(fx, ["-c", 'printf "%s|" "$0" "$@"; cat; exit 3', "name", "a b", "c"], {}, "from stdin");
			// The check runs in that bash's place, on its stdin: it must leave it be.
			const reads = viaBashEnv(fx, ["-c", "cat"], { HANGMAN_BIN: fx.stub, STUB_MODE: "read-stdin" }, "from stdin");
			return [
				[r.status === 3 && r.stdout === "name|a b|c|from stdin" && r.stderr === "", show(r)],
				[reads.stdout === "from stdin", `with a hangman that reads its stdin: ${show(reads)}`],
			];
		},
	},
	{
		name: "as BASH_ENV, it leaves nothing in that bash but the environment a command gets",
		check: (fx) => {
			// The : is for bash's own PIPESTATUS, set once a command has run.
			const cmd = ':; compgen -v; compgen -A function; echo "options $-"';
			const plain = spawnSync("bash", ["-c", cmd], { env: fx.env(), encoding: "utf8" }).stdout.split("\n");
			const added = viaBashEnv(fx, ["-c", cmd]).stdout.split("\n").filter((l) => !plain.includes(l));
			const values = viaBashEnv(fx, ["-c", 'echo "$HANGMAN_WAIT $HANGMAN_HARNESS"']);
			const set = viaBashEnv(fx, ["-c", 'echo "$HANGMAN_WAIT $HANGMAN_HARNESS"'], { HANGMAN_WAIT: "2m", HANGMAN_HARNESS: "other" });
			return [
				[added.join() === "HANGMAN_HARNESS", `it added: ${added}`],
				[values.stdout === " maki\n", show(values)],
				[set.stdout === "2m other\n", show(set)],
			];
		},
	},
	{
		name: "as BASH_ENV, it blocks a command bound for hangman, and any command when routing is broken",
		check: (fx) => [
			...notRun(viaBashEnv(fx, ["-c", "kubectl --context prod get pods"]), 'kube context "prod" (route rule 1)'),
			...notRun(viaBashEnv(fx, ["-c", touch(fx)], { XDG_CONFIG_HOME: path.join(fx.tmp, "failing") }), "routing is not working"),
			...notRun(viaBashEnv(fx, ["-c", touch(fx)], { HANGMAN_BIN: "/nonexistent/hangman" }), "/nonexistent/hangman"),
		],
	},
	{
		name: "as BASH_ENV, it checks a bash that runs a command, not the ones that command starts, nor a script file's",
		check: (fx) => {
			const file = path.join(fx.tmp, "script.sh");
			fs.writeFileSync(file, 'kubectl --context prod get pods\necho "script $1 ${BASH_ENV-unset}"\n');
			const inner = viaBashEnv(fx, ["-c", `bash "${file}" inner; bash -c 'echo "\${BASH_ENV-unset}"'`]);
			const direct = viaBashEnv(fx, [file, "direct"]);
			// Not even when routing is broken, which blocks any command.
			const broken = viaBashEnv(fx, [file, "broken"], { XDG_CONFIG_HOME: path.join(fx.tmp, "failing") });
			return [
				[inner.stdout === "script inner unset\nunset\n" && inner.ran, show(inner)],
				[direct.stdout === "script direct unset\n" && direct.ran, show(direct)],
				[broken.stdout === "script broken unset\n" && broken.ran, show(broken)],
			];
		},
	},
	{
		name: "as BASH_ENV, a shell that isn't executable blocks the command",
		check: (fx) => {
			const copy = path.join(fx.tmp, "not-executable");
			fs.writeFileSync(copy, fs.readFileSync(shell), { mode: 0o644 });
			return notRun(viaBashEnv(fx, ["-c", touch(fx)], { BASH_ENV: copy }), "Permission denied");
		},
	},
	{
		name: "--check says where a command runs, and runs nothing",
		check: (fx) => {
			const r = sh(fx, ["--check", touch(fx)]);
			return [
				[r.status === 0 && r.stdout === "" && r.stderr === "" && !r.ran, show(r)],
				...notRun(sh(fx, ["--check", "kubectl --context prod get pods"]), 'kube context "prod"'),
			];
		},
	},
	{
		name: "nothing the shell told the agent in these cases calls a machine vm-ops or vm-dev",
		check: (fx) => {
			const named = fx.outputs.filter((o) => /vm-(ops|dev)/.test(o));
			return [[fx.outputs.length > 20 && named.length === 0, `${fx.outputs.length} outputs; naming them: ${named.join(" | ")}`]];
		},
	},
];

// ---------------------------------------------------------------------------
// The real hax.

/** A broker that leaves every request pending and records what it gets, in
 * memory and, one line per call, in LOG. */
function fakeBroker(log) {
	const calls = [];
	const posts = [];
	const watchers = new Set();
	const sockets = new Set();
	const server = http.createServer((req, res) => {
		let body = "";
		req.on("data", (c) => (body += c));
		req.on("end", () => {
			const p = req.url.split("?")[0];
			const call = `${req.method} ${p.replace(/[0-9a-f-]{36}$/, "ID")}`;
			calls.push(call);
			fs.appendFileSync(log, `${call}\n`);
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

/** The mock provider's script: one turn per step, which is the answer
 * (a string), a call to another tool ({tool, args}) or a bash call. */
function mockScript(steps) {
	const turns = steps.map((s) => {
		if (typeof s === "string") return `text ${s}`;
		if (s.tool) return `tool ${s.tool} ${JSON.stringify(s.args)}`;
		return `tool bash ${JSON.stringify(s)}`;
	});
	return `${turns.join("\nend-turn\n")}\nend-turn\n`;
}

/** Resolves to what P resolves to, or to false once MS have passed. */
function settle(p, ms = CASE_DEADLINE_MS) {
	let timer;
	return Promise.race([p, new Promise((r) => (timer = setTimeout(r, ms, false)))]).finally(() => clearTimeout(timer));
}

/** Runs hax in one-shot mode, with the mock provider making STEPS. DURING
 * runs while hax does; AFTER, once hax has exited, before the broker closes. */
async function runHax({ name, steps, config = rules, settings = { bash: { shell } }, env: extra = {}, during, after }) {
	const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "hangman-hax-test-"));
	const work = path.join(tmp, "work");
	fs.mkdirSync(work);
	const broker = fakeBroker(path.join(work, "calls.log"));
	const url = await broker.listen();
	const bin = path.join(tmp, "bin");
	fs.mkdirSync(bin);
	fs.symlinkSync(hangmanBin, path.join(bin, "hangman"));
	script(path.join(bin, "kubectl"), `#!/bin/sh\necho ran > "${tmp}/kubectl-ran"\n`);
	const xdg = path.join(tmp, "xdg");
	clientConfig(xdg, url, config);
	fs.mkdirSync(path.join(xdg, "hax/skills"), { recursive: true });
	fs.writeFileSync(path.join(xdg, "hax/config.json"), JSON.stringify(settings));
	fs.symlinkSync(skill, path.join(xdg, "hax/skills/hangman"));
	fs.writeFileSync(path.join(tmp, "script.txt"), mockScript(steps));
	const env = cleanEnv({
		PATH: `${bin}:${process.env.PATH}`,
		XDG_CONFIG_HOME: xdg,
		XDG_STATE_HOME: path.join(tmp, "state"),
		XDG_CACHE_HOME: path.join(tmp, "cache"),
		HANGMAN_URL: url,
		HAX_PROVIDER: "mock",
		HAX_MOCK_SCRIPT: path.join(tmp, "script.txt"),
		HAX_TRANSCRIPT: path.join(tmp, "transcript.txt"),
		...extra,
	});
	const hax = spawn(haxBin, ["--json", "go"], { cwd: work, env, stdio: ["ignore", "pipe", "pipe"] });
	const records = [];
	let stderr = "";
	let buf = "";
	hax.stderr.on("data", (d) => (stderr += d));
	hax.stdout.on("data", (d) => {
		buf += d;
		let i;
		while ((i = buf.indexOf("\n")) >= 0) {
			const line = buf.slice(0, i);
			buf = buf.slice(i + 1);
			try {
				records.push(JSON.parse(line));
			} catch {
				// Not a record.
			}
		}
	});
	const exited = new Promise((r) => hax.on("close", (code, signal) => r({ code, signal })));
	let timer;
	const deadline = new Promise((_, reject) => {
		timer = setTimeout(() => reject(new Error(`${name}: hax did not exit within ${CASE_DEADLINE_MS / 1000}s\n${stderr}`)), CASE_DEADLINE_MS);
	});
	try {
		const work = (async () => {
			if (during) await Promise.race([during({ broker, hax }), exited]);
			return exited;
		})();
		const exit = await Promise.race([work, deadline]);
		if (after) await settle(after({ broker }));
		const read = (f) => (fs.existsSync(f) ? fs.readFileSync(f, "utf8") : "");
		return {
			exit,
			results: records.filter((r) => r.kind === "tool_result").map((r) => r.output ?? ""),
			result: records.find((r) => r.type === "result") ?? {},
			calls: [...broker.calls],
			posts: broker.posts,
			kubectlRan: fs.existsSync(path.join(tmp, "kubectl-ran")),
			transcript: read(env.HAX_TRANSCRIPT),
			stderr,
		};
	} finally {
		clearTimeout(timer);
		if (hax.exitCode === null && hax.signalCode === null) hax.kill("SIGKILL");
		broker.close();
		fs.rmSync(tmp, { recursive: true, force: true });
	}
}

const pendingRun = "hangman run -d 'e2e test' -- kubectl --context prod get pods";
const sawLongPoll = (calls) => calls.includes("GET /v1/requests/ID");
const sawWithdrawal = (calls) => calls.includes("DELETE /v1/requests/ID");
// A client killed outright withdraws nothing itself: its guard does, after
// hax has exited.
const awaitWithdrawal = ({ broker }) => broker.until(sawWithdrawal);
const interruptAfterLongPoll = async ({ broker, hax }) => {
	await broker.until(sawLongPoll);
	hax.kill("SIGINT");
};
// A step that waits for the request's long-poll, so the model's next step
// can't come before the request is pending.
const awaitLongPoll = { command: "until grep -qx 'GET /v1/requests/ID' calls.log; do sleep 0.05; done" };

const haxCases = [
	{
		name: "hax runs its bash commands in hangman-bash: one bound for hangman is not run, and the model gets the reason",
		steps: [{ command: "kubectl --context prod get pods | head -1" }, "done"],
		check: (r) => [
			[r.results[0]?.includes('kube context "prod" (route rule 1)'), `the model got the reason: ${r.results[0]}`],
			[r.results[0]?.includes("Note: test note") && r.results[0]?.endsWith("[exit 126]"), "with the rule's note and exit 126"],
			[!r.kubectlRan, "kubectl did not run here"],
			[!r.calls.some((c) => c.startsWith("POST")), "nothing was submitted to the broker"],
			[r.result.outcome === "complete", `outcome: ${r.result.outcome}`],
		],
	},
	{
		name: "a local command runs, and the system prompt lists the skill and names hangman-bash as the shell",
		steps: [{ command: "echo local-ok" }, "done"],
		check: (r) => [
			[r.results[0] === "local-ok\n", `echo ran: ${JSON.stringify(r.results[0])}`],
			[r.transcript.includes("- hangman: Commands that need a protected environment"), "the skill is listed"],
			[r.transcript.includes(`Command shell: ${shell}`), "the Environment names hangman-bash"],
			[!/vm-(ops|dev)/.test(fs.readFileSync(path.join(skill, "SKILL.md"), "utf8")), "the skill calls no machine vm-ops or vm-dev"],
		],
	},
	{
		name: "SIGINT, as Esc Esc, on a pending hangman run withdraws the request, which hax labels",
		steps: [{ command: pendingRun }, "done"],
		during: interruptAfterLongPoll,
		check: (r) => [
			[r.calls.includes("DELETE /v1/requests/ID"), `the broker saw the withdrawal: ${r.calls}`],
			[r.result.outcome === "interrupted" && r.exit.code === 130, `outcome ${r.result.outcome}, exit ${r.exit.code}`],
			[r.posts[0]?.session?.harness === "hax", `the request names the harness: ${JSON.stringify(r.posts[0]?.session)}`],
			[r.posts[0]?.session?.name === "work", "and the directory it came from"],
		],
	},
	{
		name: "a pending hangman run past its bash timeout continues as a task, and task_wait's kill withdraws it",
		steps: [
			{ command: pendingRun, timeout_seconds: 1, name: "req" },
			awaitLongPoll,
			{ tool: "task_wait", args: { id: "req", kill: true } },
			"done",
		],
		check: (r) => [
			[r.results[0]?.includes("[detached as task req after 1s timeout]"), `the call moved to the background: ${r.results[0]}`],
			[r.calls.includes("DELETE /v1/requests/ID"), `the broker saw the withdrawal: ${r.calls}`],
			[r.result.outcome === "complete", `outcome: ${r.result.outcome}`],
		],
	},
	{
		// hax kills the tasks of a conversation it leaves with SIGKILL alone,
		// at the end of a one-shot run and on quit, /new and /resume, so the
		// client can't withdraw its request: the withdrawal is its guard's.
		name: "a task still running when hax leaves the conversation is killed outright, and the client's guard withdraws its request",
		steps: [{ command: pendingRun, timeout_seconds: 1 }, awaitLongPoll, "done"],
		after: awaitWithdrawal,
		check: (r) => [
			[r.results[0]?.includes("[detached as task"), `the call moved to the background: ${r.results[0]}`],
			[r.calls.includes("GET /v1/requests/ID"), `the request was pending: ${r.calls}`],
			[r.result.outcome === "complete" && r.exit.code === 0, `outcome ${r.result.outcome}, exit ${r.exit.code}`],
			[sawWithdrawal(r.calls), `the guard's withdrawal reached the broker: ${r.calls}`],
		],
	},
	{
		name: "with bash.timeout_grace 0, hax sends SIGKILL at once, and the client's guard withdraws the request",
		steps: [{ command: pendingRun }, "done"],
		env: { HAX_BASH_TIMEOUT_GRACE: "0" },
		during: interruptAfterLongPoll,
		after: awaitWithdrawal,
		check: (r) => [
			[r.calls.includes("POST /v1/requests"), `the request was submitted: ${r.calls}`],
			[sawWithdrawal(r.calls), `the guard's withdrawal reached the broker: ${r.calls}`],
		],
	},
	{
		name: "control: when bash.shell names nothing executable, hax runs its own bash, and nothing is routed",
		steps: [{ command: "kubectl --context prod get pods" }, "done"],
		settings: { bash: { shell: "/nonexistent/hangman-bash" } },
		check: (r) => [
			[r.kubectlRan, "kubectl ran here"],
			[r.stderr.includes("bash.shell: '/nonexistent/hangman-bash' not found or not executable; using default"), `hax warned: ${r.stderr}`],
		],
	},
];

// ---------------------------------------------------------------------------

let failed = 0;
let total = 0;
function report(name, checks) {
	total++;
	const bad = checks.filter(([ok]) => !ok);
	console.log(`${bad.length ? "FAIL" : "ok  "}  ${name}`);
	for (const [, what] of bad) console.log(`      ${what}`);
	if (bad.length) failed++;
}

console.log("== hangman-bash, run as hax and maki run it");
const fx = shellFixture();
try {
	for (const c of shellCases) {
		let checks;
		try {
			checks = await c.check(fx);
		} catch (err) {
			checks = [[false, String(err?.stack ?? err)]];
		}
		report(c.name, checks);
	}
} finally {
	fs.rmSync(fx.tmp, { recursive: true, force: true });
}

console.log(`== hax (${spawnSync(haxBin, ["--version"], { encoding: "utf8" }).stdout?.trim() || `${haxBin}: not found`})`);
for (const c of haxCases) {
	let checks;
	try {
		const r = await runHax(c);
		checks = c.check(r);
		if (checks.some(([ok]) => !ok)) checks.push([false, `stderr: ${r.stderr.slice(-2000)}`]);
	} catch (err) {
		checks = [[false, String(err?.stack ?? err)]];
	}
	report(c.name, checks);
}

console.log(failed ? `${failed} of ${total} cases failed` : `${total} cases passed`);
process.exit(failed ? 1 : 0);
