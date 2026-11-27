package highlight

import (
	"errors"
	"testing"
)

// Python honors a coding declaration in a file it runs, so under utf-7 a
// line the review shows as a comment runs. Python 3.14 printed from
//
//	# coding: utf-7
//	# +AAo-print("this line looks like a comment but runs")
func TestPythonWithAnotherEncodingIsNotColored(t *testing.T) {
	for _, src := range []string{
		"# coding: utf-7\n# +AAo-print('x')\n",
		"# coding: unicode_escape\n# a plain \\nprint('x')\n",
		"#!/usr/bin/env python3\n# -*- coding: latin-1 -*-\n",
		"# vim: set fileencoding=utf_16 :\n",
	} {
		if _, err := Highlight(Python, src); !errors.Is(err, ErrEncoding) {
			t.Errorf("%q: err = %v, want ErrEncoding", src, err)
		}
	}
	// Python reads these as UTF-8: the declaration names it, or python
	// doesn't look where the declaration is.
	for _, src := range []string{
		"# -*- coding: utf-8 -*-\nprint(1)\n",
		"#!/usr/bin/env python3\n# coding=UTF_8\n",
		"x = 1\n# coding: utf-7 after a line of code\n",
		"print(1)\n\n# coding: utf-7 on the third line\n",
	} {
		if _, err := Highlight(Python, src); err != nil {
			t.Errorf("%q: err = %v", src, err)
		}
	}
}

// None of these may draw os.remove as a string or a comment.
func TestPythonStringsEndWherePythonEndsThem(t *testing.T) {
	expect(t, Python, "s = '''it's\n'''\nos.remove(p)\n", []want{
		{"'''it's\n'''", String},
		{"os.remove(p)", Plain},
	})
	expect(t, Python, "print(\"don't\")  # it's\nos.remove(p)\n", []want{
		{"print", Command},
		{"\"don't\"", String},
		{"# it's", Comment},
		{"os.remove(p)", Plain},
	})
	expect(t, Python, "x = rb'\\'' + r\"\\\"\"; os.remove(p)\n", []want{
		{"rb'\\''", String}, // a backslash keeps a raw string open too
		{"r\"\\\"\"", String},
		{"os.remove(p)", Plain},
	})
	expect(t, Python, "x = 'unterminated\nos.remove(p)\n", []want{
		{"'unterminated", String}, // python refuses the file; the next line is still code
		{"os.remove(p)", Plain},
	})
}

// f-string and t-string fields are code (PEP 701): they nest strings with
// the same quote, comments, and fields in the format spec.
func TestPythonFieldsAreCode(t *testing.T) {
	expect(t, Python, "x = f\"{d[\"a\"]!r:>{width}} {{lit}} \\N{EM DASH} {exec(c)}\"\nos.remove(p)\n", []want{
		{"f\"{", String},
		{"d[", Plain},
		{"\"a\"", String},
		{"]", Plain},
		{"!r:>{", String},
		{"width", Plain},
		{"} {{lit}} \\N{EM DASH} {", String},
		{"exec", Command},
		{"(c)", Plain},
		{"}\"", String},
		{"os.remove(p)", Plain},
	})
	// A backslash doesn't escape a brace: python 3.14 prints \1 for
	// f"\{x}", with a warning, so the field runs.
	expect(t, Python, "f\"\\{exec(c)}\"\n", []want{
		{"f\"\\{", String},
		{"exec", Command},
		{"}\"", String},
	})
	expect(t, Python, "t'{x}' f'''{\n  a,  # it's\n}'''\nos.remove(p)\n", []want{
		{"t'{", String},
		{"x", Plain},
		{"}'", String},
		{"a,", Plain},
		{"# it's", Comment},
		{"}'''", String},
		{"os.remove(p)", Plain},
	})
}

func TestPythonWords(t *testing.T) {
	expect(
		t,
		Python,
		"@app.route('/')\nasync def handler(x=1.5e-3):\n    return obj.print(len(x)) if x else None\n",
		[]want{
			{"@app.route", Command},
			{"'/'", String},
			{"async", Keyword},
			{"def", Keyword},
			{"handler", Command},
			{"=", Operator},
			{"1.5e-3", Number},
			{"return", Keyword},
			{"obj.print", Plain}, // an attribute, not the builtin
			{"len", Command},
			{"if", Keyword},
			{"else", Keyword},
			{"None", Keyword},
		},
	)
}
