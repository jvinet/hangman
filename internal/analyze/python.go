package analyze

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// pyAnalyzer reads a python script on stdin and prints what it imports, the
// commands it starts, and its exec/eval calls. It only parses: ast.parse
// never runs the script. Its argument says how python will get the script:
// "file" (a file or stdin), where python decodes it by its coding
// declaration, which ast.parse does with bytes, or "string" (python -c),
// where python ignores the declaration.
const pyAnalyzer = `
import ast, json, sys
DECODE = ("b64decode", "b32decode", "b16decode", "a85decode", "b85decode",
          "decodebytes", "unhexlify", "fromhex", "decompress", "marshal.loads",
          "pickle.loads", "codecs.decode")
FETCH = ("urlopen", "urlretrieve", "requests.get", "requests.post", "httpx.get",
         "httpx.post", "urllib3.request", "http.client.HTTPSConnection")
SUBPROC = {"subprocess.run", "subprocess.call", "subprocess.check_call",
           "subprocess.check_output", "subprocess.Popen", "subprocess.getoutput",
           "subprocess.getstatusoutput", "os.system", "os.popen", "os.execv",
           "os.execvp", "os.execvpe", "os.execl", "os.execlp", "os.spawnv",
           "os.spawnvp", "os.spawnl", "os.spawnlp", "os.posix_spawn",
           "os.posix_spawnp", "pty.spawn", "asyncio.create_subprocess_exec",
           "asyncio.create_subprocess_shell"}
SHELL = {"os.system", "os.popen", "subprocess.getoutput",
         "subprocess.getstatusoutput", "asyncio.create_subprocess_shell"}

def dotted(n):
    parts = []
    while isinstance(n, ast.Attribute):
        parts.append(n.attr)
        n = n.value
    if isinstance(n, ast.Name):
        parts.append(n.id)
        return ".".join(reversed(parts))
    return ""

def text(n):
    return n.value if isinstance(n, ast.Constant) and isinstance(n.value, str) else None

def calls_any(n, names):
    for c in ast.walk(n):
        if isinstance(c, ast.Call):
            d = dotted(c.func)
            for s in names:
                if d == s or d.endswith("." + s):
                    return d
    return ""

def main():
    out = {"imports": [], "flags": [], "argvs": [], "shells": [], "error": ""}
    src = sys.stdin.buffer.read()
    if sys.argv[1:] != ["file"]:
        src = src.decode("utf-8", "surrogateescape")
    try:
        tree = ast.parse(src)
    except SyntaxError as e:
        out["error"] = "line %s: %s" % (e.lineno, e.msg)
        return out
    except (ValueError, RecursionError, MemoryError, LookupError, UnicodeError) as e:
        out["error"] = str(e)[:200]
        return out
    for node in ast.walk(tree):
        line = getattr(node, "lineno", 0)
        if isinstance(node, ast.Import):
            for a in node.names:
                out["imports"].append([a.name, line])
        elif isinstance(node, ast.ImportFrom):
            out["imports"].append(["." * node.level + (node.module or ""), line])
        elif isinstance(node, ast.Call):
            call(node, dotted(node.func), line, out)
    return out

def call(node, name, line, out):
    if name in ("exec", "eval", "compile", "builtins.exec", "builtins.eval"):
        out["flags"].append(["python-exec", name + "() runs a string as code", line])
        target = node.args[0] if node.args else node
        d = calls_any(target, DECODE)
        if d:
            out["flags"].append(["decode-exec", "%s() runs the output of %s()" % (name, d), line])
        f = calls_any(target, FETCH)
        if f:
            out["flags"].append(["download-exec", "%s() runs the output of %s()" % (name, f), line])
    elif name in ("__import__", "importlib.import_module", "importlib.__import__"):
        s = text(node.args[0]) if node.args else None
        if s:
            out["imports"].append([s, line])
        else:
            out["flags"].append(["dynamic-import", name + "() with a computed module name", line])
    elif name in SUBPROC:
        subprocess(node, name, line, out)

def subprocess(node, name, line, out):
    shell = name in SHELL or any(k.arg == "shell" and isinstance(k.value, ast.Constant) and k.value.value for k in node.keywords)
    first = node.args[0] if node.args else next((k.value for k in node.keywords if k.arg == "args"), None)
    if first is None:
        return
    s = text(first)
    if s is not None:
        (out["shells"] if shell else out["argvs"]).append([s if shell else [s], line])
        return
    if isinstance(first, (ast.List, ast.Tuple)) and first.elts and text(first.elts[0]) is not None:
        words = [text(e) or "" for e in first.elts]
        if shell:
            out["shells"].append([words[0], line])
        else:
            out["argvs"].append([words, line])
        return
    out["flags"].append(["dynamic-command", name + "() with a computed command", line])

print(json.dumps(main()))
`

type pyResult struct {
	Error   string   `json:"error"`
	Imports [][2]any `json:"imports"`
	Flags   [][3]any `json:"flags"`
	Argvs   [][2]any `json:"argvs"`
	Shells  [][2]any `json:"shells"`
}

// python analyzes a python script. line is non-zero for a snippet inside a
// bash script, and every finding is reported there. file says python reads
// the script from a file or stdin, so its coding declaration counts, rather
// than from `python -c`.
func (z *Analyzer) python(ctx context.Context, a *Analysis, src string, line int, file bool) {
	res, err := z.runPython(ctx, src, file)
	if err != nil {
		a.ParseError = "python analysis unavailable: " + err.Error()
		a.addFlag(FlagParseError, a.ParseError, line)
		return
	}
	if res.Error != "" {
		a.ParseError = res.Error
		a.addFlag(FlagParseError, "the script does not parse as python: "+res.Error, line)
		return
	}
	at := func(n any) int {
		if line > 0 {
			return line
		}
		return number(n)
	}
	for _, imp := range res.Imports {
		a.addImport(text(imp[0]))
	}
	for _, f := range res.Flags {
		a.addFlag(text(f[0]), text(f[1]), at(f[2]))
	}
	w := z.newWalker(a)
	for _, av := range res.Argvs {
		words := toStrings(av[0])
		w.command(words, nil, words, at(av[1]))
	}
	for _, sh := range res.Shells {
		w.nested(text(sh[0]), max(at(sh[1]), 1))
	}
}

func (z *Analyzer) pythonSnippets(ctx context.Context, a *Analysis, snippets []pySnippet) {
	for _, s := range snippets {
		var sub Analysis
		z.python(ctx, &sub, s.code, s.line, s.stdin)
		for _, imp := range sub.Imports {
			a.addImport(imp)
		}
		for _, c := range sub.Calls {
			a.addCall(c)
		}
		for _, f := range sub.Flags {
			a.addFlag(f.Kind, f.Detail, f.Line)
		}
		a.Profiles = mergeUnique(a.Profiles, sub.Profiles)
		a.Contexts = mergeUnique(a.Contexts, sub.Contexts)
		a.Hosts = mergeUnique(a.Hosts, sub.Hosts)
		a.Invocations = append(a.Invocations, sub.Invocations...)
	}
}

func mergeUnique(dst, src []string) []string {
	for _, s := range src {
		dst = appendUnique(dst, s)
	}
	return dst
}

func (z *Analyzer) runPython(ctx context.Context, src string, file bool) (pyResult, error) {
	if len(z.Python) == 0 {
		return pyResult{}, fmt.Errorf("no python interpreter is configured")
	}
	timeout := z.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	mode := "string"
	if file {
		mode = "file"
	}
	args := append(append([]string{}, z.Python[1:]...), "-I", "-S", "-c", pyAnalyzer, mode)
	cmd := exec.CommandContext(ctx, z.Python[0], args...)
	cmd.Stdin = strings.NewReader(src)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return pyResult{}, fmt.Errorf("%w: %s", err, firstLine(stderr.String()))
	}
	var res pyResult
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		return pyResult{}, fmt.Errorf("reading the analysis: %w", err)
	}
	return res, nil
}

// text, number and toStrings read the analyzer's JSON, where a field of
// the wrong type reads as empty.
func text(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func number(v any) int {
	if f, ok := v.(float64); ok {
		return int(f)
	}
	return 0
}

func toStrings(v any) []string {
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, e := range list {
		out = append(out, text(e))
	}
	return out
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
