package analyze

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	"mvdan.cc/sh/v3/syntax"
)

// The text the analysis reads from a heredoc is the text bash gives the
// command, byte for byte: a quoted delimiter keeps every backslash, an
// unquoted one lets a backslash quote only \, $, ` and a newline, and <<-
// drops leading tabs. Before, a heredoc was unquoted like a word, so
// python -'s "\n" reached the analysis as "n".
func TestHeredocTextIsWhatBashGives(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not installed")
	}
	for _, src := range []string{
		"cat <<'EOF'\na \\n b \\\\ c \\$d $HOME `e`\nEOF\n",
		"cat <<EOF\na \\n b \\\\ c \\$d \\`e\\` f\\\ng\nEOF\n",
		"cat <<-EOF\n\ta \\n\n\t\tb \\$c\n\tEOF\n",
		"cat <<-'EOF'\n\ta \\n\n\t\tb\n\tEOF\n",
		"cat <<\\EOF\na \\n $HOME\nEOF\n",
		"cat <<E\"O\"F\na \\n $HOME\nEOF\n",
		"cat <<'EOF'\n# coding: unicode_escape\n# \\nimport os\nEOF\n",
	} {
		out, err := exec.CommandContext(context.Background(), bash, "--norc", "-c", src).Output()
		if err != nil {
			t.Fatalf("%q: %v", src, err)
		}
		f, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(src), "")
		if err != nil {
			t.Fatal(err)
		}
		w := newWalker(&Analysis{})
		w.src = src
		got, ok := w.stdinBody(f.Stmts[0])
		if !ok || got != string(out) {
			t.Errorf("%q: the analysis reads %q, bash gives %q", src, got, out)
		}
	}
}
