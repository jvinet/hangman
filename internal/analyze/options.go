package analyze

import "strings"

// scriptSource is where a shell or python reads the script it runs: the code
// an option gives it, stdin, or a file, named when it is known. args is how many
// arguments, at the end, may be the script's own. They include the file, which
// after an argument built at run time may be one of them.
type scriptSource struct {
	file  string
	code  []string
	stdin bool
	args  int
}

// shellLongOpts are the options that shells spell as words, and whether the
// next argument is their value. bash takes its own with one dash too, and then
// they are no cluster: -rcfile FILE holds no -c.
var shellLongOpts = map[string]bool{
	"rcfile": true, "init-file": true, "emulate": true, // zsh's --emulate
	"debugger": false, "dump-po-strings": false, "dump-strings": false, "login": false,
	"noediting": false, "noprofile": false, "norc": false, "posix": false,
	"restricted": false, "verbose": false, "version": false,
}

// attachesOptionName are the shells where the rest of a cluster is -o's value,
// as in -oerrexit. In bash, dash and busybox's sh, -o always takes the next
// argument, and the cluster goes on: -oc errexit CODE.
var attachesOptionName = setOf("zsh", "ksh", "mksh")

// shellScript reads a shell's arguments the way the shell does. -c may sit
// anywhere in a cluster of options (bash -lc CODE), and with other options
// after it: the code is the first argument that is none.
func shellScript(base string, args []string) scriptSource {
	if base == "fish" {
		return fishScript(args)
	}
	var c, s, unknown bool
	i := 0
	for i < len(args) {
		a := args[i]
		takesValue, long := shellLongOpts[strings.TrimPrefix(strings.TrimPrefix(a, "-"), "-")]
		switch {
		case !c && isExpansion(a):
			unknown = true
		case a == "" || !strings.ContainsAny(a[:1], "-+"):
			return shellOperand(args[i:], c, s, unknown)
		case a == "-" || a == "--":
			return shellOperand(args[i+1:], c, s, unknown)
		case strings.HasPrefix(a, "--") || a[0] == '-' && long:
			if takesValue {
				i++
			}
		default:
			flags, names := shellCluster(base, a)
			c = c || strings.Contains(flags, "c")
			s = s || strings.Contains(flags, "s")
			i += names
		}
		i++
	}
	return shellOperand(nil, c, s, unknown)
}

// isExpansion reports whether an argument, as codeWord gives it or as the ""
// of a word that isn't literal, starts with something built at run time. That
// can be a file, or more options, as in bash $OPTS -c CODE.
func isExpansion(a string) bool {
	return a == "" || a[0] == '$' || a[0] == '`'
}

// shellCluster returns the options in a cluster, and how many arguments after
// it are the names that its -o and -O set, as in bash -euo pipefail.
func shellCluster(base, cluster string) (flags string, names int) {
	if i := strings.IndexAny(cluster, "$`"); i >= 0 {
		cluster = cluster[:i] // the rest is built at run time: -e$OPTS
	}
	if !attachesOptionName[base] {
		return cluster, strings.Count(cluster, "o") + strings.Count(cluster, "O")
	}
	flags, name, ok := strings.Cut(cluster, "o")
	if ok && name == "" {
		names = 1
	}
	return flags, names
}

// shellOperand says what a shell runs once its options end: with -c, the
// first operand. Without, and without -s, that is a script file, and stdin
// when there is none.
func shellOperand(operands []string, c, s, unknown bool) scriptSource {
	switch {
	case c && len(operands) > 0:
		return scriptSource{code: operands[:1], args: len(operands) - 1}
	case c:
		return scriptSource{}
	case s:
		return scriptSource{stdin: true, args: len(operands)}
	}
	return fileOrStdin(operands, unknown)
}

func fileOrStdin(operands []string, unknown bool) scriptSource {
	if len(operands) > 0 {
		return scriptSource{file: operands[0], args: len(operands)}
	}
	return scriptSource{stdin: !unknown}
}

// optSpec is how a program that uses getopt reads its options.
type optSpec struct {
	code    map[string]bool // the options whose value is code, without their dashes
	valued  map[string]bool // the others that take a value
	permute bool            // options may follow an operand
}

// takesValue reports whether an option takes a value.
func (o optSpec) takesValue(name string) bool { return o.code[name] || o.valued[name] }

// read calls opt with each option and its value, until opt returns false or
// the options end. It returns the arguments it didn't read, and whether it
// passed one built at run time, which may be an operand, or more options.
func (o optSpec) read(args []string, opt func(name, value string) bool) (rest []string, unknown bool) {
	for len(args) > 0 {
		a := args[0]
		switch {
		case a == "--":
			return args[1:], unknown
		case isExpansion(a):
			unknown = true
			args = args[1:]
			continue
		case len(a) < 2 || a[0] != '-':
			if !o.permute {
				return args, unknown
			}
			args = args[1:]
			continue
		}
		next := o.long
		if a[1] != '-' {
			next = o.cluster
		}
		var more bool
		if args, more = next(a, args[1:], opt); !more {
			break
		}
	}
	return args, unknown
}

// long reads --NAME, --NAME=VALUE or --NAME VALUE.
func (o optSpec) long(a string, rest []string, opt func(name, value string) bool) ([]string, bool) {
	name, value, given := strings.Cut(a[2:], "=")
	if !given && o.takesValue(name) && len(rest) > 0 {
		value, rest = rest[0], rest[1:]
	}
	return rest, opt(name, value)
}

// cluster reads short options written as one argument. The first that takes a
// value takes the rest of the cluster (-cCODE), or else the next argument
// (-Ic CODE).
func (o optSpec) cluster(a string, rest []string, opt func(name, value string) bool) ([]string, bool) {
	for i := 1; i < len(a) && !isExpansion(a[i:]); i++ {
		name := a[i : i+1]
		if !o.takesValue(name) {
			if !opt(name, "") {
				return rest, false
			}
			continue
		}
		value := a[i+1:]
		if value == "" && len(rest) > 0 {
			value, rest = rest[0], rest[1:]
		}
		return rest, opt(name, value)
	}
	return rest, true
}

var (
	fishOpts = optSpec{
		code: setOf("c", "command", "C", "init-command"),
		valued: setOf("d", "debug", "o", "debug-output", "D", "debug-stack-frames",
			"f", "features", "p", "profile", "profile-startup"),
	}
	pythonOpts = optSpec{
		code:   setOf("c"),
		valued: setOf("m", "W", "X", "check-hash-based-pycs"),
	}
	suOpts = optSpec{
		code: setOf("c", "command", "session-command"),
		valued: setOf("g", "group", "G", "supp-group", "s", "shell",
			"w", "whitelist-environment"),
		permute: true,
	}
	// util-linux's script; the BSDs' takes no code.
	scriptOpts = optSpec{
		code: setOf("c", "command"),
		valued: setOf("I", "log-in", "O", "log-out", "B", "log-io", "T", "log-timing",
			"m", "logging-format", "E", "echo", "o", "output-limit"),
		permute: true,
	}
)

// codes returns the code in a program's options, and what read does.
func (o optSpec) codes(args []string) (code, rest []string, unknown bool) {
	rest, unknown = o.read(args, func(name, value string) bool {
		if o.code[name] {
			code = append(code, value)
		}
		return true
	})
	return code, rest, unknown
}

// fishScript is shellScript for fish, which reads its options as getopt does.
// It runs -C's code before a file or stdin. -c's code replaces those, but
// they are read here all the same: at worst, that is a script too many.
func fishScript(args []string) scriptSource {
	code, operands, unknown := fishOpts.codes(args)
	src := fileOrStdin(operands, unknown)
	src.code = code
	return src
}

// pythonScript reads python's arguments the way python does: -c and -m end
// its options, and what follows is the script's own.
func pythonScript(args []string) scriptSource {
	var ran *scriptSource
	operands, unknown := pythonOpts.read(args, func(name, value string) bool {
		switch name {
		case "c":
			ran = &scriptSource{code: []string{value}}
		case "m":
			ran = &scriptSource{}
		}
		return ran == nil
	})
	switch {
	case ran != nil:
		ran.args = len(operands)
		return *ran
	case len(operands) > 0 && operands[0] == "-":
		return scriptSource{stdin: true, args: len(operands)}
	}
	return fileOrStdin(operands, unknown)
}

// suCode returns the code that su runs in its target's shell. su passes the
// arguments after -- to the shell, which reads -c as su does.
func suCode(args []string) []string {
	var code []string
	for len(args) > 0 {
		var c []string
		c, args, _ = suOpts.codes(args)
		code = append(code, c...)
	}
	return code
}

// scriptCode returns the code that script runs in a terminal it records.
func scriptCode(args []string) []string {
	code, _, _ := scriptOpts.codes(args)
	return code
}

// scriptCommand returns the index in args of the command that script runs
// instead, script FILE -- CMD ARG..., or -1 when there is none.
func scriptCommand(args []string) int {
	_, rest, _ := scriptOpts.codes(args)
	if len(rest) == 0 {
		return -1
	}
	return len(args) - len(rest)
}

// rtkRuns are rtk's subcommands that run the command after them. rtk's others
// are named for the program they run: rtk kubectl ARG...
var rtkRuns = setOf("proxy", "bypass", "run", "err", "test", "summary")

var rtkRunOpts = optSpec{code: setOf("c", "command"), valued: setOf("shell")}

// rtkCommand returns the index in args of the command that rtk runs and whose
// output it shortens, or -1 and the code when it runs that instead: rtk run -c
// CODE, or rtk err CODE, a command given as one argument. maki sends the
// agent's commands through rtk when it is installed.
func rtkCommand(args []string) (at int, code string) {
	sub := ""
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case sub == "" && rtkRuns[a]:
			sub = a
			if sub != "run" {
				continue
			}
			if c, _, _ := rtkRunOpts.codes(args[i+1:]); len(c) > 0 {
				return -1, c[0]
			}
		case a == "--shell":
			i++
		case sub == "test" && a == "!": // it negates the command's exit status
		case len(a) > 1 && a[0] == '-':
			if sub == "test" && a != "--" {
				return -1, "" // the real test: rtk test -f FILE
			}
		case sub != "" && i == len(args)-1:
			return -1, a
		default:
			return i, ""
		}
	}
	return -1, ""
}

// takesCode reports whether a program can be given code to run as an argument.
func takesCode(base string) bool {
	return isShell(base) || isPython(base) || base == "su" || base == scriptProgram || base == rtkProgram
}

// hasCode reports whether a program that takesCode is given any in args.
func hasCode(base string, args []string) bool {
	switch {
	case isShell(base):
		return len(shellScript(base, args).code) > 0
	case isPython(base):
		return len(pythonScript(args).code) > 0
	case base == "su":
		return len(suCode(args)) > 0
	case base == rtkProgram:
		_, code := rtkCommand(args)
		return code != ""
	}
	return len(scriptCode(args)) > 0 || scriptCommand(args) >= 0
}

// trapAction returns the code that trap sets for a signal. trap SIGNAL alone,
// and an action of -, set none.
func trapAction(args []string) string {
	for len(args) > 0 && len(args[0]) > 1 && args[0][0] == '-' {
		args = args[1:] // --, or -p, which only prints
	}
	if len(args) < 2 || args[0] == "-" {
		return ""
	}
	return args[0]
}
