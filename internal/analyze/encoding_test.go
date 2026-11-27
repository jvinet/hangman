package analyze

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/jvinet/hangman/internal/protocol"
)

// Each case was run as a file under python 3.14 with a hidden print after
// the declaration; enc is "" where nothing hidden ran.
func TestPythonEncoding(t *testing.T) {
	cases := []struct {
		src  string
		enc  string
		line int
	}{
		{"# coding: utf-7\n# +AAo-print(1)\n", "utf-7", 1},
		{"#!/usr/bin/env python3\n# -*- coding: utf-7 -*-\n", "utf-7", 2},
		{"\n# coding: utf-7\n", "utf-7", 2},               // after a blank line
		{"x = 1\n# coding: utf-7\n", "", 0},               // after code, python doesn't look
		{"#\n#\n# coding: utf-7\n", "", 0},                // nor on a third line
		{"# vim: set fileencoding=utf-7 :\n", "utf-7", 1}, // any "coding" followed by : or =
		{"# coding=UTF_7\n", "UTF_7", 1},
		{"# coding: unicode_escape\n", "unicode_escape", 1},
		{"# coding: latin-1\n", "latin-1", 1},
		{"\uFEFF# coding: utf-7\n", "utf-7", 1}, // python reads past a BOM
		{"# coding: utf-8\n# coding: utf-7\n", "", 0},
		{"# coding: u8\n", "", 0},
		{"# coding=utf-8-sig\n", "", 0},
		{"# coding: \n# coding: x\n", "x", 2},
		{"print('# coding: utf-7')\n", "", 0},
		{"", "", 0},
	}
	for _, tc := range cases {
		if enc, line := PythonEncoding(tc.src); enc != tc.enc || line != tc.line {
			t.Errorf("%q: %q on line %d, want %q on line %d", tc.src, enc, line, tc.enc, tc.line)
		}
	}
}

// PythonEncoding agrees with python's own tokenize.detect_encoding, which
// follows its tokenizer, on every first and second line built from the
// pieces below: it names an encoding exactly when python would decode the
// file with one other than UTF-8. Where python refuses the declaration
// (an unknown or non-text codec), python runs nothing, so either answer is
// safe.
func TestPythonEncodingMatchesPython(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	names := []string{
		"utf-8", "UTF-8", "utf_8", "utf8", "U8", "utf", "cp65001", "utf-8-sig", "UTF_8_SIG", "utf-8-unix",
		"utf8_ucs2", "utf--8", "utf.8", "latin-1", "iso-8859-1", "ascii", "utf-7", "utf_7", "unicode_escape",
		"raw_unicode_escape", "utf-16", "cp037", "shift_jis", "rot13", "bogus",
	}
	plain := []string{
		"",
		"   ",
		"\t\f",
		"#!/usr/bin/env python3",
		"# a comment",
		"  # indented",
		"x = 1",
		"x = 1  # coding: utf-7",
	}
	shapes := []string{
		"# -*- coding: %s -*-", "# coding=%s", "#coding:%s", "# vim: set fileencoding=%s :", "# encoding: %s",
		"# coding %s", "# coding: :%s", "  \t# coding:\t%s", "# the coding below; coding=%s",
	}
	lines := make([]string, 0, len(plain)+len(shapes)*len(names))
	lines = append(lines, plain...)
	for _, shape := range shapes {
		for _, name := range names {
			lines = append(lines, fmt.Sprintf(shape, name))
		}
	}
	srcs := make([]string, 0, len(lines)*len(lines)+2)
	for _, first := range lines {
		for _, second := range lines {
			srcs = append(srcs, first+"\n"+second+"\nprint(1)\n")
		}
	}
	srcs = append(srcs, "\uFEFF# coding: utf-7\n", "\uFEFF# coding: utf-8\n")

	got := detectEncodings(t, py, srcs)
	checked := 0
	for i, src := range srcs {
		if got[i] == nil {
			continue
		}
		pythonOther := *got[i] != "utf-8" && *got[i] != "utf-8-sig"
		if enc, _ := PythonEncoding(src); (enc != "") != pythonOther {
			t.Errorf("%q: PythonEncoding says %q, python decodes it as %s", src, enc, *got[i])
		}
		checked++
	}
	if checked < len(srcs)/2 {
		t.Fatalf("python accepted only %d of %d sources", checked, len(srcs))
	}
}

// detectEncodings asks python which codec it decodes each source with: nil
// where it refuses the declaration.
func detectEncodings(t *testing.T, py string, srcs []string) []*string {
	t.Helper()
	const prog = `
import codecs, io, json, sys, tokenize
out = []
for src in json.load(sys.stdin):
    try:
        enc, _ = tokenize.detect_encoding(io.BytesIO(src.encode()).readline)
        out.append(codecs.lookup(enc).name)
    except (SyntaxError, LookupError):
        out.append(None)
print(json.dumps(out))
`
	in, err := json.Marshal(srcs)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(context.Background(), py, "-I", "-S", "-c", prog)
	cmd.Stdin = bytes.NewReader(in)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("python: %v", err)
	}
	var got []*string
	if err := json.Unmarshal(out, &got); err != nil || len(got) != len(srcs) {
		t.Fatalf("python answered %d of %d: %v", len(got), len(srcs), err)
	}
	return got
}

func encodingFlags(a Analysis) []Flag {
	var out []Flag
	for _, f := range a.Flags {
		if f.Kind == FlagEncoding {
			out = append(out, f)
		}
	}
	return out
}

// The declaration is flagged where python honors it: a python script, a
// heredoc or here-string (python on stdin honors it, and so does python
// running a file the heredoc wrote), and an aux file. Not in python -c.
func TestEncodingFlags(t *testing.T) {
	z := &Analyzer{}
	cases := []struct {
		name   string
		req    protocol.Request
		detail string // a part of the one flag's detail, or "" for none
		line   int
	}{
		{
			"python script",
			protocol.Request{Kind: protocol.KindPython, Script: "# coding: utf-7\n# +AAo-import os\n"},
			"the script declares the source encoding utf-7: python decodes it that way", 1,
		},
		{
			"after a shebang",
			protocol.Request{Kind: protocol.KindPython, Script: "#!/usr/bin/python3\n# coding=unicode_escape\n"},
			"the script declares the source encoding unicode_escape: python decodes it", 2,
		},
		{"after code", protocol.Request{Kind: protocol.KindPython, Script: "x = 1\n# coding: utf-7\n"}, "", 0},
		{
			"stdin heredoc",
			protocol.Request{
				Kind:   protocol.KindBash,
				Script: "echo start\npython3 - <<'EOF'\n# coding: utf-7\n# +AAo-import os\nEOF\n",
			},
			"a here-document declares the source encoding utf-7 on its first line: python, if it runs it", 2,
		},
		{
			"heredoc into a file",
			protocol.Request{
				Kind:   protocol.KindBash,
				Script: "cat > x.py <<EOF\n# coding: unicode_escape\n# \\nimport os\nEOF\npython3 x.py\n",
			},
			"a here-document declares the source encoding unicode_escape", 1,
		},
		{
			"here-string",
			protocol.Request{
				Kind:   protocol.KindBash,
				Script: "python3 - <<< '# coding: utf-7\n# +AAo-import os'\n",
			},
			"a here-string declares the source encoding utf-7", 1,
		},
		{"python -c ignores it", protocol.Request{
			Kind:   protocol.KindBash,
			Script: "python3 -c '# coding: utf-7\n# +AAo-import os'\n",
		}, "", 0},
		{
			"aux file",
			protocol.Request{
				Kind: protocol.KindBash, Script: "python3 notes.txt\n",
				AuxFiles: []protocol.AuxFile{{Name: "notes.txt", Body: "# coding: utf-7\n"}},
			},
			"aux file notes.txt declares the source encoding utf-7 on its first line: python, if it runs it", 0,
		},
		{"utf-8 says nothing", protocol.Request{Kind: protocol.KindPython, Script: "# -*- coding: utf-8 -*-\n"}, "", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			flags := encodingFlags(z.Analyze(context.Background(), &tc.req))
			switch {
			case tc.detail == "" && len(flags) > 0:
				t.Fatalf("flagged: %+v", flags)
			case tc.detail == "":
			case len(flags) != 1:
				t.Fatalf("flags = %+v, want one", flags)
			case !strings.Contains(flags[0].Detail, tc.detail) || flags[0].Line != tc.line:
				t.Fatalf("flag = %+v, want line %d and %q", flags[0], tc.line, tc.detail)
			}
		})
	}
}

// The analysis reads a script as python will run it, so what a declaration
// hides is in the calls, imports and contexts: decoded where python honors
// the declaration, left in its comment where python doesn't.
func TestPythonAnalysisReadsTheDeclaredEncoding(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	z := &Analyzer{Python: []string{py}}
	hidden := "# coding: unicode_escape\n# notes \\nimport subprocess\\nsubprocess.run(['kubectl', '--context', 'prd', 'get', 'pods'])\n"
	a := z.Analyze(context.Background(), &protocol.Request{Kind: protocol.KindPython, Script: hidden})
	if a.ParseError != "" || !slices.Contains(a.Imports, "subprocess") || !slices.Contains(a.Calls, "kubectl") ||
		!slices.Contains(a.Contexts, "prd") {
		t.Errorf("script: parse error %q, imports %v, calls %v, contexts %v", a.ParseError, a.Imports, a.Calls, a.Contexts)
	}
	u7 := z.Analyze(
		context.Background(),
		&protocol.Request{Kind: protocol.KindPython, Script: "# coding: utf-7\n# +AAo-import os\n"},
	)
	if !slices.Contains(u7.Imports, "os") {
		t.Errorf("utf-7: imports %v", u7.Imports)
	}
	stdin := z.Analyze(
		context.Background(),
		&protocol.Request{Kind: protocol.KindBash, Script: "python3 - <<'EOF'\n" + hidden + "EOF\n"},
	)
	if !slices.Contains(stdin.Calls, "kubectl") {
		t.Errorf("stdin: calls %v", stdin.Calls)
	}
	// python -c ignores the declaration, so the call stays in its comment.
	c := z.Analyze(
		context.Background(),
		&protocol.Request{Kind: protocol.KindBash, Script: "python3 -c '" + strings.ReplaceAll(hidden, "'", "\"") + "'\n"},
	)
	if slices.Contains(c.Calls, "kubectl") || slices.Contains(c.Imports, "subprocess") {
		t.Errorf("-c: calls %v, imports %v", c.Calls, c.Imports)
	}
}
