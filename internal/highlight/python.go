package highlight

import "strings"

// lexPython colors python by its tokenizer's rules for strings and comments,
// f-strings and t-strings with their replacement fields (PEP 701) included.
// Python compiles a whole file before it runs any of it, so a misreading
// matters only in a file python accepts.
func lexPython(p *painter) {
	l := &pyLexer{p: p, src: p.src}
	l.code(false, 0)
}

// maxFields bounds how deeply f-string fields nest, which python bounds far
// lower. A string nested deeper is drawn as a string.
const maxFields = 200

type pyLexer struct {
	p   *painter
	src string
	i   int
	def bool // the last name was def or class, so the next one is defined
}

func (l *pyLexer) peek(n int) byte {
	if l.i+n < len(l.src) {
		return l.src[l.i+n]
	}
	return 0
}

// code lexes python code. In an f-string field, it stops at the } that
// closes the field, or at the ! or : that starts its conversion or format
// spec, when no bracket is open.
func (l *pyLexer) code(field bool, depth int) {
	open := 0
	for l.i < len(l.src) {
		c := l.src[l.i]
		if field && open == 0 && (c == '}' || c == ':' || c == '!' && l.peek(1) != '=') {
			return
		}
		open += l.token(c, depth)
	}
}

// token lexes the token at l.i, and returns how it changes the number of
// open brackets.
func (l *pyLexer) token(c byte, depth int) int {
	switch {
	case c == '#':
		l.comment()
	case isPyNameStart(c):
		l.name(depth)
	case c == '\'' || c == '"':
		l.str(l.i, "", depth)
	case isDigit(c) || c == '.' && isDigit(l.peek(1)):
		l.number()
	case c == '@' && l.lineStart():
		l.decorator()
	default:
		l.i++
		switch {
		case strings.IndexByte("([{", c) >= 0:
			return 1
		case strings.IndexByte(")]}", c) >= 0:
			return -1
		case strings.IndexByte("+-*/%@<>=!~^&|", c) >= 0:
			l.p.paint(l.i-1, l.i, Operator)
		}
	}
	return 0
}

func (l *pyLexer) comment() {
	end := strings.IndexByte(l.src[l.i:], '\n')
	if end < 0 {
		end = len(l.src) - l.i
	}
	l.p.paint(l.i, l.i+end, Comment)
	l.i += end
}

// name lexes a name: a keyword, a builtin, the name a def or class defines,
// or the prefix of a string.
func (l *pyLexer) name(depth int) {
	start := l.i
	for l.i < len(l.src) && isPyName(l.src[l.i]) {
		l.i++
	}
	word := l.src[start:l.i]
	if q := l.peek(0); (q == '\'' || q == '"') && stringPrefixes[strings.ToLower(word)] {
		l.str(start, word, depth)
		return
	}
	attr := start > 0 && l.src[start-1] == '.'
	switch {
	case pyKeywords[word] && !attr:
		l.p.paint(start, l.i, Keyword)
		l.def = word == "def" || word == "class"
		return
	case l.def, pyBuiltins[word] && !attr:
		l.p.paint(start, l.i, Command)
	}
	l.def = false
}

// str lexes a string literal whose prefix starts at start and whose quote
// is at l.i. A backslash keeps the next character from ending the string, in
// a raw string too. In an f-string or t-string, each {field} is code.
func (l *pyLexer) str(start int, prefix string, depth int) {
	quote := l.src[l.i : l.i+1]
	if strings.HasPrefix(l.src[l.i:], strings.Repeat(quote, 3)) {
		quote = l.src[l.i : l.i+3]
	}
	fields := strings.ContainsAny(prefix, "fFtT")
	raw := strings.ContainsAny(prefix, "rR")
	l.i += len(quote)
	from := start
	for l.i < len(l.src) {
		c := l.src[l.i]
		switch {
		case c == '\\':
			l.escape(fields, raw)
		case strings.HasPrefix(l.src[l.i:], quote):
			l.i += len(quote)
			l.p.paint(from, l.i, String)
			return
		case c == '\n' && len(quote) == 1:
			l.p.paint(from, l.i, String) // unterminated: python refuses the file
			return
		case fields && (c == '{' || c == '}') && l.peek(1) == c:
			l.i += 2 // {{ or }}
		case fields && c == '{' && depth < maxFields:
			l.i++
			l.p.paint(from, l.i, String)
			l.field(depth + 1)
			from = l.i
		default:
			l.i++
		}
	}
	l.p.paint(from, len(l.src), String)
}

// escape steps over a backslash in a string and what it escapes. In an
// f-string a brace after it still opens or closes a field, and \N{...}
// names a character rather than opening one.
func (l *pyLexer) escape(fields, raw bool) {
	next := l.peek(1)
	switch {
	case fields && (next == '{' || next == '}'):
		l.i++
	case fields && !raw && next == 'N' && l.peek(2) == '{':
		line := l.src[l.i:]
		if nl := strings.IndexByte(line, '\n'); nl >= 0 {
			line = line[:nl]
		}
		if end := strings.IndexByte(line, '}'); end >= 0 {
			l.i += end + 1
		} else {
			l.i += len(line)
		}
	default:
		l.i = min(l.i+2, len(l.src))
	}
}

// field lexes an f-string field after its {: the expression, a !conversion,
// and a :format spec, which can hold fields of its own, through the }.
func (l *pyLexer) field(depth int) {
	l.code(true, depth)
	from := l.i
	if l.peek(0) == '!' {
		l.i++
		for l.i < len(l.src) && isPyName(l.src[l.i]) {
			l.i++
		}
	}
	if l.peek(0) == ':' {
		for l.i < len(l.src) && l.src[l.i] != '}' {
			if l.src[l.i] == '{' && depth < maxFields {
				l.i++
				l.p.paint(from, l.i, String)
				l.field(depth + 1)
				from = l.i
				continue
			}
			l.i++
		}
	}
	if l.peek(0) == '}' {
		l.i++
	}
	l.p.paint(from, l.i, String)
}

func (l *pyLexer) number() {
	start := l.i
	hex := l.src[l.i] == '0' && (l.peek(1) == 'x' || l.peek(1) == 'X')
	for l.i < len(l.src) {
		c := l.src[l.i]
		sign := (c == '+' || c == '-') && !hex && (l.src[l.i-1] == 'e' || l.src[l.i-1] == 'E')
		if !isLetter(c) && !isDigit(c) && c != '_' && c != '.' && !sign {
			break
		}
		l.i++
	}
	l.p.paint(start, l.i, Number)
}

// decorator lexes @name.attr at the start of a line.
func (l *pyLexer) decorator() {
	start := l.i
	l.i++
	for l.i < len(l.src) && (isPyName(l.src[l.i]) || l.src[l.i] == '.') {
		l.i++
	}
	l.p.paint(start, l.i, Command)
}

// lineStart reports whether only blanks come before l.i on its line.
func (l *pyLexer) lineStart() bool {
	for j := l.i - 1; j >= 0; j-- {
		switch l.src[j] {
		case ' ', '\t':
		case '\n':
			return true
		default:
			return false
		}
	}
	return true
}

func isDigit(c byte) bool       { return c >= '0' && c <= '9' }
func isPyNameStart(c byte) bool { return isLetter(c) || c == '_' || c >= 0x80 }
func isPyName(c byte) bool      { return isPyNameStart(c) || isDigit(c) }

var stringPrefixes = set("r", "u", "b", "br", "rb", "f", "fr", "rf", "t", "tr", "rt")

var pyKeywords = set(
	"False", "None", "True", "and", "as", "assert", "async", "await", "break", "class", "continue",
	"def", "del", "elif", "else", "except", "finally", "for", "from", "global", "if", "import", "in",
	"is", "lambda", "nonlocal", "not", "or", "pass", "raise", "return", "try", "while", "with", "yield",
)

var pyBuiltins = set(
	"__import__", "abs", "aiter", "all", "anext", "any", "ascii", "bin", "bool", "breakpoint",
	"bytearray", "bytes", "callable", "chr", "classmethod", "compile", "complex", "delattr", "dict",
	"dir", "divmod", "enumerate", "eval", "exec", "filter", "float", "format", "frozenset", "getattr",
	"globals", "hasattr", "hash", "help", "hex", "id", "input", "int", "isinstance", "issubclass",
	"iter", "len", "list", "locals", "map", "max", "memoryview", "min", "next", "object", "oct",
	"open", "ord", "pow", "print", "property", "range", "repr", "reversed", "round", "set", "setattr",
	"slice", "sorted", "staticmethod", "str", "sum", "super", "tuple", "type", "vars", "zip",
)

func set(words ...string) map[string]bool {
	m := make(map[string]bool, len(words))
	for _, w := range words {
		m[w] = true
	}
	return m
}
