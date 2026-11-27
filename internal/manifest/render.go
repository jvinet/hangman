package manifest

import (
	"fmt"
	"strings"
	"time"

	"github.com/jvinet/hangman/internal/protocol"
)

// Text renders the manifest the way `hangman tools` prints it.
func (m *Manifest) Text() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Tool manifest, built %s\n", m.BuiltAt.UTC().Format("2006-01-02 15:04 UTC"))
	m.writeKinds(&sb)
	m.writeTools(&sb)
	m.writePython(&sb)
	fmt.Fprintf(&sb, "\nPATH is %s, with %d programs.\n", m.Path, len(m.Programs))
	fmt.Fprintf(&sb, "Timeout: %s by default, %s at most. Output: capped at %s per stream.\n",
		FormatSeconds(m.Limits.TimeoutSecDefault), FormatSeconds(m.Limits.TimeoutSecMax), size(m.Limits.OutputBytes))
	sb.WriteString("A request runs in a new directory, with TMPDIR inside it. The rest of the file\n" +
		"system is read-only.\n")
	if strings.TrimSpace(m.Notes) != "" {
		sb.WriteString("\nNOTES\n")
		for _, line := range strings.Split(strings.TrimRight(m.Notes, "\n"), "\n") {
			sb.WriteString("  " + line + "\n")
		}
	}
	return sb.String()
}

func (m *Manifest) writeKinds(sb *strings.Builder) {
	sb.WriteString("\nKINDS\n")
	interpW := 0
	for _, k := range m.Kinds {
		interpW = max(interpW, len(strings.TrimSpace(k.Interpreter+" "+strings.Join(k.Args, " "))))
	}
	for _, name := range m.sortedKinds() {
		k := m.Kinds[name]
		if name == protocol.KindExec {
			fmt.Fprintf(sb, "  %-8s no shell\n", name)
			continue
		}
		interp := strings.TrimSpace(k.Interpreter + " " + strings.Join(k.Args, " "))
		fmt.Fprintf(sb, "  %-8s %-*s  %s\n", name, interpW, interp, orUnknown(k.Version))
	}
}

func (m *Manifest) writeTools(sb *strings.Builder) {
	if len(m.Tools) == 0 {
		return
	}
	sb.WriteString("\nTOOLS\n")
	w := 0
	for _, t := range m.Tools {
		w = max(w, len(t.Name))
	}
	for _, t := range m.Tools {
		v := orUnknown(t.Version)
		if t.Missing {
			v = "not on PATH"
		}
		fmt.Fprintf(sb, "  %-*s  %s\n", w, t.Name, v)
		if t.Note != "" {
			for _, line := range strings.Split(strings.TrimSpace(t.Note), "\n") {
				fmt.Fprintf(sb, "  %-*s  %s\n", w, "", line)
			}
		}
	}
}

func (m *Manifest) writePython(sb *strings.Builder) {
	if _, ok := m.Kinds[protocol.KindPython]; !ok {
		return
	}
	fmt.Fprintf(sb, "\nPYTHON PACKAGES (%d)\n", len(m.PythonPackages))
	items := make([]string, 0, len(m.PythonPackages))
	for _, p := range m.PythonPackages {
		item := p.Name + " " + p.Version
		if imports := differingModules(p); imports != "" {
			item += " (import " + imports + ")"
		}
		items = append(items, item)
	}
	sb.WriteString(wrapItems(items, 78, "  "))
}

// differingModules lists a package's modules when they aren't simply its
// own name, so `PyYAML` shows that it is imported as `yaml`.
func differingModules(p PythonPackage) string {
	var public []string
	for _, m := range p.Modules {
		if !strings.HasPrefix(m, "_") {
			public = append(public, m)
		}
	}
	norm := strings.ToLower(strings.NewReplacer("-", "_", ".", "_").Replace(p.Name))
	if len(public) == 0 || (len(public) == 1 && strings.EqualFold(public[0], norm)) {
		return ""
	}
	return strings.Join(public, ", ")
}

// Lookup answers `hangman tools NAME...`: one line per name, and whether
// every name is on PATH.
func (m *Manifest) Lookup(names []string) (string, bool) {
	featured := map[string]Tool{}
	for _, t := range m.Tools {
		featured[t.Name] = t
	}
	programs := m.ProgramSet()
	w := 0
	for _, n := range names {
		w = max(w, len(n))
	}
	var sb strings.Builder
	all := true
	for _, n := range names {
		status := "on PATH"
		switch t, ok := featured[n]; {
		case !programs[n]:
			status = "not on PATH"
			all = false
		case ok && t.Version != "":
			status = t.Version
		}
		fmt.Fprintf(&sb, "%-*s  %s\n", w, n, status)
	}
	return sb.String(), all
}

// wrapItems joins items with ", " into lines of at most width, never
// splitting an item.
func wrapItems(items []string, width int, indent string) string {
	if len(items) == 0 {
		return indent + "(none)\n"
	}
	var sb strings.Builder
	line := indent
	for i, item := range items {
		if i < len(items)-1 {
			item += ","
		}
		if len(line)+len(item) > width && strings.TrimSpace(line) != "" {
			sb.WriteString(strings.TrimRight(line, " ") + "\n")
			line = indent
		}
		line += item + " "
	}
	sb.WriteString(strings.TrimRight(line, " ") + "\n")
	return sb.String()
}

func orUnknown(s string) string {
	if s == "" {
		return "(version unknown)"
	}
	return s
}

// FormatSeconds writes n seconds the short way: 5m, 1h, 1m30s. The review
// writes a request's timeout with it, so the two read alike.
func FormatSeconds(n int) string {
	d := time.Duration(n) * time.Second
	switch {
	case n > 0 && n%3600 == 0:
		return fmt.Sprintf("%dh", n/3600)
	case n > 0 && n%60 == 0:
		return fmt.Sprintf("%dm", n/60)
	}
	return d.String()
}

func size(n int) string {
	switch {
	case n >= 1<<20 && n%(1<<20) == 0:
		return fmt.Sprintf("%d MiB", n>>20)
	case n >= 1<<10 && n%(1<<10) == 0:
		return fmt.Sprintf("%d KiB", n>>10)
	}
	return fmt.Sprintf("%d bytes", n)
}
