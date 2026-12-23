package analyze

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jvinet/hangman/internal/protocol"
)

// Where an interpreter got its script from.
const (
	fromCode  = "code"
	fromStdin = "stdin"
	fromFile  = "file"
	fromNone  = "" // it ran nothing, or refused its options
)

// source names what src reads, given the code and the file the test put in
// its arguments.
func source(src scriptSource, code, file string) string {
	switch {
	case slices.Contains(src.code, code):
		return fromCode
	case src.stdin:
		return fromStdin
	case src.file == file:
		return fromFile
	}
	return fromNone
}

// forms are the ways to give a shell its script. CODE, FILE and EMPTY stand
// for the code, a script file, and a file with nothing in it.
var shellForms = []struct {
	args string
	want string
	in   string // the shells it was run in (see TestShellScript), besides bash
}{
	{"", fromStdin, "dash busybox mksh ksh zsh"},
	{"-c CODE", fromCode, "dash busybox mksh ksh zsh"},
	{"-lc CODE", fromCode, "dash busybox mksh ksh zsh"},
	{"-ec CODE", fromCode, "dash busybox mksh ksh zsh"},
	{"-c -l CODE", fromCode, "dash busybox mksh ksh zsh"},
	{"-c -- CODE", fromCode, "dash busybox mksh ksh zsh"},
	{"-c - CODE", fromCode, "dash busybox mksh ksh zsh"},
	{"-c -s CODE", fromCode, "dash busybox"},
	{"-c CODE FILE", fromCode, "dash busybox mksh ksh zsh"},
	{"-c -o errexit CODE", fromCode, "dash busybox mksh ksh zsh"},
	{"-o errexit -c CODE", fromCode, "dash busybox mksh ksh zsh"},
	{"-co errexit CODE", fromCode, "dash busybox mksh ksh zsh"},
	{"-oc errexit CODE", fromCode, "dash busybox"},
	{"-coO pipefail extglob CODE", fromCode, ""},
	{"-O extglob -c CODE", fromCode, ""},
	{"+c CODE", fromCode, "dash busybox zsh"},
	{"-rcfile EMPTY -c CODE", fromCode, ""},
	{"--rcfile EMPTY -c CODE", fromCode, ""},
	{"-init-file EMPTY -c CODE", fromCode, ""},
	{"-noprofile -norc -c CODE", fromCode, ""},
	{"-login -c CODE", fromCode, ""},
	{"-noediting -c CODE", fromCode, ""},
	{"-posix -c CODE", fromCode, ""},
	{"-verbose -c CODE", fromCode, ""},
	{"--norc --login -c CODE", fromCode, ""},
	{"-e", fromStdin, "dash busybox mksh ksh zsh"},
	{"-s FILE", fromStdin, "dash busybox mksh ksh zsh"},
	{"-xs", fromStdin, "dash busybox mksh ksh zsh"},
	{"-es FILE", fromStdin, ""},
	{"-s -- -c CODE", fromStdin, ""},
	{"-", fromStdin, "dash busybox mksh ksh zsh"},
	{"--", fromStdin, "dash busybox mksh ksh zsh"},
	{"-o errexit", fromStdin, "dash busybox mksh ksh zsh"},
	{"-euo errexit", fromStdin, "dash busybox mksh ksh zsh"},
	{"-norc", fromStdin, ""},
	{"-login -noprofile", fromStdin, ""},
	{"FILE", fromFile, "dash busybox mksh ksh zsh"},
	{"FILE -c CODE", fromFile, "dash busybox mksh ksh zsh"},
	{"-- FILE", fromFile, "dash busybox mksh ksh zsh"},
	{"-euo errexit FILE", fromFile, "dash busybox mksh ksh zsh"},
	{"-norc FILE", fromFile, ""},
	{"-restricted FILE", fromFile, ""},
}

// TestShellScript pins which of its arguments, or stdin, a shell runs. bash's
// answers are checked against the bash that runs the tests. The other shells'
// were taken the same way, from dash 0.5, busybox 1.38, mksh, loksh and
// zsh 5.9.
func TestShellScript(t *testing.T) {
	dir := t.TempDir()
	file, empty := filepath.Join(dir, "file.sh"), filepath.Join(dir, "empty")
	for name, body := range map[string]string{file: "echo file", empty: ""} {
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const code = "echo code"
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range shellForms {
		args := strings.Fields(f.args)
		for i, a := range args {
			args[i] = map[string]string{"CODE": code, "FILE": file, "EMPTY": empty}[a]
			if args[i] == "" {
				args[i] = a
			}
		}
		cmd := exec.Command(bash, args...)
		cmd.Env = []string{"HOME=" + dir, "PATH=" + os.Getenv("PATH")}
		cmd.Stdin = strings.NewReader("echo stdin")
		out, _ := cmd.Output()
		if ran := strings.TrimSpace(string(out)); ran != f.want {
			t.Errorf("bash %s ran %q, but the test says %q", f.args, ran, f.want)
		}
		for _, shell := range append([]string{"bash", "sh"}, strings.Fields(f.in)...) {
			if got := source(shellScript(shell, args), code, file); got != f.want {
				t.Errorf("%s %s: read %q, want %q", shell, f.args, got, f.want)
			}
		}
	}
}

// TestShellScriptElsewhere pins what the other shells do and bash doesn't.
func TestShellScriptElsewhere(t *testing.T) {
	cases := []struct {
		shells, args string
		code         []string
	}{
		{"zsh ksh mksh", "-oerrexit -c CODE", []string{"CODE"}},
		{"zsh ksh mksh", "-coerrexit CODE", []string{"CODE"}},
		{"zsh ksh mksh", "-onoclobber FILE", nil}, // the c is in the value
		{"zsh", "--emulate sh -c CODE", []string{"CODE"}},
		{"zsh", "--no-rcs -c CODE", []string{"CODE"}},
		{"zsh", "-c --errexit CODE", []string{"CODE"}},
		{"fish", "-c CODE", []string{"CODE"}},
		{"fish", "-lc CODE", []string{"CODE"}},
		{"fish", "-cCODE", []string{"CODE"}},
		{"fish", "--command CODE", []string{"CODE"}},
		{"fish", "--command=CODE", []string{"CODE"}},
		{"fish", "-c A -c B", []string{"A", "B"}},
		{"fish", "-C A -c B", []string{"A", "B"}},
		{"fish", "FILE -c CODE", nil},
	}
	for _, tc := range cases {
		for _, shell := range strings.Fields(tc.shells) {
			if got := shellScript(shell, strings.Fields(tc.args)); !slices.Equal(got.code, tc.code) {
				t.Errorf("%s %s: read %+v, want code %q", shell, tc.args, got, tc.code)
			}
		}
	}
	// The value of each of these is no code, and no file.
	for _, opt := range strings.Fields("-d --debug -o --debug-output -D --debug-stack-frames " +
		"-f --features -p --profile --profile-startup") {
		if got := shellScript("fish", []string{opt, "V", "-c", "CODE"}); !slices.Equal(got.code, []string{"CODE"}) {
			t.Errorf("fish %s V -c CODE: read %+v", opt, got)
		}
	}
	got := shellScript("fish", []string{"--init-command", "A", "-c", "B"})
	if !slices.Equal(got.code, []string{"A", "B"}) {
		t.Errorf("fish --init-command A -c B: read %+v", got)
	}
	if got := shellScript("fish", []string{"-C", "A"}); !got.stdin {
		t.Errorf("fish -C A: read %+v, want stdin too", got)
	}
	// An argument built at run time may be options, or a file.
	for _, a := range []string{"", "$A", "$(a)", "`a`"} {
		for name, read := range map[string]func([]string) scriptSource{
			"bash":    func(args []string) scriptSource { return shellScript("bash", args) },
			"fish":    fishScript,
			"python3": pythonScript,
		} {
			if got := read([]string{a, "-c", "CODE"}); !slices.Equal(got.code, []string{"CODE"}) {
				t.Errorf("%s %q -c CODE: read %+v", name, a, got)
			}
			if got := read([]string{a}); got.stdin || got.file != "" {
				t.Errorf("%s %q: read %+v", name, a, got)
			}
		}
	}
	// So may the end of a cluster. Its letters are no options.
	for _, shell := range []string{"bash", "fish"} {
		if got := shellScript(shell, []string{"-i$Od", "-c", "CODE"}); !slices.Equal(got.code, []string{"CODE"}) {
			t.Errorf("%s -i$Od -c CODE: read %+v", shell, got)
		}
	}
}

// TestPythonScript is TestShellScript for python, checked against python3 when
// it is installed.
func TestPythonScript(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file.py")
	if err := os.WriteFile(file, []byte("print('file')"), 0o600); err != nil {
		t.Fatal(err)
	}
	const code = "print('code')"
	py, noPython := exec.LookPath("python3")
	for args, want := range map[string]string{
		"":                                      fromStdin,
		"-":                                     fromStdin,
		"-u -":                                  fromStdin,
		"-u":                                    fromStdin,
		"-W ignore":                             fromStdin,
		"-Wignore":                              fromStdin,
		"-IX dev":                               fromStdin,
		"-c CODE":                               fromCode,
		"-Ic CODE":                              fromCode,
		"-cCODE":                                fromCode,
		"-W ignore -c CODE":                     fromCode,
		"-IXdev -c CODE":                        fromCode,
		"--check-hash-based-pycs never -c CODE": fromCode,
		"FILE":                                  fromFile,
		"FILE -c CODE":                          fromFile,
		"-W ignore FILE":                        fromFile,
		"-m platform -c CODE":                   fromNone,
		"-- FILE":                               fromFile,
		"-c CODE FILE -c print":                 fromCode,
	} {
		argv := strings.Fields(args)
		for i := range argv {
			argv[i] = strings.NewReplacer("CODE", code, "FILE", file).Replace(argv[i])
		}
		if noPython == nil {
			cmd := exec.Command(py, argv...)
			cmd.Stdin = strings.NewReader("print('stdin')")
			out, _ := cmd.Output()
			ran := strings.TrimSpace(string(out))
			if want == fromNone && !slices.Contains([]string{fromCode, fromStdin, fromFile}, ran) {
				ran = fromNone // the module's own output
			}
			if ran != want {
				t.Errorf("python3 %s ran %q, but the test says %q", args, ran, want)
			}
		}
		if got := source(pythonScript(argv), code, file); got != want {
			t.Errorf("python3 %s: read %q, want %q", args, got, want)
		}
	}
}

func TestSuCode(t *testing.T) {
	for args, want := range map[string]string{
		"-c CODE":                      "CODE",
		"-lc CODE":                     "CODE",
		"-cCODE":                       "CODE",
		"- deploy -c CODE":             "CODE",
		"deploy --command=CODE":        "CODE",
		"-s /bin/sh deploy -c CODE":    "CODE",
		"--session-command CODE":       "CODE",
		"deploy -- -lc CODE":           "CODE",
		"-g wheel -s /bin/sh - deploy": "",
	} {
		if got := strings.Join(suCode(strings.Fields(args)), " "); got != want {
			t.Errorf("su %s: read %q, want %q", args, got, want)
		}
	}
}

func TestTrapAction(t *testing.T) {
	for args, want := range map[string]string{
		"CODE EXIT":        "CODE",
		"-- CODE INT TERM": "CODE",
		"EXIT":             "",
		"- EXIT":           "",
		"-p EXIT":          "",
		"-l":               "",
		"":                 "",
	} {
		if got := trapAction(strings.Fields(args)); got != want {
			t.Errorf("trap %s: read %q, want %q", args, got, want)
		}
	}
}

// TestCommandsRunByOthers pins that a command another program runs is read
// like any call, in routing and in the review.
func TestCommandsRunByOthers(t *testing.T) {
	for script, want := range map[string][]string{
		`trap 'kubectl delete pod x' EXIT`:                            {"kubectl"},
		`trap "kubectl delete pod $P" EXIT INT`:                       {"kubectl"},
		`f() { rm x; }; trap f EXIT`:                                  {"rm"},
		`trap - EXIT; trap '' INT`:                                    nil,
		`script -qc 'kubectl get pods' /dev/null`:                     {"script", "kubectl"},
		`script -q log --command='kubectl get pods'`:                  {"script", "kubectl"},
		`script -O c.log`:                                             {"script"},
		`find . -name x -exec kubectl apply -f {} \;`:                 {"find", "kubectl"},
		`find . -execdir sh -c 'kubectl apply -f "$1"' _ {} ';'`:      {"find", "sh", "kubectl"},
		`find . -type f -exec grep -l + {} + -ok kubectl apply {} \;`: {"find", "grep", "kubectl"},
		// find's + ends a command only after {}.
		`find . -exec sudo -u + kubectl apply -f {} \;`:                {"find", "sudo", "kubectl"},
		`find . -okdir kubectl apply {} \;`:                            {"find", "kubectl"},
		`script -q /dev/null -- kubectl get pods`:                      {"script", "kubectl"},
		`script -q -- 'kubectl get pods | head' -1`:                    {"script", "kubectl", "head"},
		`script -O -- kubectl`:                                         {"script"}, // -O's value is --
		`rtk kubectl get pods`:                                         {"rtk", "kubectl"},
		`AWS_PROFILE=x rtk aws s3 ls && rtk -v curl https://a.example`: {"rtk", "aws", "curl"},
		`rtk grep run kubectl`:                                         {"rtk", "grep"},
		`rtk proxy kubectl get pods -l 'a in (b)'`:                     {"rtk", "kubectl"},
		`rtk bypass sudo kubectl get pods`:                             {"rtk", "sudo", "kubectl"},
		`rtk --skip-env run kubectl logs -c app`:                       {"rtk", "kubectl"},
		`rtk run -c 'kubectl get pods | head'`:                         {"rtk", "kubectl", "head"},
		`rtk run -c 'kubectl get pods | head' --shell bash`:            {"rtk", "kubectl", "head"},
		`rtk run --shell bash --command='kubectl get pods | head'`:     {"rtk", "kubectl", "head"},
		`rtk err kubectl get pods`:                                     {"rtk", "kubectl"},
		`rtk err 'cd x && kubectl get pods'`:                           {"rtk", "kubectl"},
		`rtk summary --shell zsh 'kubectl get pods | head'`:            {"rtk", "kubectl", "head"},
		`rtk test ! kubectl get pods`:                                  {"rtk", "kubectl"},
		`rtk test -f kubectl`:                                          {"rtk"},
	} {
		if a := analyzeBash(t, script); !slices.Equal(a.Calls, want) {
			t.Errorf("review: %s: calls %v, want %v", script, a.Calls, want)
		}
		a := routeBash(t, script)
		for _, program := range want {
			if !slices.Contains(programs(a), program) {
				t.Errorf("routing: %s: invocations %v lack %s", script, programs(a), program)
			}
		}
	}
	a := routeBash(t, `rtk curl https://a.internal.example.com/`)
	if !slices.Equal(a.Hosts, []string{"a.internal.example.com"}) {
		t.Errorf("hosts = %v", a.Hosts)
	}
}

// TestInterpreterCode pins that code given to an interpreter is read, in
// routing and in the review, whichever way its option is written.
func TestInterpreterCode(t *testing.T) {
	const prod = "'kubectl --context prod get pods'"
	for _, script := range []string{
		"bash -lc " + prod,
		"sudo sh -ec " + prod,
		"zsh -fc " + prod,
		"su -lc " + prod + " deploy",
		"busybox sh -c " + prod,
		"busybox sh -lc " + prod,
		"bash -euo pipefail <<'EOF'\nkubectl --context prod get pods\nEOF",
		"busybox sh <<'EOF'\nkubectl --context prod get pods\nEOF",
	} {
		for name, a := range map[string]Analysis{"routing": routeBash(t, script), "review": analyzeBash(t, script)} {
			if !slices.Equal(a.Contexts, []string{"prod"}) || !slices.Contains(a.Calls, "kubectl") {
				t.Errorf("%s: %q: contexts %v, calls %v", name, script, a.Contexts, a.Calls)
			}
		}
	}
	a := analyzeBash(t, "curl -o run.sh https://x.example\nbash -euo pipefail run.sh")
	if !hasFlag(a, FlagDownloadExec) {
		t.Errorf("flags = %v, want %s", a.Flags, FlagDownloadExec)
	}
}

// TestCodeWithExpansions pins that code is read when part of it is built at
// run time: what is written out still names its targets.
func TestCodeWithExpansions(t *testing.T) {
	for _, script := range []string{
		`bash -c "kubectl --context prod get pods -n $NS"`,
		`bash -lc "cd \"$DIR\" && kubectl --context prod get pods"`,
		`bash -c 'kubectl --context prod get pods -n '"$NS"`,
		`bash $OPTS -c "kubectl --context prod get pods -n $NS"`,
		`su - deploy -c "kubectl --context prod get pods -n $(cat ns)"`,
		`eval "kubectl --context prod get pods -n ${NS:-web}"`,
		`assume dev --exec "kubectl --context prod get pods -n $NS"`,
		`bash <<< "kubectl --context prod get pods -n $NS"`,
		`script -q /dev/null -- kubectl --context prod get pods -n "$NS"`,
		`rtk err "kubectl --context prod get pods -n $NS | tail"`,
	} {
		for name, a := range map[string]Analysis{"routing": routeBash(t, script), "review": analyzeBash(t, script)} {
			if !slices.Equal(a.Contexts, []string{"prod"}) || !slices.Contains(a.Calls, "kubectl") {
				t.Errorf("%s: %s: contexts %v, calls %v", name, script, a.Contexts, a.Calls)
			}
		}
	}
	// A target built at run time is still no target.
	if a := routeBash(t, `bash -c "kubectl --context $C get pods"`); len(a.Contexts) != 0 ||
		!slices.Contains(programs(a), "kubectl") {
		t.Errorf("contexts %v, invocations %v", a.Contexts, programs(a))
	}
	// Python code with an expansion in it isn't read: what python gets isn't
	// known, and what is written out may not be python.
	if py, err := exec.LookPath("python3"); err == nil {
		z := &Analyzer{Python: []string{py}}
		a := z.Analyze(context.Background(), &protocol.Request{Kind: protocol.KindBash, Script: `python3 -c "print($X)"`})
		if len(a.Flags) != 0 {
			t.Errorf("flags = %v, want none", a.Flags)
		}
	}
}

// TestScriptArguments pins that shell code among a script's arguments is read,
// since the script may run it, and that a script's own -c is no code.
func TestScriptArguments(t *testing.T) {
	const code = "-c 'kubectl --context prod get pods'"
	for _, script := range []string{
		"bash ./with-env.sh bash " + code,
		"bash ./with-env.sh bash -lc 'kubectl --context prod get pods'",
		`bash ./with-env.sh bash -c "kubectl --context prod get pods -n $NS"`,
		"timeout 60 bash -e ./with-env.sh env A=1 sh " + code,
		"sh ./with-env.sh sh ./retry.sh bash " + code,
		"sh ./with-env.sh --shell bash 3 sh " + code,
		`bash "$DIR/with-env.sh" bash ` + code,
		`bash "$DIR/with-env.sh" -s web bash ` + code,
		`bash $OPTS ./with-env.sh bash ` + code,
		"bash -s web bash " + code + " < with-env.sh",
		`bash -c '. ./env.sh; "$@"' _ bash ` + code,
		"fish ./with-env.fish bash " + code,
		"bash ./with-env.sh su deploy " + code,
		"bash ./with-env.sh script -q /dev/null " + code,
		"bash ./with-env.sh script -q /dev/null -- kubectl --context prod get pods",
		"bash ./with-env.sh rtk run " + code,
		"python3 ./with_env.py bash " + code,
		"python3 -m with_env bash " + code,
	} {
		for name, a := range map[string]Analysis{"routing": routeBash(t, script), "review": analyzeBash(t, script)} {
			if !slices.Equal(a.Contexts, []string{"prod"}) || !slices.Contains(a.Calls, "kubectl") {
				t.Errorf("%s: %s: contexts %v, calls %v", name, script, a.Contexts, a.Calls)
			}
		}
	}
	for script, want := range map[string][]string{
		"bash ./build.sh -c release.env":       {"bash"},
		"bash ./build.sh --shell sh release":   {"bash"},
		"bash ./build.sh script su python3 sh": {"bash"},
	} {
		if a := analyzeBash(t, script); !slices.Equal(a.Calls, want) {
			t.Errorf("%s: calls %v, want %v", script, a.Calls, want)
		}
	}
	// What a hangman call sends to vm-ops doesn't run here, behind a script too.
	if a := routeBash(t, "bash ./with-env.sh hangman run -d x -- bash "+code); len(a.Contexts) != 0 {
		t.Errorf("contexts %v, want none", a.Contexts)
	}
}

// TestNestingIsBounded pins that commands which run commands are followed only
// so deep. Each level reads all the arguments below it, so without a bound a
// request of 100 KB took the broker seconds.
func TestNestingIsBounded(t *testing.T) {
	for level, last := range map[string]string{
		"find . -exec ":               "kubectl get pods",
		"script -q /dev/null -- ":     "kubectl get pods",
		"bash ./run.sh bash -c true ": "bash -c 'kubectl get pods'",
	} {
		if a := analyzeBash(t, strings.Repeat(level, maxNesting-1)+last); !slices.Contains(a.Calls, "kubectl") {
			t.Errorf("%d times %q: calls %v lack kubectl", maxNesting-1, level, a.Calls)
		}
		a := routeBash(t, strings.Repeat(level, 100)+last)
		if n := len(a.Invocations); n > 2*maxNesting+1 {
			t.Errorf("100 times %q: followed %d commands", level, n)
		}
	}
	// Side by side, they are at one level.
	flat := strings.Repeat("find . -exec true \\;\n", 2*maxNesting) + `find . -exec kubectl get pods \;`
	if a := analyzeBash(t, flat); !slices.Contains(a.Calls, "kubectl") {
		t.Errorf("calls %v lack kubectl", a.Calls)
	}
}
