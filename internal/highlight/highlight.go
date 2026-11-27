// Package highlight colors scripts for the review. A color is a claim about
// what text does: a string or a comment reads as inert. So each language is
// read the way the program that runs it reads it, and text that program might
// read differently is not colored at all.
//
//   - Bash is colored from the syntax tree of mvdan.cc/sh, the parser the
//     analysis uses, so a here-document ends where bash ends it.
//   - SQL is read by psql's rules: an E'...' string takes backslash escapes,
//     block comments nest, and a backslash command ends with its line.
//   - Python is read by its tokenizer's rules for strings and comments.
//
// Every lexer here is linear in its input: there is no regular expression an
// untrusted script can make backtrack.
package highlight

import (
	"errors"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/jvinet/hangman/internal/analyze"
	"github.com/jvinet/hangman/internal/escape"
	"github.com/jvinet/hangman/internal/protocol"
)

// Class is what a run of source text is, for coloring.
type Class uint8

// Classes.
const (
	Plain    Class = iota // names, arguments, punctuation
	Keyword               // reserved words: if, then, def, SELECT
	Command               // a command, function or builtin name, or a psql backslash command
	String                // a quoted string or a here-document body
	Comment               // a comment
	Variable              // a variable or an expansion: $X, ${X}, :'var', $1
	Number                // a number
	Operator              // pipes, redirects, ;, && and the like
)

// Span is a run of source text in one class.
type Span struct {
	Text  string
	Class Class
}

// Lang is a language the review can color.
type Lang string

// Languages.
const (
	None   Lang = ""
	Bash   Lang = "bash"
	Python Lang = "python"
	SQL    Lang = "sql"
)

// Reasons a text is not colored. Each reads after "not highlighted: ".
var (
	ErrEscaped  = errors.New("it has characters the review escapes")
	ErrNoParse  = errors.New("it does not parse")
	ErrEncoding = errors.New("it declares a source encoding other than UTF-8")
	ErrSettings = errors.New("it changes a setting that decides how psql reads it")
	ErrNoLexer  = errors.New("there is no lexer for this language")
)

// ForKind returns the language of a request's script.
func ForKind(kind string) Lang {
	switch kind {
	case protocol.KindBash:
		return Bash
	case protocol.KindPython:
		return Python
	}
	return None
}

// ForFile returns the language of an aux file from its extension, or failing
// that, from its #! line.
func ForFile(name, body string) Lang {
	switch strings.ToLower(path.Ext(name)) {
	case ".sh", ".bash":
		return Bash
	case ".py":
		return Python
	case ".sql", ".psql", ".pgsql":
		return SQL
	}
	return shebang(body)
}

// shebang reads the interpreter from a #! line, through env.
func shebang(body string) Lang {
	line, ok := strings.CutPrefix(body, "#!")
	if !ok {
		return None
	}
	line, _, _ = strings.Cut(line, "\n")
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return None
	}
	prog := path.Base(fields[0])
	if prog == "env" {
		prog = ""
		for _, f := range fields[1:] {
			if !strings.HasPrefix(f, "-") {
				prog = path.Base(f)
				break
			}
		}
	}
	switch {
	case prog == "bash" || prog == "sh":
		return Bash
	case prog == "python" || strings.HasPrefix(prog, "python3"):
		return Python
	}
	return None
}

// Highlight splits src into runs that join back to exactly src, each with
// its class. When src can't be colored faithfully, it returns no runs and an
// error that says why.
//
// Text the review escapes is never colored: a carriage return ends a line
// for python and psql but not for the review, and such text is suspect in
// itself.
func Highlight(lang Lang, src string) ([]Span, error) {
	if _, iss := escape.Lines(src); iss.Escaped() {
		return nil, ErrEscaped
	}
	p := &painter{src: src}
	switch lang {
	case Bash:
		if err := paintBash(p); err != nil {
			return nil, err
		}
	case Python:
		// Python would decode it by its declaration, not as the review does.
		if enc, _ := analyze.PythonEncoding(src); enc != "" {
			return nil, ErrEncoding
		}
		lexPython(p)
	case SQL:
		if changesSQLReading(src) || !lexSQL(p) {
			return nil, ErrSettings
		}
	default:
		return nil, ErrNoLexer
	}
	return p.spans(), nil
}

// paintOp gives the bytes [from, to) a class.
type paintOp struct {
	from, to int
	class    Class
}

// painter collects classes for byte ranges of the source. A later paint
// wins, so a construct is painted first and what it contains over it.
type painter struct {
	src string
	ops []paintOp
}

func (p *painter) paint(from, to int, c Class) {
	from, to = max(from, 0), min(to, len(p.src))
	if from < to {
		p.ops = append(p.ops, paintOp{from: from, to: to, class: c})
	}
}

// classes resolves the paints, last first: each byte takes the class of the
// last paint that covers it, Plain if none does. next skips the bytes
// already decided, so each byte is assigned once, however deeply the paints
// nest.
func (p *painter) classes() []Class {
	out := make([]Class, len(p.src))
	next := make([]int32, len(p.src)+1)
	for i := range next {
		next[i] = int32(i) // a request body is far below 2 GiB
	}
	find := func(i int32) int32 {
		for next[i] != i {
			next[i] = next[next[i]]
			i = next[i]
		}
		return i
	}
	for k := len(p.ops) - 1; k >= 0; k-- {
		op := p.ops[k]
		for i := find(int32(op.from)); int(i) < op.to; i = find(i) {
			out[i] = op.class
			next[i] = i + 1
		}
	}
	return out
}

// spans joins bytes of one class into runs. A run only ends where a
// character starts, so none splits a UTF-8 sequence.
func (p *painter) spans() []Span {
	classes := p.classes()
	var out []Span
	start := 0
	for i := 1; i <= len(p.src); i++ {
		if i < len(p.src) && (classes[i] == classes[start] || !utf8.RuneStart(p.src[i])) {
			continue
		}
		out = append(out, Span{Text: p.src[start:i], Class: classes[start]})
		start = i
	}
	return out
}
