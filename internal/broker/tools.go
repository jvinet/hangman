package broker

import (
	"context"
	"time"

	"github.com/jvinet/hangman/internal/manifest"
)

// manifestTimeout bounds one manifest build.
const manifestTimeout = 3 * time.Minute

// ManifestState is what the TUI shows about the tool manifest.
type ManifestState struct {
	Built    *manifest.Built
	Err      string
	Building bool
}

// Manifest returns the current tool manifest and whether a build is running.
func (e *Engine) Manifest() ManifestState {
	e.mu.Lock()
	defer e.mu.Unlock()
	return ManifestState{Built: e.manifest, Err: e.manifestErr, Building: e.building}
}

// RebuildManifest probes vm-ops in the background. It does nothing while a
// build is already running.
func (e *Engine) RebuildManifest() {
	e.mu.Lock()
	if e.building {
		e.mu.Unlock()
		return
	}
	e.building = true
	e.notify()
	e.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), manifestTimeout)
		defer cancel()
		b, err := manifest.Build(ctx, e.exec, e.manifestSpec())
		e.mu.Lock()
		defer e.mu.Unlock()
		e.building = false
		if err != nil {
			e.manifestErr = err.Error()
		} else {
			e.manifest, e.manifestErr = b, ""
		}
		e.notify()
	}()
}

func (e *Engine) manifestSpec() *manifest.Spec {
	ex := e.cfg.Execution
	return &manifest.Spec{
		Sandbox:  e.sandbox(),
		Notes:    e.cfg.Tools.Notes,
		Bash:     ex.Bash,
		Python:   ex.Python,
		Featured: e.cfg.Tools.Featured,
		Limits: manifest.Limits{
			TimeoutSecDefault: int(e.cfg.Requests.TimeoutDefault.Seconds()),
			TimeoutSecMax:     int(e.cfg.Requests.TimeoutMax.Seconds()),
			OutputBytes:       ex.OutputCap,
		},
		ProbeTimeout: e.cfg.Tools.ProbeTimeout.Duration,
	}
}
