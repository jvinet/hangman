package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// ShimMain runs inside the unit: `hangman shim STATUS PROGRAM ARGV0 [ARG]...`.
// It starts the program with the given argv, waits for it, and writes how it
// ended to STATUS. systemd-run cannot report that: a command killed by
// SIGTERM looks like success to it, and one killed by SIGKILL looks like
// `exit 255`.
func ShimMain(args []string) int {
	if len(args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: hangman shim STATUS PROGRAM ARGV0 [ARG]...")
		return 2
	}
	statusPath, program, argv := args[0], args[1], args[2:]
	// Catch, don't ignore: an ignored signal stays ignored in the child. The
	// child gets systemd's SIGTERM directly, since it signals the whole unit.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	cmd := &exec.Cmd{
		Path:   program,
		Args:   argv,
		Stdin:  os.Stdin,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
	}
	st := shimStatus{}
	if err := cmd.Start(); err != nil {
		st.ExitCode = 126
		if errors.Is(err, fs.ErrNotExist) {
			st.ExitCode = 127
		}
		st.Error = err.Error()
		fmt.Fprintf(os.Stderr, "hangman: %s: %v\n", argv[0], err)
		return writeStatus(statusPath, &st)
	}
	if err := cmd.Wait(); err != nil && cmd.ProcessState == nil {
		st.ExitCode, st.Error = 126, err.Error()
		return writeStatus(statusPath, &st)
	}
	ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
	switch {
	case ok && ws.Signaled():
		st.Signal = unix.SignalName(ws.Signal())
		st.ExitCode = 128 + int(ws.Signal())
	default:
		st.ExitCode = cmd.ProcessState.ExitCode()
	}
	return writeStatus(statusPath, &st)
}

func writeStatus(path string, st *shimStatus) int {
	st.FinishedAt = time.Now().UnixNano()
	b, err := json.Marshal(st)
	if err == nil {
		tmp := path + ".tmp"
		// The helper chose this path, inside the request directory.
		if err = os.WriteFile(tmp, b, 0o600); err == nil { //nolint:gosec // see above
			err = os.Rename(tmp, path) //nolint:gosec // see above
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "hangman shim: writing the exit status:", err)
	}
	return st.ExitCode
}
