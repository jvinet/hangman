package analyze

import (
	"fmt"
	"path"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// pySnippet is python inside a bash script. stdin says python reads it from
// stdin, which honors a coding declaration, rather than from `python -c`.
type pySnippet struct {
	code  string
	line  int
	stdin bool
}

// walker collects calls, names and flags from bash syntax. A walker made for
// a nested string (bash -c, eval, assume --exec) reports every finding at
// the outer line, since positions inside the string mean nothing to the
// operator.
type walker struct {
	a          *Analysis
	funcs      map[string]bool
	downloaded map[string]bool
	seenPipes  map[*syntax.BinaryCmd]bool
	pySnippets *[]pySnippet
	src        string
	depth      int // how many strings of code this one is inside
	inners     int // how many commands ran this one: see inner
	fixedLine  int
	routing    bool // see Analyzer.Routing
}

func newWalker(a *Analysis) *walker {
	return &walker{
		a:          a,
		funcs:      map[string]bool{},
		downloaded: map[string]bool{},
		seenPipes:  map[*syntax.BinaryCmd]bool{},
		pySnippets: &[]pySnippet{},
	}
}

func (z *Analyzer) newWalker(a *Analysis) *walker {
	w := newWalker(a)
	w.routing = z.Routing
	return w
}

func (w *walker) child(src string, line int) *walker {
	c := *w
	c.src = src
	c.depth, c.inners = w.depth+1, 0
	c.fixedLine = line
	c.seenPipes = map[*syntax.BinaryCmd]bool{}
	return &c
}

func (w *walker) line(p syntax.Pos) int {
	if w.fixedLine > 0 {
		return w.fixedLine
	}
	return int(p.Line()) //nolint:gosec // line numbers fit in an int
}

// script parses and walks src. line is non-zero for a nested string.
func (w *walker) script(src string, line int) error {
	f, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(src), "")
	if err != nil {
		return err
	}
	ww := w
	if line > 0 {
		ww = w.child(src, line)
	} else {
		w.src = src
	}
	syntax.Walk(f, func(n syntax.Node) bool {
		if fd, ok := n.(*syntax.FuncDecl); ok && fd.Name != nil {
			ww.funcs[fd.Name.Value] = true
		}
		return true
	})
	syntax.Walk(f, ww.visit)
	ww.dropFunctions()
	return nil
}

// nested analyzes a string that a command will run as shell code. It reports
// whether it read the string: one that does not parse runs nothing useful.
func (w *walker) nested(src string, line int) bool {
	return w.depth < maxNesting && w.script(src, line) == nil
}

// inner analyzes a command that another one runs, or may run, from its
// arguments.
func (w *walker) inner(words, code []string, line int) {
	if w.inners >= maxNesting {
		return
	}
	w.inners++
	w.command(words, nil, code, line)
	w.inners--
}

func (w *walker) dropFunctions() {
	kept := w.a.Calls[:0]
	for _, c := range w.a.Calls {
		if !w.funcs[c] {
			kept = append(kept, c)
		}
	}
	w.a.Calls = kept
	invocations := w.a.Invocations[:0]
	for _, inv := range w.a.Invocations {
		if !w.funcs[inv.Program] {
			invocations = append(invocations, inv)
		}
	}
	w.a.Invocations = invocations
}

func (w *walker) visit(n syntax.Node) bool {
	switch n := n.(type) {
	case *syntax.Stmt:
		w.stdinScript(n)
		w.heredocEncodings(n)
	case *syntax.CallExpr:
		w.call(n)
	case *syntax.DeclClause:
		w.decl(n)
	case *syntax.BinaryCmd:
		if n.Op == syntax.Pipe || n.Op == syntax.PipeAll {
			w.pipeline(n)
		}
	}
	return true
}

func (w *walker) call(c *syntax.CallExpr) {
	line := w.line(c.Pos())
	for _, as := range c.Assigns {
		w.assign(as, line)
	}
	if len(c.Args) == 0 {
		return
	}
	words, lits := literalWords(c.Args)
	if !lits[0] && usesAny(c.Args[0], isDecoderOrDownloader) {
		w.a.addFlag(FlagDecodeExec, "the command name comes from decoded or downloaded data", line)
	}
	code := make([]string, len(c.Args))
	for i, arg := range c.Args {
		code[i] = w.codeWord(arg)
	}
	if name, ok := w.command(words, lits, code, line); ok && isInterpreter(name) {
		w.substitutedInput(name, c.Args, line)
	}
}

// command records one simple command given as words, following wrappers
// such as sudo, env and timeout to the program they run. code is the words
// as codeWord gives them. It returns the innermost program's base name.
func (w *walker) command(words []string, lits []bool, code []string, line int) (string, bool) {
	for i := 0; i < len(words); {
		if !literalAt(lits, i) || words[i] == "" {
			w.a.addFlag(FlagDynamicCommand, "a command name is built at run time", line)
			return "", false
		}
		name := words[i]
		base := path.Base(name)
		args := words[i+1:]
		if w.routing && base == "hangman" {
			// Its arguments are what vm-ops will run, not what runs here.
			w.a.Waits = w.a.Waits || waits(args)
			return base, true
		}
		next := innerCommand(base, args)
		// A wrapper's targets come from its own arguments, not from the
		// command it runs, which is read in turn. When that command's name is
		// built at run time, nothing reads it, so every argument counts.
		own := args
		if next >= 0 && literalAt(lits, i+1+next) && words[i+1+next] != "" {
			own = args[:next]
		}
		w.a.addCall(name)
		if base == scriptProgram {
			// It joins the command's words into shell code. When that isn't
			// read, every argument counts here too.
			if next >= 0 && !w.nested(strings.Join(code[i+1+next:], " "), line) {
				own = args
			}
			next = -1
		}
		w.invocation(base, args, own)
		w.ranDownload(name, line)
		w.namedTargets(base, own)
		w.semantics(base, args, code[i+1:], line)
		w.recordDownload(base, args)
		if next < 0 {
			return base, true
		}
		i += 1 + next
	}
	return "", false
}

// invocation records what only routing needs of a command: its arguments, and
// the hosts among its own.
func (w *walker) invocation(base string, args, own []string) {
	if w.routing {
		w.a.addInvocation(base, args)
		w.hosts(base, own)
	}
}

// waits reports whether hangman, given args, waits for the operator.
func waits(args []string) bool {
	return len(args) > 0 && (args[0] == "run" || args[0] == "wait")
}

// literalAt reports whether word i is literal. A nil lits means every word is.
func literalAt(lits []bool, i int) bool {
	if len(lits) == 0 {
		return true
	}
	return i < len(lits) && lits[i]
}

// semantics handles commands that run code or commands they are given: eval,
// source, trap, find, script, rtk, shells and interpreters, and Granted's assume.
// code is args as codeWord gives them.
func (w *walker) semantics(base string, args, code []string, line int) {
	switch {
	case base == "eval":
		w.a.addFlag(FlagEval, "eval runs a string as shell code", line)
		w.nested(strings.Join(code, " "), line)
	case base == "source" || base == ".":
		w.a.addFlag(FlagSource, "sources "+firstOr(args, "a file"), line)
	case base == "assume":
		w.assume(args, code, line)
	case base == "env":
		w.envAssigns(args, line)
	case base == "trap":
		w.nested(trapAction(code), line)
	case base == "find":
		w.findExec(args, code, line)
	case base == scriptProgram:
		for _, c := range scriptCode(code) {
			w.nested(c, line)
		}
	case base == rtkProgram:
		if _, c := rtkCommand(code); c != "" {
			w.nested(c, line)
		}
	case isInterpreter(base) || base == "su":
		w.interpreter(base, args, code, line)
	}
}

// interpreter follows the code that a shell, su or python is given as an
// argument (bash -lc CODE), and flags a run of a script the request downloaded.
func (w *walker) interpreter(base string, args, code []string, line int) {
	switch {
	case isShell(base):
		src := shellScript(base, code)
		for _, c := range src.code {
			w.nested(c, line)
		}
		w.interpreterFile(base, src.file, line)
		w.scriptArgs(args[len(args)-src.args:], code[len(args)-src.args:], line)
	case isPython(base):
		src := pythonScript(args)
		for _, c := range src.code {
			*w.pySnippets = append(*w.pySnippets, pySnippet{code: c, line: line})
		}
		w.interpreterFile(base, src.file, line)
		w.scriptArgs(args[len(args)-src.args:], code[len(args)-src.args:], line)
	case base == "su":
		for _, c := range suCode(code) {
			w.nested(c, line)
		}
	default:
		for _, a := range args {
			if !strings.HasPrefix(a, "-") {
				w.interpreterFile(base, a, line)
				return
			}
		}
	}
}

// scriptArgs follows the first program among a script's arguments that is given
// code, since the script may run it: bash ./with-env.sh bash -c CODE. A script's
// own -c is no code: bash ./build.sh -c release.env.
func (w *walker) scriptArgs(args, code []string, line int) {
	tried := 0
	for i := range code {
		base := path.Base(code[i])
		switch {
		case w.routing && base == "hangman":
			return // the rest is what vm-ops will run
		case !takesCode(base):
			continue
		case hasCode(base, code[i+1:]):
			w.inner(args[i:], code[i:], line)
			return
		}
		// Each try may read all the arguments, so they are few.
		tried++
		if tried >= maxNesting {
			return
		}
	}
}

// findExec follows each command that find runs: -exec CMD ARG... ; or {} +.
func (w *walker) findExec(args, code []string, line int) {
	for i := 0; i < len(args); i++ {
		if !findExecs[args[i]] {
			continue
		}
		start := i + 1
		for i++; i < len(args) && args[i] != ";" && (args[i] != "+" || args[i-1] != "{}"); {
			i++
		}
		if start < i {
			w.inner(args[start:i], code[start:i], line)
		}
	}
}

func (w *walker) namedTargets(base string, args []string) {
	for _, opt := range []string{"--profile"} {
		if v, ok := optionValue(args, opt); ok {
			w.a.Profiles = appendUnique(w.a.Profiles, v)
		}
	}
	for _, opt := range []string{"--context", "--kube-context"} {
		if v, ok := optionValue(args, opt); ok {
			w.a.Contexts = appendUnique(w.a.Contexts, v)
		}
	}
	if v, ok := switchedContext(base, args); ok {
		w.a.Contexts = appendUnique(w.a.Contexts, v)
	}
}

// switchedContext returns the kube context a command makes the default:
// kubectl config use-context X, kubectl config set current-context X,
// kubectx X.
func switchedContext(base string, args []string) (string, bool) {
	switch {
	case base == "kubectl" && len(args) >= 3 && args[0] == "config" && args[1] == "use-context":
		return args[2], true
	case base == "kubectl" && len(args) >= 4 && args[0] == "config" && args[1] == "set" &&
		args[2] == "current-context":
		return args[3], true
	case base == "kubectx" && len(args) == 1 && !strings.HasPrefix(args[0], "-"):
		return args[0], true
	}
	return "", false
}

// hosts collects the hosts a network client is pointed at: the host of each
// URL among its operands, with or without a scheme. Other programs'
// arguments are not read, so a URL in a commit message or an echo is not
// a host the command connects to.
func (w *walker) hosts(base string, args []string) {
	if !urlClients[base] {
		return
	}
	valueOpts := clientValueOpts[base]
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--url" && i+1 < len(args):
			i++
			w.addHost(args[i])
		case strings.HasPrefix(a, "--url="):
			w.addHost(strings.TrimPrefix(a, "--url="))
		case a == "--":
			for _, operand := range args[i+1:] {
				w.addHost(operand)
			}
			return
		case len(a) > 1 && strings.HasPrefix(a, "-"):
			if valueOpts[a] {
				i++
			}
		default:
			w.addHost(a)
		}
	}
}

func (w *walker) addHost(arg string) {
	if h := urlHost(arg); h != "" {
		w.a.Hosts = appendUnique(w.a.Hosts, h)
	}
}

// stdinScript follows a heredoc or here-string that a shell or python reads
// as its script: bash <<'EOF' ... EOF, python3 - <<<"...".
func (w *walker) stdinScript(st *syntax.Stmt) {
	body, ok := w.stdinBody(st)
	if !ok {
		return
	}
	name, args, ok := stmtCommand(st)
	if !ok {
		return
	}
	line := w.line(st.Pos())
	switch {
	case isShell(name) && shellScript(name, args).stdin:
		w.nested(body, line)
	case isPython(name) && pythonScript(args).stdin:
		*w.pySnippets = append(*w.pySnippets, pySnippet{code: body, line: line, stdin: true})
	}
}

// stdinBody returns the text of a heredoc or here-string on stdin. An
// unquoted heredoc's expansions are kept as written.
func (w *walker) stdinBody(st *syntax.Stmt) (string, bool) {
	for _, rd := range st.Redirs {
		if rd.N != nil && rd.N.Value != "0" {
			continue
		}
		word, what := heredoc(rd)
		if what == "" {
			continue
		}
		if word == nil {
			return "", false
		}
		return w.redirText(rd), true
	}
	return "", false
}

// heredocEncodings flags each heredoc or here-string whose text declares a
// python source encoding other than UTF-8, wherever it goes: to python's
// stdin, or into a file that python runs later.
func (w *walker) heredocEncodings(st *syntax.Stmt) {
	for _, rd := range st.Redirs {
		word, what := heredoc(rd)
		if word == nil {
			continue
		}
		if detail, _ := encodingDetail(what, w.redirText(rd), false); detail != "" {
			w.a.addFlag(FlagEncoding, detail, w.line(rd.Pos()))
		}
	}
}

// heredoc returns a redirection's heredoc or here-string, and what it is
// called, or "" for any other redirection. An empty heredoc has no word.
func heredoc(rd *syntax.Redirect) (*syntax.Word, string) {
	switch rd.Op {
	case syntax.Hdoc, syntax.DashHdoc:
		return rd.Hdoc, "a here-document"
	case syntax.WordHdoc:
		return rd.Word, "a here-string"
	}
	return nil, ""
}

// redirText returns the text a heredoc or here-string gives a command, with
// its expansions kept as written. A heredoc is read as bash reads it: as is
// after a quoted delimiter; otherwise a backslash quotes only \, $, ` and a
// newline. <<- drops each line's leading tabs. rd must have its word.
func (w *walker) redirText(rd *syntax.Redirect) string {
	if rd.Op == syntax.WordHdoc {
		return w.codeWord(rd.Word)
	}
	quoted := quotedDelimiter(rd.Word)
	var sb strings.Builder
	for _, part := range rd.Hdoc.Parts {
		lit, ok := part.(*syntax.Lit)
		switch {
		case !ok:
			sb.WriteString(w.slice(part))
		case quoted:
			sb.WriteString(lit.Value)
		default:
			sb.WriteString(unescapeHeredoc(lit.Value))
		}
	}
	if rd.Op != syntax.DashHdoc {
		return sb.String()
	}
	lines := strings.SplitAfter(sb.String(), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimLeft(line, "\t")
	}
	return strings.Join(lines, "")
}

// quotedDelimiter reports whether any of a heredoc's delimiter is quoted,
// which leaves its body unexpanded and every backslash in place.
func quotedDelimiter(w *syntax.Word) bool {
	for _, part := range w.Parts {
		if lit, ok := part.(*syntax.Lit); !ok || strings.Contains(lit.Value, `\`) {
			return true
		}
	}
	return false
}

// unescapeHeredoc applies the backslashes of an unquoted heredoc's body.
func unescapeHeredoc(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var sb strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			switch s[i+1] {
			case '\\', '$', '`':
				i++
			case '\n':
				i++
				continue
			}
		}
		sb.WriteByte(s[i])
	}
	return sb.String()
}

// assume is Granted's wrapper: `assume [flags] PROFILE --exec "CMD"`.
func (w *walker) assume(args, code []string, line int) {
	valueOpts := setOf("--exec", "-x", "--region", "-r", "--duration", "-d",
		"--mfa-token", "--service", "-s", "--role", "--sso-start-url", "--sso-region",
		"--browser-profile", "--console-destination")
	for i := 0; i < len(args); i++ {
		a := args[i]
		if v, ok := strings.CutPrefix(code[i], "--exec="); ok {
			w.nested(v, line)
			continue
		}
		if valueOpts[a] && i+1 < len(args) {
			if a == "--exec" || a == "-x" {
				w.nested(code[i+1], line)
			}
			i++
			continue
		}
		if !strings.HasPrefix(a, "-") {
			w.a.Profiles = appendUnique(w.a.Profiles, a)
		}
	}
}

func (w *walker) envAssigns(args []string, line int) {
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		name, value, ok := strings.Cut(a, "=")
		if !ok || !syntax.ValidName(name) {
			return
		}
		w.variable(name, value, true, line)
	}
}

func (w *walker) assign(as *syntax.Assign, line int) {
	if as.Name == nil {
		return
	}
	value := ""
	literal := false
	switch {
	case as.Value != nil:
		value = w.slice(as.Value)
		if s, ok := literalWord(as.Value); ok {
			value, literal = s, true
		}
	case as.Array != nil:
		value = "(…)"
	}
	w.variable(as.Name.Value, value, literal, line)
}

func (w *walker) variable(name, value string, literal bool, _ int) {
	entry := name + "=" + value
	if len(entry) > 120 {
		entry = entry[:117] + "…"
	}
	w.a.Variables = appendUnique(w.a.Variables, entry)
	if literal && (name == "AWS_PROFILE" || name == "AWS_DEFAULT_PROFILE") {
		w.a.Profiles = appendUnique(w.a.Profiles, value)
	}
}

func (w *walker) decl(d *syntax.DeclClause) {
	line := w.line(d.Pos())
	for _, as := range d.Args {
		switch {
		case as.Name != nil && !as.Naked:
			w.assign(as, line)
		case as.Name != nil && d.Variant != nil && d.Variant.Value == "export":
			w.a.Variables = appendUnique(w.a.Variables, as.Name.Value)
		}
	}
}

func (w *walker) slice(n syntax.Node) string {
	start, end := int(n.Pos().Offset()), int(n.End().Offset()) //nolint:gosec // offsets fit in an int
	if start < 0 || end > len(w.src) || start > end {
		return "…"
	}
	return w.src[start:end]
}

// pipeline flags a download or a decode that is piped into an interpreter.
func (w *walker) pipeline(b *syntax.BinaryCmd) {
	if w.seenPipes[b] {
		return
	}
	line := w.line(b.Pos())
	var downloaded, decoded bool
	for _, st := range w.flattenPipe(b) {
		name, args, ok := stmtCommand(st)
		if !ok {
			continue
		}
		if isInterpreter(name) {
			if downloaded {
				w.a.addFlag(FlagDownloadExec, "downloads data and pipes it into "+name, line)
			}
			if decoded {
				w.a.addFlag(FlagDecodeExec, "decodes data and pipes it into "+name, line)
			}
		}
		downloaded = downloaded || isDownloader(name, args)
		decoded = decoded || isDecoder(name, args)
	}
}

func (w *walker) flattenPipe(b *syntax.BinaryCmd) []*syntax.Stmt {
	w.seenPipes[b] = true
	var out []*syntax.Stmt
	for _, st := range []*syntax.Stmt{b.X, b.Y} {
		if inner, ok := st.Cmd.(*syntax.BinaryCmd); ok && (inner.Op == syntax.Pipe || inner.Op == syntax.PipeAll) {
			out = append(out, w.flattenPipe(inner)...)
			continue
		}
		out = append(out, st)
	}
	return out
}

// substitutedInput flags an interpreter whose arguments carry a command or
// process substitution that downloads or decodes: bash <(curl ...),
// bash -c "$(curl ...)", eval "$(... | base64 -d)".
func (w *walker) substitutedInput(name string, args []*syntax.Word, line int) {
	for _, arg := range args[1:] {
		if usesAny(arg, isDownloader) {
			w.a.addFlag(FlagDownloadExec, "runs downloaded data with "+name, line)
		}
		if usesAny(arg, isDecoder) {
			w.a.addFlag(FlagDecodeExec, "runs decoded data with "+name, line)
		}
	}
}

func (w *walker) recordDownload(base string, args []string) {
	var opts []string
	switch base {
	case "curl":
		opts = []string{"-o", "--output"}
	case "wget":
		opts = []string{"-O", "--output-document"}
	default:
		return
	}
	for _, o := range opts {
		if v, ok := optionValue(args, o); ok && v != "-" {
			w.downloaded[path.Clean(v)] = true
		}
	}
}

func (w *walker) ranDownload(name string, line int) {
	if w.downloaded[path.Clean(name)] {
		w.a.addFlag(FlagDownloadExec, fmt.Sprintf("runs %s, which it downloaded", name), line)
	}
}

func (w *walker) interpreterFile(base, file string, line int) {
	if file != "" && w.downloaded[path.Clean(file)] {
		w.a.addFlag(FlagDownloadExec, fmt.Sprintf("runs %s, which it downloaded, with %s", file, base), line)
	}
}

// stmtCommand resolves a pipeline stage to the program it runs.
func stmtCommand(st *syntax.Stmt) (string, []string, bool) {
	c, ok := st.Cmd.(*syntax.CallExpr)
	if !ok || len(c.Args) == 0 {
		return "", nil, false
	}
	words, lits := literalWords(c.Args)
	for i := 0; i < len(words); {
		if !lits[i] {
			return "", nil, false
		}
		base := path.Base(words[i])
		next := innerCommand(base, words[i+1:])
		if next < 0 {
			return base, words[i+1:], true
		}
		i += 1 + next
	}
	return "", nil, false
}

// usesAny reports whether a word holds a command or process substitution
// that runs a command matching pred.
func usesAny(word *syntax.Word, pred func(string, []string) bool) bool {
	found := false
	syntax.Walk(word, func(n syntax.Node) bool {
		if found {
			return false
		}
		if c, ok := n.(*syntax.CallExpr); ok && len(c.Args) > 0 {
			st := &syntax.Stmt{Cmd: c}
			if name, args, ok := stmtCommand(st); ok && pred(name, args) {
				found = true
			}
		}
		return true
	})
	return found
}

// literalWords resolves each word to its literal value where it has one.
func literalWords(ws []*syntax.Word) ([]string, []bool) {
	words := make([]string, len(ws))
	lits := make([]bool, len(ws))
	for i, w := range ws {
		words[i], lits[i] = literalWord(w)
	}
	return words, lits
}

// literalWord returns a word's value when it is made only of literal text
// and plain quotes. Expansions, substitutions and $'...' (which can spell
// any byte) make it non-literal.
func literalWord(w *syntax.Word) (string, bool) {
	var sb strings.Builder
	for _, p := range w.Parts {
		switch p := p.(type) {
		case *syntax.Lit:
			sb.WriteString(unescapeBare(p.Value))
		case *syntax.SglQuoted:
			if p.Dollar {
				return "", false
			}
			sb.WriteString(p.Value)
		case *syntax.DblQuoted:
			if p.Dollar {
				return "", false
			}
			for _, q := range p.Parts {
				lit, ok := q.(*syntax.Lit)
				if !ok {
					return "", false
				}
				sb.WriteString(unescapeDouble(lit.Value))
			}
		default:
			return "", false
		}
	}
	return sb.String(), true
}

// codeWord returns the text of a word that a command may run as code. Its
// expansions are kept as written, so `bash -c "kubectl get pods -n $NS"` still
// shows its kubectl.
func (w *walker) codeWord(word *syntax.Word) string {
	var sb strings.Builder
	for _, p := range word.Parts {
		q, ok := p.(*syntax.DblQuoted)
		if !ok || q.Dollar {
			sb.WriteString(w.codePart(p, unescapeBare))
			continue
		}
		for _, part := range q.Parts {
			sb.WriteString(w.codePart(part, unescapeDouble))
		}
	}
	return sb.String()
}

func (w *walker) codePart(p syntax.WordPart, unescape func(string) string) string {
	switch p := p.(type) {
	case *syntax.Lit:
		return unescape(p.Value)
	case *syntax.SglQuoted:
		if !p.Dollar {
			return p.Value
		}
	}
	return w.slice(p)
}

func unescapeBare(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var sb strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			if s[i] == '\n' {
				continue
			}
		}
		sb.WriteByte(s[i])
	}
	return sb.String()
}

func unescapeDouble(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var sb strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && strings.IndexByte("$`\"\\\n", s[i+1]) >= 0 {
			i++
			if s[i] == '\n' {
				continue
			}
		}
		sb.WriteByte(s[i])
	}
	return sb.String()
}

func firstOr(args []string, def string) string {
	if len(args) > 0 {
		return args[0]
	}
	return def
}
