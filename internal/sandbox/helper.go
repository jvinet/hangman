package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/jvinet/hangman/internal/protocol"
)

// maxJobBytes bounds what the helper reads from the broker.
const maxJobBytes = 64 << 20

// probeOutputCap bounds a probe command's output.
const probeOutputCap = 1 << 20

// HelperMain runs one job read from stdin and writes its result to stdout.
// It runs as the ops account, started by the broker through sudo. SIGTERM,
// SIGINT or SIGHUP (which sudo relays from the broker) stops the running
// command, which is then reported as killed.
func HelperMain(stdin io.Reader, stdout io.Writer) int {
	var job Job
	dec := json.NewDecoder(io.LimitReader(stdin, maxJobBytes))
	if err := dec.Decode(&job); err != nil {
		fmt.Fprintln(os.Stderr, "hangman helper: reading the job:", err)
		return 2
	}
	setUserBusEnv()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer stop()
	var result any
	switch {
	case job.Op == OpRun && job.Run != nil:
		result = runJob(ctx, job.Run)
	case job.Op == OpProbe && job.Probe != nil:
		result = probeJob(ctx, job.Probe)
	case job.Op == OpReap && job.Reap != nil:
		result = reap(job.Reap)
	default:
		fmt.Fprintf(os.Stderr, "hangman helper: unknown job %q\n", job.Op)
		return 2
	}
	if err := json.NewEncoder(stdout).Encode(result); err != nil {
		fmt.Fprintln(os.Stderr, "hangman helper: writing the result:", err)
		return 1
	}
	return 0
}

// setUserBusEnv points systemd-run and systemctl at this account's user
// manager. sudo resets the environment, so these are not inherited.
func setUserBusEnv() {
	rt := os.Getenv("XDG_RUNTIME_DIR")
	if rt == "" {
		rt = fmt.Sprintf("/run/user/%d", os.Getuid())
		setenv("XDG_RUNTIME_DIR", rt)
	}
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+filepath.Join(rt, "bus"))
	}
}

func setenv(k, v string) {
	if err := os.Setenv(k, v); err != nil {
		fmt.Fprintln(os.Stderr, "hangman helper: setting", k+":", err)
	}
}

// workBase is where request directories are made.
func workBase(s *Sandbox) (string, error) {
	if s.WorkDir != "" {
		return s.WorkDir, nil
	}
	u, err := user.Current()
	if err != nil {
		return "", err
	}
	return filepath.Join(u.HomeDir, ".local", "state", "hangman", "requests"), nil
}

// newRequestDir makes <base>/<name>/{work,tmp}, readable only by this account.
func newRequestDir(s *Sandbox, name string) (reqDir string, err error) {
	base, err := workBase(s)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", err
	}
	reqDir = filepath.Join(base, name)
	if err := os.Mkdir(reqDir, 0o700); err != nil {
		return "", err
	}
	for _, sub := range []string{"work", "tmp"} {
		if err := os.Mkdir(filepath.Join(reqDir, sub), 0o700); err != nil {
			return reqDir, err
		}
	}
	return reqDir, nil
}

func runJob(ctx context.Context, j *RunJob) RunResult {
	if !protocol.ValidID(j.ID) {
		return errorResult("the job's id is not a request id")
	}
	if err := protocol.ValidateAuxFiles(j.AuxFiles); err != nil {
		return errorResult(err.Error())
	}
	reqDir, err := newRequestDir(&j.Sandbox, j.ID)
	if reqDir != "" {
		defer removeAll(reqDir)
	}
	if err != nil {
		return errorResult("making the request directory: " + err.Error())
	}
	cwd := filepath.Join(reqDir, "work")
	program, argv, res := prepare(j, cwd)
	if res != nil {
		return *res
	}
	return runUnit(ctx, &unitSpec{
		sandbox: j.Sandbox,
		unit:    "hangman-" + j.ID,
		reqDir:  reqDir,
		cwd:     cwd,
		program: program,
		argv:    argv,
		timeout: time.Duration(j.TimeoutSec) * time.Second,
	})
}

// prepare writes the script and aux files, and resolves the program. A
// program that isn't found ends the request the way a shell would, with 127.
func prepare(j *RunJob, cwd string) (string, []string, *RunResult) {
	for _, f := range j.AuxFiles {
		if err := os.WriteFile(filepath.Join(cwd, f.Name), []byte(f.Body), 0o600); err != nil {
			r := errorResult("writing aux file: " + err.Error())
			return "", nil, &r
		}
	}
	switch j.Kind {
	case protocol.KindExec:
		return resolveProgram(j.Argv, j.Sandbox.Path, cwd)
	case protocol.KindBash, protocol.KindPython:
		name := protocol.ScriptNameBash
		if j.Kind == protocol.KindPython {
			name = protocol.ScriptNamePython
		}
		if err := os.WriteFile(filepath.Join(cwd, name), []byte(j.Script), 0o600); err != nil {
			r := errorResult("writing the script: " + err.Error())
			return "", nil, &r
		}
		if len(j.Interpreter) == 0 || !filepath.IsAbs(j.Interpreter[0]) {
			r := errorResult("no interpreter is configured for " + j.Kind)
			return "", nil, &r
		}
		argv := append(append([]string{}, j.Interpreter...), name)
		return j.Interpreter[0], argv, nil
	}
	r := errorResult("unknown kind " + j.Kind)
	return "", nil, &r
}

func resolveProgram(argv []string, pathList, cwd string) (string, []string, *RunResult) {
	name := argv[0]
	switch {
	case filepath.IsAbs(name):
		return name, argv, nil
	case strings.Contains(name, "/"):
		return filepath.Join(cwd, name), argv, nil
	}
	if p, ok := lookPath(name, pathList); ok {
		return p, argv, nil
	}
	r := RunResult{
		Outcome:  OutcomeExited,
		ExitCode: 127,
		Stderr:   []byte(fmt.Sprintf("hangman: %s: not found on PATH (%s)\n", name, pathList)),
	}
	return "", nil, &r
}

func probeJob(ctx context.Context, j *ProbeJob) ProbeResult {
	res := ProbeResult{Programs: listPrograms(j.Sandbox.Path), Paths: map[string]string{}}
	for _, name := range j.Lookup {
		if p, ok := lookPath(name, j.Sandbox.Path); ok {
			res.Paths[name] = p
		}
	}
	sb := j.Sandbox
	sb.OutputCap = probeOutputCap
	for _, argv := range j.Commands {
		res.Results = append(res.Results, probeOne(ctx, &sb, argv, j.TimeoutSec))
	}
	return res
}

func probeOne(ctx context.Context, sb *Sandbox, argv []string, timeoutSec int) RunResult {
	if len(argv) == 0 {
		return errorResult("empty probe command")
	}
	name := "probe-" + randomHex(8)
	reqDir, err := newRequestDir(sb, name)
	if reqDir != "" {
		defer removeAll(reqDir)
	}
	if err != nil {
		return errorResult("making the probe directory: " + err.Error())
	}
	cwd := filepath.Join(reqDir, "work")
	program, args, res := resolveProgram(argv, sb.Path, cwd)
	if res != nil {
		return *res
	}
	return runUnit(ctx, &unitSpec{
		sandbox: *sb,
		unit:    "hangman-" + name,
		reqDir:  reqDir,
		cwd:     cwd,
		program: program,
		argv:    args,
		timeout: time.Duration(timeoutSec) * time.Second,
	})
}

// reap stops units and removes request directories left by a broker that
// stopped while commands were running.
func reap(sb *Sandbox) ReapResult {
	var res ReapResult
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "systemctl", "--user", "list-units", "--all",
		"--plain", "--no-legend", "--type=service", "hangman-*").Output()
	if err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 0 || !strings.HasPrefix(fields[0], "hangman-") {
				continue
			}
			systemctl(ctx, "stop", fields[0])
			res.Units = append(res.Units, fields[0])
		}
		systemctl(ctx, "reset-failed", "hangman-*")
	}
	base, err := workBase(sb)
	if err != nil {
		return res
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		return res
	}
	for _, e := range entries {
		removeAll(filepath.Join(base, e.Name()))
		res.Dirs++
	}
	return res
}

// systemctl runs a best-effort `systemctl --user` command.
func systemctl(ctx context.Context, args ...string) {
	cmd := exec.CommandContext(ctx, "systemctl", append([]string{"--user"}, args...)...)
	_ = cmd.Run() //nolint:errcheck // best effort
}

// removeAll deletes a request directory, including directories the command
// made unwritable. It is best effort: RemoveAll reports what is left.
func removeAll(dir string) {
	walkErr := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700) //nolint:gosec,errcheck // our own directory, made deletable
		}
		return nil
	})
	if err := os.RemoveAll(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintln(os.Stderr, "hangman helper: removing", dir+":", errors.Join(err, walkErr))
	}
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) //nolint:errcheck // crypto/rand never fails on Linux
	return hex.EncodeToString(b)
}
