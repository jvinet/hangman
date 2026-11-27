package client

import (
	"bytes"
	"encoding/json"
	"flag"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jvinet/hangman/internal/protocol"
)

// commands is every client command, with its help and the method that
// declares its flags (nil for none).
var commands = []struct {
	run    func([]string, IO) int
	help   *helpText
	define func(*flag.FlagSet)
}{
	{Run, &runHelp, new(runOpts).define},
	{Wait, &waitHelp, new(waitOpts).define},
	{Cancel, &cancelHelp, nil},
	{Tools, &toolsHelp, new(toolsOpts).define},
	{Route, &routeHelp, new(routeOpts).define},
}

// TestHelpExplainsEveryFlag pins that each flag a command declares has an
// entry in its --help: a line that starts with the flag.
func TestHelpExplainsEveryFlag(t *testing.T) {
	for _, c := range commands {
		if c.define == nil {
			continue
		}
		fs := flag.NewFlagSet(c.help.command, flag.ContinueOnError)
		c.define(fs)
		fs.VisitAll(func(f *flag.Flag) {
			entry := regexp.MustCompile(`(?m)^  (-[a-z], )?--?` + regexp.QuoteMeta(f.Name) + `\b`)
			if !entry.MatchString(c.help.body) {
				t.Errorf("hangman %s --help has no entry for -%s", c.help.command, f.Name)
			}
		})
	}
}

func TestHelpFitsEightyColumns(t *testing.T) {
	for _, c := range commands {
		for i, line := range strings.Split(c.help.synopsis+"\n"+c.help.body, "\n") {
			if len(line) > 80 {
				t.Errorf("hangman %s --help, line %d is %d columns: %s", c.help.command, i+1, len(line), line)
			}
		}
	}
}

// countingBroker points the client at a broker that only counts the
// requests it gets.
func countingBroker(t *testing.T) *atomic.Int32 {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "no request should get here", http.StatusTeapot)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HANGMAN_URL", srv.URL)
	return &calls
}

// TestHelpSucceedsWithoutTheBroker pins that -h and --help print the whole
// help on stdout and exit 0 before anything reaches the broker. hangman
// cancel --help used to ask the broker to cancel a request named --help.
func TestHelpSucceedsWithoutTheBroker(t *testing.T) {
	calls := countingBroker(t)
	for _, c := range commands {
		for _, flagName := range []string{"-h", "--help"} {
			var stdout, stderr bytes.Buffer
			code := c.run([]string{flagName}, IO{Stdout: &stdout, Stderr: &stderr})
			if code != 0 || stderr.Len() != 0 {
				t.Errorf("hangman %s %s: exit %d, stderr %q", c.help.command, flagName, code, stderr.String())
			}
			if stdout.String() != c.help.synopsis+"\n"+c.help.body {
				t.Errorf("hangman %s %s: stdout is not the help:\n%s", c.help.command, flagName, stdout.String())
			}
		}
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("asking for help reached the broker %d times", n)
	}
}

// TestUsageErrorPrintsTheSynopsis pins that a bad flag or a missing ID
// prints the synopsis, and where the help is, on stderr and exits 64.
func TestUsageErrorPrintsTheSynopsis(t *testing.T) {
	calls := countingBroker(t)
	for _, c := range commands {
		cases := [][]string{{"--no-such-flag"}}
		if c.help.command == "wait" || c.help.command == "cancel" {
			cases = append(cases, nil, []string{"one-id", "two-ids"})
		}
		for _, args := range cases {
			var stdout, stderr bytes.Buffer
			code := c.run(args, IO{Stdout: &stdout, Stderr: &stderr})
			want := c.help.synopsis + "Run hangman " + c.help.command + " --help for details.\n"
			if code != ExitUsage || stdout.Len() != 0 || !strings.HasSuffix(stderr.String(), want) {
				t.Errorf("hangman %s %q: exit %d, stdout %q, stderr %q",
					c.help.command, args, code, stdout.String(), stderr.String())
			}
		}
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("a usage error reached the broker %d times", n)
	}
}

// TestRunPassesHelpToTheCommand pins that a --help after the command is the
// command's own argument. The interspersed parsing that wait and tools use
// would take it as a request for hangman's help instead.
func TestRunPassesHelpToTheCommand(t *testing.T) {
	got := make(chan protocol.Request, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req protocol.Request
		_ = json.NewDecoder(r.Body).Decode(&req)
		select { // never block the client: a second call would hang Close
		case got <- req:
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(protocol.Response{ID: req.ID, Status: protocol.StatusDenied, Reason: "test"})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HANGMAN_URL", srv.URL)
	var stdout, stderr bytes.Buffer
	code := Run([]string{"-d", "d", "--", "ls", "--help"}, IO{Stdout: &stdout, Stderr: &stderr})
	if code != ExitDenied || stdout.Len() != 0 {
		t.Fatalf("exit %d, %d bytes on stdout, stderr %q", code, stdout.Len(), stderr.String())
	}
	if req := <-got; !slices.Equal(req.Argv, []string{"ls", "--help"}) {
		t.Fatalf("argv %q, want [ls --help]", req.Argv)
	}
}
