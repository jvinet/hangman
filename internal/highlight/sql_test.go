package highlight

import (
	"errors"
	"testing"
)

// Each of these drew DELETE or DROP as a string in chroma's PostgreSQL lexer
// (v2.27.0), or would with a lexer that missed the rule. psql runs them.
func TestSQLQuotesEndWherePsqlEndsThem(t *testing.T) {
	expect(t, SQL, "SELECT E'it\\'s'; DELETE FROM users; SELECT 'x';\n", []want{
		{"SELECT", Keyword},
		{"E'it\\'s'", String}, // a backslash escapes in an E'' string
		{";", Operator},
		{"DELETE", Keyword},
		{"FROM", Keyword},
		{" users", Plain},
		{"'x'", String},
	})
	expect(t, SQL, "SELECT 'C:\\dir\\'; DROP TABLE t; --'\n", []want{
		{"'C:\\dir\\'", String}, // but not in an ordinary one
		{"DROP", Keyword},
		{"--'", Comment},
	})
	expect(t, SQL, "SELECT 'it''s'; DROP TABLE t;\n", []want{
		{"'it''s'", String},
		{"DROP", Keyword},
	})
	expect(t, SQL, "SELECT \"it's\" FROM t; DROP TABLE t;\n", []want{
		{"\"it's\"", Plain}, // a quoted identifier is a name
		{"DROP", Keyword},
	})
	expect(t, SQL, "SELECT $fn$ it's $x$ $fn$; DROP TABLE t; SELECT $1, a$b;\n", []want{
		{"$fn$ it's $x$ $fn$", String},
		{"DROP", Keyword},
		{"$1", Variable},
		{"a$b", Plain}, // $ inside an identifier
	})
	expect(t, SQL, "-- it's\nDELETE FROM t; /* a /* b */ it's */ DROP TABLE t;\n", []want{
		{"-- it's", Comment},
		{"DELETE", Keyword},
		{"/* a /* b */ it's */", Comment}, // block comments nest
		{"DROP", Keyword},
	})
}

// A backslash command ends with its line, wherever its quotes are, so an
// apostrophe in it can't carry a string onto the next statement.
func TestSQLBackslashCommandsEndWithTheLine(t *testing.T) {
	expect(
		t,
		SQL,
		"\\echo Let's begin\nDELETE FROM users;\n\\set ON_ERROR_STOP on\nSELECT 1 \\; SELECT 2 \\gset\n",
		[]want{
			{"\\echo Let's begin", Command},
			{"DELETE", Keyword},
			{"\\set ON_ERROR_STOP on", Command},
			{"SELECT", Keyword},
			{"\\;", Operator}, // not a command: psql passes on the ;
			{"SELECT", Keyword},
			{"\\gset", Command},
		},
	)
}

func TestSQLPsqlVariables(t *testing.T) {
	expect(t, SQL, "SELECT :'id'::int, :n, :\"col\", :{?flag} FROM t WHERE a = :'x y' AND b = :'';\n", []want{
		{":'id'", Variable},
		{"::", Operator},
		{"int", Plain},
		{":n", Variable},
		{":\"col\"", Variable},
		{":{?flag}", Variable},
		{":", Plain}, // :'x y' isn't a name: the colon stands alone
		{"'x y'", String},
		{":", Plain}, // nor is :''
		{"''", String},
	})
}

// A setting that changes how psql splits text into strings turns coloring
// off, wherever it is mentioned.
func TestSQLSettingsThatChangeReadingAreNotColored(t *testing.T) {
	for _, src := range []string{
		"SET standard_conforming_strings = off;\nSELECT 'it\\'s'; DROP TABLE t; --'\n",
		"SET client_encoding TO 'SJIS';\n",
		"\\encoding SJIS\n",
		"SET NAMES 'SJIS';\n",
		"set /* hidden */ names 'SJIS';\n",
	} {
		if _, err := Highlight(SQL, src); !errors.Is(err, ErrSettings) {
			t.Errorf("%q: err = %v, want ErrSettings", src, err)
		}
	}
	// A column called names is not the setting.
	if _, err := Highlight(SQL, "SELECT names FROM t; UPDATE t SET x = 1;\n"); err != nil {
		t.Errorf("err = %v", err)
	}
}
