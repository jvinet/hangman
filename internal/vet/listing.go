package vet

import (
	"fmt"
	"strings"

	"github.com/jvinet/hangman/internal/highlight"
)

// listing is a script or aux file as the model reads it: numbered lines,
// without comments where hangman can find them.
type listing struct {
	text string // the numbered lines
	kept string // why the comments were kept; "" when they were removed
}

func (l listing) note() string {
	if l.kept == "" {
		return "comments removed"
	}
	return "comments kept: " + l.kept
}

// list removes src's comments and numbers its lines. Comments can't change
// what runs, so they are only an injection channel; strings and heredocs
// can still carry one. Which text is a comment is decided by the same
// lexers that color the review, which read each language by the rules of
// the program that runs it, so text that runs is never dropped. Where they
// can't read src faithfully, the comments are kept, and the reason goes to
// the model and the operator.
//
// A #! line is kept: it picks the interpreter when the file is run itself.
func list(lang highlight.Lang, src string) listing {
	spans, err := highlight.Highlight(lang, src)
	switch {
	case lang == highlight.None:
		return listing{text: number(src), kept: "hangman has no lexer for its language"}
	case err != nil:
		return listing{text: number(src), kept: err.Error()}
	}
	var b strings.Builder
	at := 0
	for _, s := range spans {
		switch {
		case s.Class != highlight.Comment, at == 0 && strings.HasPrefix(s.Text, "#!"):
			b.WriteString(s.Text)
		default:
			// A block comment can span lines: keep its line breaks, so
			// every line keeps its number.
			b.WriteString(strings.Repeat("\n", strings.Count(s.Text, "\n")))
		}
		at += len(s.Text)
	}
	return listing{text: number(b.String())}
}

// number writes each line after its number. Blank lines are left out:
// with comments removed, a missing number is a blank or comment-only line.
func number(text string) string {
	var b strings.Builder
	for i, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		line = strings.TrimRight(line, " \t")
		if line == "" {
			continue
		}
		fmt.Fprintf(&b, "%5d  %s\n", i+1, line)
	}
	return b.String()
}
