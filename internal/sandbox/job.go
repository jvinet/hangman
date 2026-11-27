// Package sandbox runs approved commands in vm-ops. The broker never runs a
// command itself: it hands a job to the helper (`hangman helper`), which runs
// as the ops account through sudo, and the helper runs each command as a
// transient systemd user unit with a read-only file system. Inside the unit,
// a small shim (`hangman shim`) records the command's real exit status,
// because systemd-run's own exit code loses it.
package sandbox

import "github.com/jvinet/hangman/internal/protocol"

// Job operations.
const (
	OpRun   = "run"
	OpProbe = "probe"
	OpReap  = "reap"
)

// Outcomes of one command.
const (
	OutcomeExited   = "exited"
	OutcomeSignaled = "signaled"
	OutcomeTimeout  = "timeout"
	OutcomeKilled   = "killed"
	OutcomeError    = "error"
)

// Sandbox is the unit configuration every command gets.
type Sandbox struct {
	Env           map[string]string `json:"env,omitempty"`
	Path          string            `json:"path"`
	WorkDir       string            `json:"work_dir,omitempty"`
	WritablePaths []string          `json:"writable_paths,omitempty"`
	OutputCap     int               `json:"output_cap"`
}

// Job is what the broker sends the helper on stdin.
type Job struct {
	Run   *RunJob   `json:"run,omitempty"`
	Probe *ProbeJob `json:"probe,omitempty"`
	Reap  *Sandbox  `json:"reap,omitempty"`
	Op    string    `json:"op"`
}

// RunJob runs one approved request.
type RunJob struct {
	ID          string             `json:"id"`
	Kind        string             `json:"kind"`
	Script      string             `json:"script,omitempty"`
	Argv        []string           `json:"argv,omitempty"`
	Interpreter []string           `json:"interpreter,omitempty"`
	AuxFiles    []protocol.AuxFile `json:"aux_files,omitempty"`
	Sandbox     Sandbox            `json:"sandbox"`
	TimeoutSec  int                `json:"timeout_sec"`
}

// RunResult is how one command ended, with its captured output.
type RunResult struct {
	Outcome         string `json:"outcome"`
	Signal          string `json:"signal,omitempty"`
	Error           string `json:"error,omitempty"`
	Program         string `json:"program,omitempty"`
	Stdout          []byte `json:"stdout,omitempty"`
	Stderr          []byte `json:"stderr,omitempty"`
	ExitCode        int    `json:"exit_code"`
	StdoutTruncated bool   `json:"stdout_truncated,omitempty"`
	StderrTruncated bool   `json:"stderr_truncated,omitempty"`
}

// ProbeJob measures the toolset for the tool manifest: it lists the programs
// on the sandbox's PATH, resolves the names in Lookup, and runs each command
// in its own unit, the way a request runs.
type ProbeJob struct {
	Lookup     []string   `json:"lookup,omitempty"`
	Commands   [][]string `json:"commands,omitempty"`
	Sandbox    Sandbox    `json:"sandbox"`
	TimeoutSec int        `json:"timeout_sec"`
}

// ProbeResult answers a ProbeJob. Results line up with Commands.
type ProbeResult struct {
	Paths    map[string]string `json:"paths,omitempty"`
	Programs []string          `json:"programs"`
	Results  []RunResult       `json:"results"`
}

// ReapResult reports what a reap stopped and removed.
type ReapResult struct {
	Units []string `json:"units,omitempty"`
	Dirs  int      `json:"dirs"`
}
