package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/jvinet/hangman/internal/analyze"
	"github.com/jvinet/hangman/internal/broker"
	"github.com/jvinet/hangman/internal/highlight"
	"github.com/jvinet/hangman/internal/protocol"
)

// maxOutputLines bounds how much output the review shows.
const maxOutputLines = 2000

func (a *App) bodyAnalysis(b *body, v *broker.View) {
	an := v.Analysis
	if len(an.Flags) > 0 {
		b.section("FLAGS")
		for _, f := range an.Flags {
			where := ""
			if f.Line > 0 {
				where = fmt.Sprintf("line %d: ", f.Line)
			}
			b.item(indent(2), toneWarn.of("⚑"), toneValue.lines(where+f.Detail))
		}
	}
	b.section("WHAT HANGMAN EXTRACTED", toneMuted.of("advisory: eval and variables can hide a call"))
	built := a.engine.Manifest().Built
	label := "CALLS"
	names := an.Calls
	if v.Kind == protocol.KindPython {
		label, names = "IMPORTS", an.Imports
	}
	items := make([][]piece, 0, len(names))
	for _, n := range names {
		item := []piece{toneValue.of(n)}
		top := n
		if v.Kind == protocol.KindPython {
			top = analyze.TopModule(n)
		}
		if missing(v, top, built) {
			item = append(item, toneBad.of(" (not installed)"))
		}
		items = append(items, item)
	}
	if v.Kind == protocol.KindPython && len(an.Calls) > 0 {
		b.kv("COMMANDS", list(an.Calls)...)
	}
	b.kv(label, join(items)...)
	b.kv("PROFILES", list(an.Profiles)...)
	b.kv("CONTEXTS", list(an.Contexts)...)
	// A variable is an assignment, often long, with commas and spaces of
	// its own: each one gets a row, and a bullet.
	if len(an.Variables) == 0 {
		b.kv("VARIABLES", list(nil)...)
	}
	vars := make([][]piece, len(an.Variables))
	for i, assign := range an.Variables {
		vars[i] = []piece{toneValue.of(assign)}
	}
	b.kvItems("VARIABLES", vars)
}

// list is items in the value tone, joined by commas, or "none found".
func list(items []string) []piece {
	parts := make([][]piece, len(items))
	for i, it := range items {
		parts[i] = []piece{toneValue.of(it)}
	}
	return join(parts)
}

// join joins items with muted commas, or says "none found".
func join(items [][]piece) []piece {
	if len(items) == 0 {
		return []piece{toneMuted.of("none found")}
	}
	var out []piece
	for i, it := range items {
		if i > 0 {
			out = append(out, toneMuted.of(", "))
		}
		out = append(out, it...)
	}
	return out
}

// bodyPayload draws the command, or the script, and the aux files. The open
// item keeps what it drew for its width, since a payload never changes.
func (a *App) bodyPayload(b *body, v *broker.View) {
	it := a.item
	open := it != nil && it.id == v.ID
	if open && it.payload != nil && it.payload.width == b.width {
		b.addBody(it.payload)
		return
	}
	p := &body{st: b.st, width: b.width, spinRow: -1}
	a.drawPayload(p, v)
	if open {
		it.payload = p
	}
	b.addBody(p)
}

func (a *App) drawPayload(b *body, v *broker.View) {
	switch v.Kind {
	case protocol.KindExec:
		b.section("COMMAND", toneMuted.of("argv, run with no shell"))
		// An argument is the payload: it wraps by the cell, as a script's
		// lines do, not at spaces like the prose around it.
		for i, arg := range v.Argv {
			b.wrapped(fmt.Sprintf("[%d] %s", i, arg), a.st.normal, "  ", wrapRuns)
		}
	default:
		n := strings.Count(strings.TrimSuffix(v.Script, "\n"), "\n") + 1
		b.section("SCRIPT", toneMuted.of(fmt.Sprintf("%s, %d lines, exactly as it will run", v.Kind, n)))
		b.script(v.Script, highlight.ForKind(v.Kind))
	}
	for _, f := range v.AuxFiles {
		n := strings.Count(strings.TrimSuffix(f.Body, "\n"), "\n") + 1
		b.blank()
		b.startPart()
		b.para(indent(0), toneAccent.of("AUX FILE "), toneValue.of(f.Name),
			toneMuted.of(fmt.Sprintf(" — %d lines, %d bytes", n, len(f.Body))))
		b.script(f.Body, highlight.ForFile(f.Name, f.Body))
	}
}

func (a *App) bodyOutcome(b *body, v *broker.View) {
	o := v.Outcome
	if o == nil {
		return
	}
	b.section("OUTCOME")
	var parts []string
	switch {
	case o.Retcode != nil:
		parts = append(parts, fmt.Sprintf("exit %d", *o.Retcode))
	case o.Signal != "":
		parts = append(parts, "ended by "+o.Signal)
	default:
		// hangman stopped the command at its timeout or on a kill, or never
		// started it, so it left no exit status. The reason says which; it
		// sits at the top too, but this is the row read for the exit code.
		if v.Reason != "" {
			parts = append(parts, v.Reason)
		}
		parts = append(parts, "no exit code")
	}
	if !v.StartedAt.IsZero() && !v.FinishedAt.IsZero() {
		parts = append(parts, "ran "+v.FinishedAt.Sub(v.StartedAt).Round(10*time.Millisecond).String())
	}
	if o.Truncated {
		parts = append(parts, "output truncated at the cap")
	}
	b.para(indent(2), toneValue.of(strings.Join(parts, " · ")))
	for _, r := range o.Redactions {
		b.item(indent(2), toneWarn.of("⚑"),
			toneWarn.of(fmt.Sprintf("redacted %d match(es) of %s in %s", r.Count, r.Rule, r.Stream)))
	}
	for _, s := range []struct{ name, text string }{{"STDOUT", o.Stdout}, {"STDERR", o.Stderr}} {
		if s.text == "" {
			continue
		}
		b.section(s.name, toneMuted.of("as returned to "), toneValue.of(v.Host))
		b.code(s.text, maxOutputLines)
	}
}
