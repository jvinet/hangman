package manifest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jvinet/hangman/internal/config"
	"github.com/jvinet/hangman/internal/sandbox"
)

type fakeProber struct{ res sandbox.ProbeResult }

func (f fakeProber) Probe(context.Context, *sandbox.ProbeJob) (sandbox.ProbeResult, error) {
	return f.res, nil
}

func exited(stdout string) sandbox.RunResult {
	return sandbox.RunResult{Outcome: sandbox.OutcomeExited, Stdout: []byte(stdout)}
}

func TestBuildAndRender(t *testing.T) {
	py := `{"version": "3.14.8", "stdlib": ["json", "os"], "packages": [` +
		`{"name": "PyYAML", "version": "6.0.3", "modules": ["_yaml", "yaml"]},` +
		`{"name": "boto3", "version": "1.40.0", "modules": ["boto3"]}]}`
	p := fakeProber{res: sandbox.ProbeResult{
		Programs: []string{"bash", "kubectl", "python3"},
		Paths:    map[string]string{"kubectl": "/usr/bin/kubectl"},
		Results: []sandbox.RunResult{
			exited("Client Version: v1.37.2\nKustomize Version: v5.8.1\n"),
			{Outcome: sandbox.OutcomeExited, ExitCode: 127},
			exited("GNU bash, version 5.3.20(1)-release\n"),
			exited(py),
		},
	}}
	spec := &Spec{
		Sandbox: sandbox.Sandbox{Path: "/usr/bin"},
		Bash:    []string{"/usr/bin/bash"},
		Python:  []string{"/usr/bin/python3"},
		Featured: []config.Feature{
			{Name: "kubectl", Version: []string{"kubectl", "version", "--client"}, Note: "Pass --context."},
			{Name: "awslogs", Version: []string{"awslogs", "--version"}},
		},
		Limits: Limits{TimeoutSecDefault: 300, TimeoutSecMax: 3600, OutputBytes: 1 << 20},
		Notes:  "Use the -ro contexts.",
	}
	b, err := Build(context.Background(), p, spec)
	if err != nil {
		t.Fatal(err)
	}
	if !b.HasProgram("kubectl") || b.HasProgram("awslogs") || !b.HasModule("yaml") || !b.HasModule("json") ||
		b.HasModule("requests") {
		t.Fatalf("lookups wrong: %+v", b)
	}
	if len(b.Issues) != 1 || !strings.Contains(b.Issues[0], "awslogs is not on PATH") {
		t.Fatalf("issues = %v", b.Issues)
	}
	b.Manifest.BuiltAt = time.Date(2026, 11, 20, 14, 2, 0, 0, time.UTC)
	text := b.Manifest.Text()
	for _, want := range []string{
		"built 2026-11-20 14:02 UTC", "bash     /usr/bin/bash", "Python 3.14.8",
		"kubectl  Client Version: v1.37.2", "Pass --context.", "awslogs  not on PATH",
		"PyYAML 6.0.3 (import yaml), boto3 1.40.0", "with 3 programs", "5m by default, 1h at most",
		"1 MiB per stream", "Use the -ro contexts.",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("text lacks %q:\n%s", want, text)
		}
	}
	out, all := b.Manifest.Lookup([]string{"kubectl", "bash", "kcat"})
	if all || !strings.Contains(out, "kubectl  Client Version") || !strings.Contains(out, "bash     on PATH") ||
		!strings.Contains(out, "kcat     not on PATH") {
		t.Fatalf("lookup:\n%s", out)
	}
}
