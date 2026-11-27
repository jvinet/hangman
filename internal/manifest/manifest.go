// Package manifest builds the tool manifest that `hangman tools` shows: what
// a request will find in vm-ops. It is measured where requests run, by the
// helper, as the ops account, in the same kind of unit a request gets. It
// goes to vm-dev without review, so it holds only names, versions, paths and
// the operator's notes.
package manifest

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jvinet/hangman/internal/config"
	"github.com/jvinet/hangman/internal/protocol"
	"github.com/jvinet/hangman/internal/sandbox"
)

// Manifest is what GET /v1/tools returns.
type Manifest struct {
	BuiltAt        time.Time       `json:"built_at"`
	Kinds          map[string]Kind `json:"kinds"`
	Path           string          `json:"path"`
	Notes          string          `json:"notes,omitempty"`
	Tools          []Tool          `json:"tools"`
	PythonPackages []PythonPackage `json:"python_packages"`
	Programs       []string        `json:"programs"`
	Limits         Limits          `json:"limits"`
}

// Kind is one request kind the broker accepts.
type Kind struct {
	Interpreter string   `json:"interpreter,omitempty"`
	Version     string   `json:"version,omitempty"`
	Args        []string `json:"args,omitempty"`
}

// Tool is a program the operator features.
type Tool struct {
	Name    string `json:"name"`
	Path    string `json:"path,omitempty"`
	Version string `json:"version,omitempty"`
	Note    string `json:"note,omitempty"`
	Missing bool   `json:"missing,omitempty"`
}

// PythonPackage is one installed distribution.
type PythonPackage struct {
	Name    string   `json:"name"`
	Version string   `json:"version"`
	Modules []string `json:"modules,omitempty"`
}

// Limits are the request limits from the config.
type Limits struct {
	TimeoutSecDefault int `json:"timeout_sec_default"`
	TimeoutSecMax     int `json:"timeout_sec_max"`
	OutputBytes       int `json:"output_bytes"`
}

// Built is a manifest plus what only the operator and the broker use.
type Built struct {
	programs map[string]bool
	modules  map[string]bool
	Issues   []string
	Manifest Manifest
}

// HasProgram reports whether a bare program name is on the request PATH.
func (b *Built) HasProgram(name string) bool { return b.programs[name] }

// HasModule reports whether a top-level python module is importable: the
// standard library, or an installed package.
func (b *Built) HasModule(top string) bool { return b.modules[top] }

// Prober runs a probe job; the sandbox runner is one.
type Prober interface {
	Probe(ctx context.Context, job *sandbox.ProbeJob) (sandbox.ProbeResult, error)
}

// Spec is what Build needs from the config.
type Spec struct {
	Notes        string
	Bash         []string
	Python       []string
	Featured     []config.Feature
	Sandbox      sandbox.Sandbox
	Limits       Limits
	ProbeTimeout time.Duration
}

// pyListing prints the interpreter's version, its standard library and its
// installed packages, with the modules each provides.
const pyListing = `
import importlib.metadata as m, json, sys
mods = {}
for mod, dists in m.packages_distributions().items():
    for d in dists:
        mods.setdefault(d.lower(), set()).add(mod)
pkgs, seen = [], set()
for d in m.distributions():
    name = d.metadata["Name"]
    if not name or name.lower() in seen:
        continue
    seen.add(name.lower())
    pkgs.append({"name": name, "version": d.version, "modules": sorted(mods.get(name.lower(), ()))})
pkgs.sort(key=lambda p: p["name"].lower())
print(json.dumps({"version": sys.version.split()[0], "stdlib": sorted(sys.stdlib_module_names), "packages": pkgs}))
`

type pyInfo struct {
	Version  string          `json:"version"`
	Stdlib   []string        `json:"stdlib"`
	Packages []PythonPackage `json:"packages"`
}

// Build probes vm-ops and assembles a manifest.
func Build(ctx context.Context, p Prober, spec *Spec) (*Built, error) {
	job := &sandbox.ProbeJob{Sandbox: spec.Sandbox, TimeoutSec: int(spec.ProbeTimeout.Seconds())}
	for _, f := range spec.Featured {
		job.Lookup = append(job.Lookup, f.Name)
		job.Commands = append(job.Commands, f.Version)
	}
	bashAt, pyAt := -1, -1
	if len(spec.Bash) > 0 {
		bashAt = len(job.Commands)
		job.Commands = append(job.Commands, append(append([]string{}, spec.Bash...), "--version"))
	}
	if len(spec.Python) > 0 {
		pyAt = len(job.Commands)
		job.Commands = append(job.Commands, append(append([]string{}, spec.Python...), "-c", pyListing))
	}
	res, err := p.Probe(ctx, job)
	if err != nil {
		return nil, err
	}
	if len(res.Results) != len(job.Commands) {
		return nil, fmt.Errorf("the probe returned %d results for %d commands", len(res.Results), len(job.Commands))
	}
	b := &Built{programs: map[string]bool{}, modules: map[string]bool{}}
	b.Manifest = Manifest{
		BuiltAt:  time.Now().UTC().Truncate(time.Second),
		Kinds:    map[string]Kind{protocol.KindExec: {}},
		Path:     spec.Sandbox.Path,
		Notes:    spec.Notes,
		Programs: res.Programs,
		Limits:   spec.Limits,
	}
	for _, name := range res.Programs {
		b.programs[name] = true
	}
	b.addTools(spec.Featured, &res)
	if bashAt >= 0 {
		b.addBash(spec.Bash, &res.Results[bashAt])
	}
	if pyAt >= 0 {
		b.addPython(spec.Python, &res.Results[pyAt])
	}
	return b, nil
}

func (b *Built) addTools(featured []config.Feature, res *sandbox.ProbeResult) {
	for i, f := range featured {
		t := Tool{Name: f.Name, Note: f.Note, Path: res.Paths[f.Name]}
		if t.Path == "" {
			t.Missing = true
			b.Issues = append(b.Issues, fmt.Sprintf("%s is not on PATH", f.Name))
			b.Manifest.Tools = append(b.Manifest.Tools, t)
			continue
		}
		v, issue := version(&res.Results[i])
		t.Version = v
		if issue != "" {
			b.Issues = append(b.Issues, fmt.Sprintf("%s: version probe %s", f.Name, issue))
		}
		b.Manifest.Tools = append(b.Manifest.Tools, t)
	}
}

func (b *Built) addBash(argv []string, r *sandbox.RunResult) {
	v, issue := version(r)
	if issue != "" {
		b.Issues = append(b.Issues, "bash: version probe "+issue)
	}
	b.Manifest.Kinds[protocol.KindBash] = Kind{Interpreter: argv[0], Args: argv[1:], Version: v}
}

func (b *Built) addPython(argv []string, r *sandbox.RunResult) {
	k := Kind{Interpreter: argv[0], Args: argv[1:]}
	var info pyInfo
	_, issue := version(r)
	if issue == "" {
		if err := json.Unmarshal(r.Stdout, &info); err != nil {
			issue = "printed something unreadable: " + err.Error()
		}
	}
	if issue != "" {
		b.Issues = append(b.Issues, "python: package listing "+issue)
	} else {
		k.Version = "Python " + info.Version
		b.Manifest.PythonPackages = info.Packages
		for _, m := range info.Stdlib {
			b.modules[m] = true
		}
		for _, p := range info.Packages {
			for _, m := range p.Modules {
				b.modules[m] = true
			}
		}
	}
	b.Manifest.Kinds[protocol.KindPython] = k
}

// version returns the first line a probe printed, or why it failed.
func version(r *sandbox.RunResult) (string, string) {
	switch {
	case r.Outcome == sandbox.OutcomeError:
		return "", "failed: " + r.Error
	case r.Outcome == sandbox.OutcomeTimeout:
		return "", "timed out"
	case r.Outcome != sandbox.OutcomeExited:
		return "", "ended with " + r.Outcome + " " + r.Signal
	case r.ExitCode != 0:
		return "", fmt.Sprintf("exited %d: %s", r.ExitCode, firstLine(string(r.Stderr)))
	}
	out := firstLine(string(r.Stdout))
	if out == "" {
		out = firstLine(string(r.Stderr))
	}
	return out, ""
}

func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			if len(line) > 200 {
				line = line[:200]
			}
			return line
		}
	}
	return ""
}

// ProgramSet returns the manifest's programs as a set, for a client.
func (m *Manifest) ProgramSet() map[string]bool {
	set := make(map[string]bool, len(m.Programs))
	for _, p := range m.Programs {
		set[p] = true
	}
	return set
}

// sortedKinds lists kinds in a fixed order.
func (m *Manifest) sortedKinds() []string {
	order := map[string]int{protocol.KindExec: 0, protocol.KindBash: 1, protocol.KindPython: 2}
	kinds := make([]string, 0, len(m.Kinds))
	for k := range m.Kinds {
		kinds = append(kinds, k)
	}
	sort.Slice(kinds, func(i, j int) bool { return order[kinds[i]] < order[kinds[j]] })
	return kinds
}
