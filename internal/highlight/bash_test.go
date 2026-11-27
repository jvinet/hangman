package highlight

import (
	"errors"
	"testing"
)

// The case that rules out a regular-expression lexer. The here-document's
// body has a line starting with its delimiter and an apostrophe; chroma's
// bash lexer (v2.27.0) ended the here-document at "EOF-style", took the
// apostrophe for a quote, and drew rm -rf as a string. Bash runs it.
func TestBashHeredocCantHideTheNextCommand(t *testing.T) {
	src := "cat <<EOF\nEOF-style markers aren't parsed here\nEOF\nrm -rf /important\necho 'done'\n"
	expect(t, Bash, src, []want{
		{"cat", Command},
		{"<<", Operator},
		{"EOF", Plain}, // the delimiter word
		{"EOF-style markers aren't parsed here\n", String},
		{"EOF", Operator}, // the line that ends the body
		{"rm", Command},
		{" -rf /important", Plain},
		{"echo", Command},
		{"'done'", String},
	})
}

// Command substitution runs wherever it is written, so it is drawn as code
// inside a string or an unquoted here-document. In a quoted here-document
// it is text, and drawn as text.
func TestBashSubstitutionIsCodeInsideStrings(t *testing.T) {
	expect(t, Bash, "echo \"a $(rm -rf /x) b\"\n", []want{
		{"\"a ", String},
		{"$(", Operator},
		{"rm", Command},
		{" -rf /x", Plain},
		{")", Operator},
		{" b\"", String},
	})
	expect(t, Bash, "cat <<EOF\nnow $(date -u) $HOME\nEOF\n", []want{
		{"now ", String},
		{"date", Command},
		{" -u", Plain},
		{"$HOME", Variable},
		{"EOF", Operator},
	})
	expect(t, Bash, "cat <<'EOF'\nnow $(date -u) $HOME\nEOF\n", []want{
		{"'EOF'", String},
		{"now $(date -u) $HOME\n", String},
	})
}

func TestBashWords(t *testing.T) {
	expect(t, Bash, "if true; then echo if then; fi # it's a comment\necho a#b\n", []want{
		{"if", Keyword},
		{"true", Command},
		{";", Operator},
		{"then", Keyword},
		{"echo", Command},
		{" if then", Plain}, // arguments, not reserved words
		{"fi", Keyword},
		{"# it's a comment", Comment},
		{"a#b", Plain}, // not a comment: # inside a word
	})
	expect(t, Bash, "\"rm\" -rf /; $cmd x; FOO=1 env | sort >> out 2>&1 &\n", []want{
		{"\"rm\"", Command}, // quoted, but still the command bash runs
		{"$cmd", Variable},
		{"FOO", Variable},
		{"env", Command},
		{"|", Operator},
		{"sort", Command},
		{">>", Operator},
		{"2>&", Operator},
		{"&", Operator},
	})
	expect(t, Bash, "for i in a b; do local x=$((i + 1)); done\ncase $x in y) :;; esac\n", []want{
		{"for", Keyword},
		{"i", Variable},
		{"in", Keyword},
		{"do", Keyword},
		{"local", Keyword},
		{"x", Variable},
		{"$((", Operator},
		{"+", Operator},
		{"))", Operator},
		{"done", Keyword},
		{"case", Keyword},
		{"$x", Variable},
		{"in", Keyword},
		{";;", Operator},
		{"esac", Keyword},
	})
}

func TestBashThatDoesNotParseIsNotColored(t *testing.T) {
	for _, src := range []string{"echo $(\n", "cat <<EOF\nno end\n", "if then fi\n"} {
		if _, err := Highlight(Bash, src); !errors.Is(err, ErrNoParse) {
			t.Errorf("%q: err = %v, want ErrNoParse", src, err)
		}
	}
}
