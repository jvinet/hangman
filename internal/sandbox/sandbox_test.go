package sandbox

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jvinet/hangman/internal/protocol"
)

// The test binary stands in for the hangman binary: the runner starts it as
// the helper, and the helper starts it as the shim inside each unit.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "helper":
			os.Exit(HelperMain(os.Stdin, os.Stdout))
		case "shim":
			os.Exit(ShimMain(os.Args[2:]))
		}
	}
	os.Exit(m.Run())
}

const testPath = "/usr/local/sbin:/usr/local/bin:/usr/bin"

// needSystemd skips unless the systemd tests were asked for: they start
// real transient units in the caller's user manager.
func needSystemd(t *testing.T) {
	t.Helper()
	if os.Getenv("HANGMAN_SYSTEMD_TESTS") != "1" {
		t.Skip("set HANGMAN_SYSTEMD_TESTS=1 to run units in your systemd user manager")
	}
}

func testRunner(t *testing.T) *Runner {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return &Runner{Binary: self}
}

func testSandbox(t *testing.T) Sandbox {
	t.Helper()
	return Sandbox{Path: testPath, WorkDir: t.TempDir(), OutputCap: 64 << 10, Env: map[string]string{"HANGMAN_TEST": "1"}}
}

func run(ctx context.Context, t *testing.T, job *RunJob) RunResult {
	t.Helper()
	if job.ID == "" {
		job.ID = protocol.NewID()
	}
	if job.TimeoutSec == 0 {
		job.TimeoutSec = 30
	}
	res, err := testRunner(t).Run(ctx, job)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestRunExitStatus(t *testing.T) {
	needSystemd(t)
	cases := []struct {
		name, script, outcome, signal string
		code                          int
	}{
		{"exit 0", "echo hi", OutcomeExited, "", 0},
		{"exit 3", "echo oops >&2; exit 3", OutcomeExited, "", 3},
		// systemd-run alone reports both of these as exit 0 and 255.
		{"SIGTERM", "kill -TERM $$", OutcomeSignaled, "SIGTERM", 0},
		{"SIGKILL", "kill -KILL $$", OutcomeSignaled, "SIGKILL", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := run(context.Background(), t, &RunJob{
				Sandbox: testSandbox(t), Kind: protocol.KindBash, Script: tc.script,
				Interpreter: []string{"/usr/bin/bash"},
			})
			if res.Outcome != tc.outcome || res.Signal != tc.signal || (tc.signal == "" && res.ExitCode != tc.code) {
				t.Fatalf("got %+v", res)
			}
		})
	}
}

func TestRunArgumentsAreLiteral(t *testing.T) {
	needSystemd(t)
	args := []string{"$HOME", "${HOME}", "$$", "%h", "%%", "a%b"}
	res := run(context.Background(), t, &RunJob{
		Sandbox: testSandbox(t), Kind: protocol.KindExec,
		Argv: append([]string{"printf", "[%s]"}, args...),
	})
	want := "[$HOME][${HOME}][$$][%h][%%][a%b]"
	if res.Outcome != OutcomeExited || string(res.Stdout) != want {
		t.Fatalf("stdout %q, want %q (%+v)", res.Stdout, want, res)
	}
}

func TestRunSandbox(t *testing.T) {
	needSystemd(t)
	home, _ := os.UserHomeDir()
	script := `set -u
echo "cwd=$(basename "$PWD") tmp=${TMPDIR##*/} test=$HANGMAN_TEST path=$PATH"
cat input.txt
touch here && echo cwd-writable
touch "$HOME/hangman-test-$$" 2>/dev/null && echo HOME-WRITABLE || echo home-read-only
mktemp >/dev/null && echo tmp-writable
`
	res := run(context.Background(), t, &RunJob{
		Sandbox: testSandbox(t), Kind: protocol.KindBash, Script: script,
		Interpreter: []string{"/usr/bin/bash"},
		AuxFiles:    []protocol.AuxFile{{Name: "input.txt", Body: "aux-ok\n"}},
	})
	out := string(res.Stdout)
	for _, want := range []string{"cwd=work tmp=tmp test=1 path=" + testPath, "aux-ok", "cwd-writable", "home-read-only", "tmp-writable"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s\nstderr: %s", want, out, res.Stderr)
		}
	}
	_ = os.Remove(home + "/hangman-test-*")
}

// TestRunCannotReachUserManager pins that a command can't ask its account's
// user manager for a unit of its own. The manager starts whatever unit its
// account asks for, with none of this unit's limits, so a command that
// reached it could write outside the sandbox and keep running after its
// request ended. Before RestrictAddressFamilies=~AF_UNIX (systemd 262,
// vm-dev, 2026-11-23), the bus and private attempts below both did that.
//
// Each attempt asks for a unit that writes a marker file outside the request
// directory. The same script, run outside a unit, is the control: every
// attempt must work there, or a pass could mean a broken attempt rather than
// a blocked one.
func TestRunCannotReachUserManager(t *testing.T) {
	needSystemd(t)
	rt := os.Getenv("XDG_RUNTIME_DIR")
	if rt == "" {
		rt = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	dir := t.TempDir()
	attempts := []struct{ name, env, flags string }{
		// The user bus, where any client looks for it.
		{"bus", "DBUS_SESSION_BUS_ADDRESS=unix:path=" + rt + "/bus", "--wait"},
		// The manager's private socket, which systemd-run tries first when it
		// isn't asked to wait. The bus address is broken, so that only the
		// private socket can work. Type=oneshot makes the start wait for touch.
		{"private", "XDG_RUNTIME_DIR=" + rt + " DBUS_SESSION_BUS_ADDRESS=unix:path=/dev/null", "-p Type=oneshot"},
		// The user bus through the root of a process outside the unit, the
		// way around a block by path such as InaccessiblePaths=. ProtectHome=
		// alone already makes that root Permission denied (measured); this
		// keeps it so.
		{"proc-root", fmt.Sprintf("DBUS_SESSION_BUS_ADDRESS=unix:path=/proc/%d/root%s/bus", os.Getpid(), rt), "--wait"},
	}
	var script strings.Builder
	script.WriteString("echo attempting\n")
	for _, a := range attempts {
		fmt.Fprintf(&script, "%s systemd-run --user --collect --quiet %s -- /usr/bin/touch '%s' 2>&1\n",
			a.env, a.flags, filepath.Join(dir, a.name))
	}

	control, _ := exec.Command("/usr/bin/bash", "-c", script.String()).CombinedOutput()
	for _, a := range attempts {
		if err := os.Remove(filepath.Join(dir, a.name)); err != nil {
			t.Fatalf("control: outside a unit, %s started no unit, so a pass would prove nothing:\n%s", a.name, control)
		}
	}

	res := run(context.Background(), t, &RunJob{
		Sandbox: testSandbox(t), Kind: protocol.KindBash, Script: script.String(),
		Interpreter: []string{"/usr/bin/bash"},
	})
	if res.Outcome != OutcomeExited || !strings.Contains(string(res.Stdout), "attempting") {
		t.Fatalf("the script didn't run: outcome %s, error %q, stderr %s", res.Outcome, res.Error, res.Stderr)
	}
	for _, a := range attempts {
		if _, err := os.Stat(filepath.Join(dir, a.name)); err == nil {
			t.Errorf("%s: a command started a unit outside the sandbox:\n%s", a.name, res.Stdout)
		}
	}
}

func TestRunTimeoutAndKill(t *testing.T) {
	needSystemd(t)
	res := run(context.Background(), t, &RunJob{
		Sandbox: testSandbox(t), Kind: protocol.KindExec, Argv: []string{"sleep", "60"}, TimeoutSec: 1,
	})
	if res.Outcome != OutcomeTimeout {
		t.Fatalf("got %+v, want a timeout", res)
	}
	ctx, cancel := context.WithCancel(context.Background())
	id := protocol.NewID()
	go func() {
		waitActive(t, "hangman-"+id)
		cancel()
	}()
	res = run(ctx, t, &RunJob{Sandbox: testSandbox(t), ID: id, Kind: protocol.KindExec, Argv: []string{"sleep", "60"}})
	if res.Outcome != OutcomeKilled {
		t.Fatalf("got %+v, want killed", res)
	}
}

// waitActive waits until the unit is running: a state, not an interval.
func waitActive(t *testing.T, unit string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		out, _ := exec.Command("systemctl", "--user", "is-active", unit).Output()
		if strings.TrimSpace(string(out)) == "active" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("unit %s never became active", unit)
}

func TestRunNotFoundAndCap(t *testing.T) {
	needSystemd(t)
	res := run(context.Background(), t, &RunJob{
		Sandbox: testSandbox(t), Kind: protocol.KindExec, Argv: []string{"no-such-program-hangman"},
	})
	if res.Outcome != OutcomeExited || res.ExitCode != 127 || !bytes.Contains(res.Stderr, []byte("not found")) {
		t.Fatalf("got %+v", res)
	}
	sb := testSandbox(t)
	sb.OutputCap = 1000
	res = run(context.Background(), t, &RunJob{
		Sandbox: sb, Kind: protocol.KindBash, Interpreter: []string{"/usr/bin/bash"},
		Script: "head -c 200000 /dev/zero | tr '\\0' x",
	})
	if !res.StdoutTruncated || len(res.Stdout) != 1000 || res.ExitCode != 0 {
		t.Fatalf("truncated=%v len=%d %+v", res.StdoutTruncated, len(res.Stdout), res.Outcome)
	}
}

func TestProbe(t *testing.T) {
	needSystemd(t)
	res, err := testRunner(t).Probe(context.Background(), &ProbeJob{
		Sandbox: testSandbox(t), Lookup: []string{"bash", "no-such-program-hangman"},
		Commands: [][]string{{"bash", "--version"}}, TimeoutSec: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Paths["bash"] == "" || res.Paths["no-such-program-hangman"] != "" {
		t.Errorf("paths = %v", res.Paths)
	}
	if len(res.Programs) < 10 {
		t.Errorf("only %d programs", len(res.Programs))
	}
	if len(res.Results) != 1 || !bytes.Contains(res.Results[0].Stdout, []byte("GNU bash")) {
		t.Errorf("results = %+v", res.Results)
	}
}
