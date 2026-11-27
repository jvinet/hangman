package highlight

import "strings"

// changesSQLReading reports whether SQL text names a setting that changes how
// psql splits it into strings and statements: standard_conforming_strings,
// which decides whether a backslash escapes a quote in an ordinary string,
// or the client encoding, which decides whether a byte is a backslash or half
// of a character. A mention anywhere counts, in a comment too. lexSQL catches
// SET NAMES, which is the client encoding by another name.
func changesSQLReading(src string) bool {
	s := strings.ToLower(src)
	return strings.Contains(s, "standard_conforming_strings") ||
		strings.Contains(s, "client_encoding") ||
		strings.Contains(s, `\encoding`)
}

// lexSQL colors SQL by the rules psql reads it with: PostgreSQL's rules for
// strings, quoted identifiers and comments, which psql follows to find where
// a statement ends, and psql's own for its variables and backslash commands.
// The rules assume standard_conforming_strings is on and a UTF-8 client
// encoding. It returns false when the text sets the encoding with SET NAMES.
func lexSQL(p *painter) bool {
	l := &sqlLexer{p: p, src: p.src}
	for l.i < len(l.src) {
		l.token()
	}
	return !l.setNames
}

type sqlLexer struct {
	p        *painter
	src      string
	prev     string // the last word, lowercased, when nothing but blanks and comments followed it
	i        int
	setNames bool
}

func (l *sqlLexer) peek(n int) byte {
	if l.i+n < len(l.src) {
		return l.src[l.i+n]
	}
	return 0
}

func (l *sqlLexer) token() {
	c := l.src[l.i]
	if l.quoted() || l.special() {
		if c != '-' && c != '/' { // a comment keeps the last word
			l.prev = ""
		}
		return
	}
	switch {
	case isSQLIdentStart(c):
		l.word()
	case isDigit(c) || c == '.' && isDigit(l.peek(1)):
		l.prev = ""
		start := l.i
		l.number()
		l.p.paint(start, l.i, Number)
	case c == ';' || strings.IndexByte("+-*/<>=~!@#%^&|`?", c) >= 0:
		l.prev = ""
		l.p.paint(l.i, l.i+1, Operator)
		l.i++
	default:
		if c != ' ' && c != '\t' && c != '\n' {
			l.prev = ""
		}
		l.i++
	}
}

// quoted lexes comments, strings and quoted identifiers, and reports whether
// one started at l.i.
func (l *sqlLexer) quoted() bool {
	c, next := l.src[l.i], l.peek(1)
	q := l.quote()
	switch {
	case c == '-' && next == '-':
		l.comment()
	case c == '/' && next == '*':
		l.blockComment()
	case l.src[q] == '\'':
		l.str(q, c|0x20 == 'e')
	case l.src[q] == '"':
		l.ident(q)
	default:
		return false
	}
	return true
}

// quote returns where the quote is of a string or quoted identifier that
// starts at l.i: l.i itself, or after a prefix, as in E'...', B'...',
// X'...', N'...', U&'...' and U&"...". A letter is a prefix only at the
// start of a token, which l.i always is: word consumes whole identifiers.
func (l *sqlLexer) quote() int {
	switch c := l.src[l.i] | 0x20; { // lowercase, for letters
	case strings.IndexByte("ebxn", c) >= 0 && l.peek(1) == '\'':
		return l.i + 1
	case c == 'u' && l.peek(1) == '&' && (l.peek(2) == '\'' || l.peek(2) == '"'):
		return l.i + 2
	}
	return l.i
}

// special lexes $, : and \, which start parameters, dollar quotes, psql
// variables, casts and backslash commands.
func (l *sqlLexer) special() bool {
	switch l.src[l.i] {
	case '$':
		l.dollar()
	case ':':
		l.colon()
	case '\\':
		l.backslash()
	default:
		return false
	}
	return true
}

func (l *sqlLexer) comment() {
	end := strings.IndexByte(l.src[l.i:], '\n')
	if end < 0 {
		end = len(l.src) - l.i
	}
	l.p.paint(l.i, l.i+end, Comment)
	l.i += end
}

// blockComment lexes a /* comment */. They nest.
func (l *sqlLexer) blockComment() {
	start := l.i
	depth := 0
	for l.i < len(l.src) {
		switch {
		case strings.HasPrefix(l.src[l.i:], "/*"):
			depth++
			l.i += 2
		case strings.HasPrefix(l.src[l.i:], "*/"):
			depth--
			l.i += 2
		default:
			l.i++
		}
		if depth == 0 {
			break
		}
	}
	l.p.paint(start, l.i, Comment)
}

// str lexes a string from its prefix at l.i to the closing quote; q is the
// opening quote. Two quotes in a row stand for one in every string; in an
// E'...' string a backslash escapes the next character too.
func (l *sqlLexer) str(q int, escapes bool) {
	start := l.i
	i := q + 1
	for i < len(l.src) {
		switch {
		case l.src[i] == '\\' && escapes:
			i += 2
			continue
		case l.src[i] == '\'' && i+1 < len(l.src) && l.src[i+1] == '\'':
			i += 2
			continue
		case l.src[i] == '\'':
			l.i = i + 1
			l.p.paint(start, l.i, String)
			return
		}
		i++
	}
	l.i = len(l.src)
	l.p.paint(start, l.i, String)
}

// ident lexes a quoted identifier from l.i; q is the opening quote. It is
// a name, not a string, so it stays Plain.
func (l *sqlLexer) ident(q int) {
	i := q + 1
	for i < len(l.src) {
		if l.src[i] == '"' {
			if i+1 < len(l.src) && l.src[i+1] == '"' {
				i += 2
				continue
			}
			l.i = i + 1
			return
		}
		i++
	}
	l.i = len(l.src)
}

// dollar lexes $1, a parameter, or a dollar-quoted string: $tag$ to the next
// $tag$, with nothing special between.
func (l *sqlLexer) dollar() {
	start := l.i
	i := l.i + 1
	if isDigit(l.peek(1)) {
		for i < len(l.src) && isDigit(l.src[i]) {
			i++
		}
		l.p.paint(start, i, Variable)
		l.i = i
		return
	}
	if i < len(l.src) && isSQLIdentStart(l.src[i]) {
		for i < len(l.src) && (isSQLIdentStart(l.src[i]) || isDigit(l.src[i])) {
			i++
		}
	}
	if i >= len(l.src) || l.src[i] != '$' {
		l.i++ // a lone $
		return
	}
	tag := l.src[start : i+1]
	end := strings.Index(l.src[i+1:], tag)
	if end < 0 {
		l.i = len(l.src)
	} else {
		l.i = i + 1 + end + len(tag)
	}
	l.p.paint(start, l.i, String)
}

// colon lexes ::, a cast, or a psql variable: :name, :'name', :"name" or
// :{?name}. psql takes :'name' as a variable only when it is closed; else
// the colon stands alone and the quote starts a string.
func (l *sqlLexer) colon() {
	start := l.i
	switch next := l.peek(1); {
	case next == ':':
		l.p.paint(start, start+2, Operator)
		l.i += 2
		return
	case next == '\'' || next == '"':
		if end := l.varName(start + 2); end > start+2 && end < len(l.src) && l.src[end] == next {
			l.i = end + 1
			l.p.paint(start, l.i, Variable)
			return
		}
	case next == '{' && l.peek(2) == '?':
		if end := l.varName(start + 3); end > start+3 && end < len(l.src) && l.src[end] == '}' {
			l.i = end + 1
			l.p.paint(start, l.i, Variable)
			return
		}
	case isSQLVarChar(next):
		l.i = l.varName(start + 1)
		l.p.paint(start, l.i, Variable)
		return
	}
	l.i++
}

// varName returns where the psql variable name starting at i ends.
func (l *sqlLexer) varName(i int) int {
	for i < len(l.src) && isSQLVarChar(l.src[i]) {
		i++
	}
	return i
}

// backslash lexes \; and \:, which psql passes on as ; and :, or a backslash
// command, which runs to the end of its line, wherever its quotes are.
func (l *sqlLexer) backslash() {
	if next := l.peek(1); next == ';' || next == ':' {
		l.p.paint(l.i, l.i+2, Operator)
		l.i += 2
		return
	}
	end := strings.IndexByte(l.src[l.i:], '\n')
	if end < 0 {
		end = len(l.src) - l.i
	}
	l.p.paint(l.i, l.i+end, Command)
	l.i += end
}

// word lexes an identifier or a keyword.
func (l *sqlLexer) word() {
	start := l.i
	for l.i < len(l.src) && (isSQLIdentStart(l.src[l.i]) || isDigit(l.src[l.i]) || l.src[l.i] == '$') {
		l.i++
	}
	word := strings.ToLower(l.src[start:l.i])
	if sqlKeywords[word] {
		l.p.paint(start, l.i, Keyword)
	}
	if l.prev == "set" && word == "names" {
		l.setNames = true
	}
	l.prev = word
}

func (l *sqlLexer) number() {
	hex := l.src[l.i] == '0' && strings.IndexByte("xXoObB", l.peek(1)) >= 0
	for l.i < len(l.src) {
		c := l.src[l.i]
		sign := (c == '+' || c == '-') && !hex && (l.src[l.i-1] == 'e' || l.src[l.i-1] == 'E')
		if !isLetter(c) && !isDigit(c) && c != '_' && c != '.' && !sign {
			return
		}
		l.i++
	}
}

func isSQLIdentStart(c byte) bool { return isLetter(c) || c == '_' || c >= 0x80 }
func isSQLVarChar(c byte) bool    { return isSQLIdentStart(c) || isDigit(c) }

var sqlKeywords = set(
	"abort", "add", "all", "alter", "analyze", "and", "any", "array", "as", "asc", "begin", "between",
	"by", "call", "cascade", "case", "cast", "check", "close", "collate", "column", "commit", "committed",
	"concurrently", "conflict", "constraint", "copy", "create", "cross", "cursor", "database", "deallocate",
	"declare", "default", "delete", "desc", "discard", "distinct", "do", "drop", "else", "end", "except",
	"exclusive", "execute", "exists", "explain", "extension", "false", "fetch", "filter", "first", "for",
	"foreign", "from", "full", "function", "grant", "group", "having", "if", "ilike", "in", "index",
	"inner", "insert", "intersect", "interval", "into", "is", "isolation", "join", "key", "language",
	"last", "lateral", "left", "level", "like", "limit", "listen", "local", "lock", "locked", "matched",
	"materialized", "merge", "mode", "natural", "next", "not", "nothing", "notify", "nowait", "null",
	"nulls", "offset", "on", "only", "or", "order", "outer", "over", "owner", "partition", "prepare",
	"primary", "procedure", "read", "recursive", "references", "refresh", "release", "rename", "repeatable",
	"replace", "reset", "restrict", "return", "returning", "returns", "revoke", "right", "role", "rollback",
	"row", "rows", "savepoint", "schema", "select", "sequence", "serializable", "session", "set", "share",
	"show", "similar", "skip", "some", "start", "table", "temp", "temporary", "then", "to", "transaction",
	"trigger", "true", "truncate", "type", "union", "unique", "unlogged", "update", "user", "using",
	"vacuum", "values", "verbose", "view", "when", "where", "window", "with", "work", "write",
)
