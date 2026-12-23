// Package analyze extracts what a request does, for the operator's review:
// the programs it calls or the modules it imports, the AWS profiles and kube
// contexts it names, the variables it sets, and flags for constructs that
// hide what runs. It is advisory: eval and variables can hide a call, and the
// payload itself is always shown in full.
package analyze

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jvinet/hangman/internal/escape"
	"github.com/jvinet/hangman/internal/protocol"
)

// Flag kinds.
const (
	FlagEval           = "eval"
	FlagSource         = "source"
	FlagDynamicCommand = "dynamic-command"
	FlagDecodeExec     = "decode-exec"
	FlagDownloadExec   = "download-exec"
	FlagPythonExec     = "python-exec"
	FlagDynamicImport  = "dynamic-import"
	FlagParseError     = "parse-error"
	FlagText           = "text"
	FlagLongLine       = "long-line"
	FlagEncoding       = "encoding"
)

// LongLine is the length, in characters, past which a line is flagged.
const LongLine = 200

// maxNesting bounds how deep shell code inside shell code is parsed (bash -c,
// eval, su -c, trap, script -c), and, in one piece of code, how many commands
// that run commands are followed (find -exec find -exec). It keeps the analysis
// linear in the size of the request, which an agent writes.
const maxNesting = 4

// Flag is one construct the operator should look at.
type Flag struct {
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
	Line   int    `json:"line,omitempty"`
}

// Analysis is what hangman extracted from one request.
type Analysis struct {
	ParseError string   `json:"parse_error,omitempty"`
	Calls      []string `json:"calls,omitempty"`
	Imports    []string `json:"imports,omitempty"`
	Profiles   []string `json:"profiles,omitempty"`
	Contexts   []string `json:"contexts,omitempty"`
	Variables  []string `json:"variables,omitempty"`
	Flags      []Flag   `json:"flags,omitempty"`

	// Set only when routing (see Analyzer.Routing).
	Invocations []Invocation `json:"invocations,omitempty"`
	Hosts       []string     `json:"hosts,omitempty"`
	// Waits is set when a command calls hangman run or hangman wait, which
	// wait for the operator.
	Waits bool `json:"waits,omitempty"`
}

// Invocation is one program a command runs, after wrappers such as sudo and
// env are followed: its base name and its arguments. An argument built at
// run time ($VAR, $(...)) is empty.
type Invocation struct {
	Program string   `json:"program"`
	Args    []string `json:"args"`
}

// Columns returns the entries for the list view's CALLS column: the
// programs called, or for python, the top-level modules imported.
func (a *Analysis) Columns() []string {
	if len(a.Imports) == 0 {
		return a.Calls
	}
	var out []string
	for _, m := range a.Imports {
		out = appendUnique(out, TopModule(m))
	}
	return out
}

// TopModule returns the top-level package of a dotted module name.
func TopModule(m string) string {
	m = strings.TrimLeft(m, ".")
	top, _, _ := strings.Cut(m, ".")
	return top
}

// Analyzer analyzes requests. Python is the interpreter argv used to parse
// python scripts with the ast module; it runs as the account that runs
// hangman, and ast.parse never executes the script.
type Analyzer struct {
	Python  []string
	Timeout time.Duration

	// Routing analyzes a command the way hangman route needs it in vm-dev.
	// A call to hangman itself is skipped, since its arguments are bound
	// for vm-ops, except to see whether it waits for the operator (Waits),
	// every program run is recorded with its arguments (Invocations), and
	// the hosts that network clients are pointed at are collected (Hosts).
	Routing bool
}

// Analyze inspects a validated request.
func (z *Analyzer) Analyze(ctx context.Context, req *protocol.Request) Analysis {
	var a Analysis
	switch req.Kind {
	case protocol.KindExec:
		// No shell: argv[0] is a program even when bash has a builtin of
		// that name (printf, echo, test).
		a.Calls = appendUnique(a.Calls, req.Argv[0])
		w := z.newWalker(&a)
		w.command(req.Argv, nil, req.Argv, 1)
		z.pythonSnippets(ctx, &a, *w.pySnippets)
		textFlags(&a, "argv", strings.Join(req.Argv, " "))
	case protocol.KindBash:
		w := z.newWalker(&a)
		if err := w.script(req.Script, 0); err != nil {
			a.ParseError = err.Error()
			a.addFlag(FlagParseError, "the script does not parse as bash: "+err.Error(), 0)
		}
		z.pythonSnippets(ctx, &a, *w.pySnippets)
		textFlags(&a, "script", req.Script)
	case protocol.KindPython:
		z.python(ctx, &a, req.Script, 0, true)
		if detail, at := encodingDetail("the script", req.Script, true); detail != "" {
			a.addFlag(FlagEncoding, detail, at)
		}
		textFlags(&a, "script", req.Script)
	}
	for _, f := range req.AuxFiles {
		textFlags(&a, "aux file "+f.Name, f.Body)
		if detail, _ := encodingDetail("aux file "+f.Name, f.Body, false); detail != "" {
			a.addFlag(FlagEncoding, detail, 0)
		}
	}
	return a
}

func (a *Analysis) addFlag(kind, detail string, line int) {
	f := Flag{Kind: kind, Detail: detail, Line: line}
	if !slices.Contains(a.Flags, f) {
		a.Flags = append(a.Flags, f)
	}
}

func (a *Analysis) addCall(name string) {
	if name != "" && !builtins[name] {
		a.Calls = appendUnique(a.Calls, name)
	}
}

func (a *Analysis) addInvocation(program string, args []string) {
	a.Invocations = append(a.Invocations, Invocation{Program: program, Args: append([]string{}, args...)})
}

func (a *Analysis) addImport(name string) {
	if name != "" {
		a.Imports = appendUnique(a.Imports, name)
	}
}

func appendUnique(list []string, s string) []string {
	if s == "" || slices.Contains(list, s) {
		return list
	}
	return append(list, s)
}

// textFlags flags characters that are escaped in the review, and lines too
// long to read at a glance.
func textFlags(a *Analysis, where, text string) {
	_, iss := escape.Lines(text)
	for _, d := range iss.Describe() {
		a.addFlag(FlagText, fmt.Sprintf("%s contains %s", where, d), 0)
	}
	long := 0
	first := 0
	for i, line := range strings.Split(text, "\n") {
		if utf8.RuneCountInString(line) > LongLine {
			long++
			if first == 0 {
				first = i + 1
			}
		}
	}
	if long > 0 {
		a.addFlag(FlagLongLine,
			fmt.Sprintf("%s has %d line(s) longer than %d characters", where, long, LongLine), first)
	}
}

// builtins are bash builtins and keywords. They are not programs, so they
// stay out of CALLS; eval, source and exec are flagged or unwrapped instead.
var builtins = setOf(
	":", ".", "[", "alias", "bg", "bind", "break", "builtin", "caller", "cd",
	"command", "compgen", "complete", "compopt", "continue", "declare", "dirs",
	"disown", "echo", "enable", "eval", "exec", "exit", "export", "false", "fc",
	"fg", "getopts", "hash", "help", "history", "jobs", "kill", "let", "local",
	"logout", "mapfile", "popd", "printf", "pushd", "pwd", "read", "readarray",
	"readonly", "return", "set", "shift", "shopt", "source", "suspend", "test",
	"times", "trap", "true", "type", "typeset", "ulimit", "umask", "unalias",
	"unset", "wait",
)

// IsBuiltin reports whether name is a bash builtin or keyword.
func IsBuiltin(name string) bool { return builtins[name] }

func setOf(items ...string) map[string]bool {
	m := make(map[string]bool, len(items))
	for _, s := range items {
		m[s] = true
	}
	return m
}
