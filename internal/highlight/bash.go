package highlight

import (
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// paintBash colors a bash script from its syntax tree, parsed the way the
// analysis parses it. Bash runs a script line by line, so a lexer that
// disagreed with it about where a quote or a here-document ends would draw
// lines that run as inert text: the reason a regular-expression lexer is not
// used here.
func paintBash(p *painter) error {
	f, err := syntax.NewParser(syntax.Variant(syntax.LangBash), syntax.KeepComments(true)).
		Parse(strings.NewReader(p.src), "")
	if err != nil {
		return ErrNoParse
	}
	b := &bashPainter{p: p}
	syntax.Walk(f, func(n syntax.Node) bool {
		if n != nil {
			b.node(n)
		}
		return true
	})
	// Command names go last, so a quoted one still reads as a command.
	for _, w := range b.commands {
		p.paint(off(w.Pos()), off(w.End()), Command)
	}
	return nil
}

type bashPainter struct {
	p        *painter
	commands []*syntax.Word
}

func off(p syntax.Pos) int { return int(p.Offset()) }

func (b *bashPainter) node(n syntax.Node) {
	if b.expansion(n) || b.command(n) || b.compound(n) {
		return
	}
	b.operator(n)
}

// expansion paints quoting, expansions and comments. A command or process
// substitution is code wherever it appears, a string or a here-document
// included, so its whole range is reset to Plain before its contents paint.
func (b *bashPainter) expansion(n syntax.Node) bool {
	switch n := n.(type) {
	case *syntax.Comment:
		b.whole(n, Comment)
	case *syntax.SglQuoted, *syntax.DblQuoted:
		b.whole(n, String)
	case *syntax.ParamExp:
		b.whole(n, Variable)
	case *syntax.CmdSubst:
		b.whole(n, Plain)
		open := 2 // $(
		if n.Backquotes {
			open = 1
		}
		b.op(n.Left, open)
		b.op(n.Right, 1)
	case *syntax.ProcSubst:
		b.whole(n, Plain)
		b.op(n.OpPos, 2)
		b.op(n.Rparen, 1)
	case *syntax.ArithmExp:
		b.whole(n, Plain)
		if n.Bracket {
			b.op(n.Left, 2) // $[
			b.op(n.Right, 1)
		} else {
			b.op(n.Left, 3) // $((
			b.op(n.Right, 2)
		}
	case *syntax.Redirect:
		b.redirect(n)
	default:
		return false
	}
	return true
}

// command paints command names, assignments and the reserved words that
// begin a simple-looking command.
func (b *bashPainter) command(n syntax.Node) bool {
	switch n := n.(type) {
	case *syntax.CallExpr:
		if len(n.Args) > 0 && literal(n.Args[0]) {
			b.commands = append(b.commands, n.Args[0])
		}
	case *syntax.Assign:
		if n.Name != nil {
			b.whole(n.Name, Variable)
		}
	case *syntax.DeclClause:
		if n.Variant != nil {
			b.whole(n.Variant, Keyword)
		}
	case *syntax.FuncDecl:
		if n.RsrvWord {
			b.word(n.Position)
		}
		if n.Name != nil {
			b.whole(n.Name, Command)
		}
	case *syntax.LetClause:
		b.word(n.Let)
	case *syntax.TimeClause:
		b.word(n.Time)
	case *syntax.CoprocClause:
		b.word(n.Coproc)
	default:
		return false
	}
	return true
}

// compound paints the reserved words and brackets of compound commands.
func (b *bashPainter) compound(n syntax.Node) bool {
	switch n := n.(type) {
	case *syntax.IfClause:
		b.words(n.Position, n.ThenPos, n.FiPos)
	case *syntax.WhileClause:
		b.words(n.WhilePos, n.DoPos, n.DonePos)
	case *syntax.ForClause:
		b.words(n.ForPos, n.DoPos, n.DonePos)
	case *syntax.WordIter:
		b.word(n.InPos)
		if n.Name != nil {
			b.whole(n.Name, Variable)
		}
	case *syntax.CaseClause:
		b.words(n.Case, n.In, n.Esac)
	case *syntax.Block:
		b.op(n.Lbrace, 1)
		b.op(n.Rbrace, 1)
	case *syntax.Subshell:
		b.op(n.Lparen, 1)
		b.op(n.Rparen, 1)
	case *syntax.TestClause:
		b.op(n.Left, 2) // [[
		b.op(n.Right, 2)
	case *syntax.ArithmCmd:
		b.op(n.Left, 2) // ((
		b.op(n.Right, 2)
	case *syntax.CStyleLoop:
		b.op(n.Lparen, 2)
		b.op(n.Rparen, 2)
	default:
		return false
	}
	return true
}

// operator paints the operators that join commands, tests and arithmetic.
func (b *bashPainter) operator(n syntax.Node) {
	switch n := n.(type) {
	case *syntax.Stmt:
		if n.Negated {
			b.op(n.Position, 1) // !
		}
		b.op(n.Semicolon, 1) // ; or &: in bash, |& is a pipe
	case *syntax.BinaryCmd:
		b.op(n.OpPos, len(n.Op.String()))
	case *syntax.CaseItem:
		b.op(n.OpPos, len(n.Op.String()))
	case *syntax.BinaryTest:
		b.op(n.OpPos, len(n.Op.String()))
	case *syntax.UnaryTest:
		b.op(n.OpPos, len(n.Op.String()))
	case *syntax.BinaryArithm:
		b.op(n.OpPos, len(n.Op.String()))
	case *syntax.UnaryArithm:
		b.op(n.OpPos, len(n.Op.String()))
	}
}

// redirect paints a redirection's operator, with its file descriptor, and a
// here-document's body as a string. The line that ends the here-document
// is painted as an operator, so where the body stops is plain to see. The
// expansions in an unquoted body paint over it, since bash runs them.
func (b *bashPainter) redirect(r *syntax.Redirect) {
	from := off(r.OpPos)
	if r.N != nil {
		from = off(r.N.Pos())
	}
	b.p.paint(from, off(r.OpPos)+len(r.Op.String()), Operator)
	if r.Hdoc == nil {
		return
	}
	start, end := off(r.Hdoc.Pos()), off(r.Hdoc.End())
	b.p.paint(start, end, String)
	body := b.p.src[start:end]
	last := strings.LastIndexByte(body, '\n') + 1
	if delim, ok := unquote(r.Word); ok && strings.TrimLeft(body[last:], "\t") == delim {
		b.p.paint(start+last, end, Operator)
	}
}

// whole paints a node's whole range. n must not be a nil pointer.
func (b *bashPainter) whole(n syntax.Node, c Class) {
	b.p.paint(off(n.Pos()), off(n.End()), c)
}

// op paints the n bytes of an operator at pos.
func (b *bashPainter) op(pos syntax.Pos, n int) {
	if pos.IsValid() {
		b.p.paint(off(pos), off(pos)+n, Operator)
	}
}

// word paints the reserved word that starts at pos.
func (b *bashPainter) word(pos syntax.Pos) {
	if !pos.IsValid() {
		return
	}
	start := off(pos)
	end := start
	for end < len(b.p.src) && isLetter(b.p.src[end]) {
		end++
	}
	b.p.paint(start, end, Keyword)
}

func (b *bashPainter) words(pos ...syntax.Pos) {
	for _, p := range pos {
		b.word(p)
	}
}

func isLetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

// literal reports whether a word is fixed text, however it is quoted: the
// name bash runs is known without running anything.
func literal(w *syntax.Word) bool {
	_, ok := unquote(w)
	return ok
}

// unquote returns a word's value with its quoting removed, when the word is
// fixed text.
func unquote(w *syntax.Word) (string, bool) {
	if w == nil {
		return "", false
	}
	var sb strings.Builder
	for _, part := range w.Parts {
		switch part := part.(type) {
		case *syntax.Lit:
			sb.WriteString(unescape(part.Value))
		case *syntax.SglQuoted:
			if part.Dollar {
				return "", false
			}
			sb.WriteString(part.Value)
		case *syntax.DblQuoted:
			for _, inner := range part.Parts {
				lit, ok := inner.(*syntax.Lit)
				if !ok {
					return "", false
				}
				sb.WriteString(lit.Value)
			}
		default:
			return "", false
		}
	}
	return sb.String(), true
}

// unescape drops the backslashes that quote the next character in an
// unquoted word.
func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var sb strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		sb.WriteByte(s[i])
	}
	return sb.String()
}
