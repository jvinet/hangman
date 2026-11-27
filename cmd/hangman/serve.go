package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/jvinet/hangman/internal/analyze"
	"github.com/jvinet/hangman/internal/broker"
	"github.com/jvinet/hangman/internal/config"
	"github.com/jvinet/hangman/internal/notify"
	"github.com/jvinet/hangman/internal/sandbox"
	"github.com/jvinet/hangman/internal/scan"
	"github.com/jvinet/hangman/internal/store"
	"github.com/jvinet/hangman/internal/tui"
	"github.com/jvinet/hangman/internal/vet"
)

const serveSynopsis = "usage: hangman serve [--config FILE]\n"

// serveHelp is hangman serve --help. The default config path depends on
// the environment, so it is built when asked for.
func serveHelp() string {
	return serveSynopsis + `
Runs the broker and the operator's review console on this machine, as
the operator's own account, never root. Requests from agents wait in the
console until you approve or deny them; press ? there for its keys.

  --config FILE  The broker's settings. Default:
                 ` + config.DefaultPath() + `
                 deploy/serve.example.toml documents every setting.
`
}

// serve runs the broker and the operator's TUI in vm-ops.
func serve(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.Usage = func() {} // a bad flag gets the synopsis below, -h the help
	cfgPath := fs.String("config", config.DefaultPath(), "the broker's config file")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Print(serveHelp())
			return 0
		}
		fmt.Fprint(os.Stderr, serveSynopsis+"Run hangman serve --help for details.\n")
		return 64
	}
	if err := serveWith(*cfgPath); err != nil {
		fmt.Fprintln(os.Stderr, "hangman serve:", err)
		return 1
	}
	return 0
}

func serveWith(cfgPath string) error {
	if os.Geteuid() == 0 {
		return errors.New("run hangman as the operator's own account, not as root")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return fmt.Errorf("loading %s: %w", cfgPath, err)
	}
	unlock, err := lockInstance(cfg.Audit.DB + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	st, err := store.Open(cfg.Audit.DB)
	if err != nil {
		return fmt.Errorf("opening the audit log: %w", err)
	}
	defer func() { _ = st.Close() }() //nolint:errcheck // shutting down
	scanner, err := scan.New()
	if err != nil {
		return err
	}
	vetter, about, err := newVetter(cfg)
	if err != nil {
		return err
	}
	runner := &sandbox.Runner{RunAs: cfg.Execution.RunAs, Binary: cfg.Execution.HelperBinary, Sudo: cfg.Execution.Sudo}
	reapLeftovers(runner, cfg)
	eng, err := broker.New(broker.Options{
		Config: cfg, Store: st, Exec: runner, Redactor: scanner, Vetter: vetter,
		Analyzer: &analyze.Analyzer{Python: cfg.Execution.Python, Timeout: 5 * time.Second},
	})
	if err != nil {
		return err
	}
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", cfg.Listen, err)
	}
	// Nothing may write to the terminal under the TUI.
	log.SetOutput(io.Discard)
	srv := broker.NewServer(eng, cfg)
	go func() { _ = srv.Serve(ln) }() //nolint:errcheck // ends at Shutdown
	eng.RebuildManifest()
	err = runTUI(eng, cfg, runner, about)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// The engine first: expiring pending requests ends their clients'
	// long-polls, so the server's own shutdown doesn't wait on them.
	eng.Shutdown(ctx)
	_ = srv.Shutdown(ctx) //nolint:errcheck // best effort on the way out
	return err
}

// vetterAbout is what the TUI's header says about the AI vetter.
type vetterAbout struct {
	desc    string
	testing bool
}

// newVetter builds the AI vetter the config asks for, or nil when vetting
// is off. It reads the API key now, so a key other accounts can read stops
// the broker from starting.
func newVetter(cfg *config.Config) (*vet.Vetter, vetterAbout, error) {
	v := &cfg.Vetting
	var (
		backend vet.Backend
		about   vetterAbout
	)
	switch v.Backend {
	case "":
		return nil, about, nil
	case config.VetOpenAI:
		key, err := vet.LoadKey(v.OpenAI.APIKeyFile)
		if err != nil {
			return nil, about, fmt.Errorf("vetting.openai.api_key_file: %w", err)
		}
		backend = &vet.OpenAI{
			Client: &http.Client{}, URL: v.OpenAI.URL, ModelName: v.OpenAI.Model, Key: key,
			ResponseFormat: v.OpenAI.ResponseFormat, MaxTokens: v.OpenAI.MaxTokens,
		}
		host := v.OpenAI.URL
		if u, err := url.Parse(v.OpenAI.URL); err == nil {
			host = u.Host
		}
		about.desc = v.OpenAI.Model + " at " + host
	case config.VetClaude:
		c := &v.Claude
		if c.RunAs != "" {
			if _, err := user.Lookup(c.RunAs); err != nil {
				return nil, about, fmt.Errorf("vetting.claude.run_as: %w", err)
			}
		}
		backend = &vet.Claude{
			Program: c.Program, RunAs: c.RunAs, Sudo: cfg.Execution.Sudo, ModelName: c.Model, Effort: c.Effort,
		}
		about.desc = "claude"
		if c.Model != "" {
			about.desc += " (" + c.Model + ")"
		}
		if c.RunAs != "" {
			about.desc += " as " + c.RunAs
		} else {
			about.desc += " as this account"
		}
		about.testing = c.RunAs == ""
	}
	return &vet.Vetter{
		Backend: backend, Notes: v.Notes, AgentNotes: cfg.Tools.Notes, MaxInputBytes: v.MaxInputBytes,
		Timeout: v.Timeout.Duration,
	}, about, nil
}

func runTUI(eng *broker.Engine, cfg *config.Config, runner *sandbox.Runner, about vetterAbout) error {
	info := tui.Info{
		Listen:        cfg.Listen,
		RunAs:         runner.Describe(),
		Version:       version,
		Testing:       cfg.Execution.RunAs == "",
		Vetter:        about.desc,
		VetterTesting: about.testing,
	}
	n := &cfg.Notify
	opts := notify.Options{
		Method: notify.Method(n.Method), Bell: n.Bell, Remind: n.Remind.Duration,
		Expire: n.Expire.Duration, Persist: n.Expire.Never, TmuxLayers: n.Layers(notify.DetectLayers(os.Getenv)),
	}
	info.Notifier = notify.New(opts)
	// Only the innermost tmux can be asked about its passthrough.
	if info.Notifier != nil && opts.TmuxLayers > 0 && notify.InTmux() {
		info.TmuxPassthrough = notify.TmuxPassthrough
	}
	app := tui.New(eng, info)
	p := tea.NewProgram(app)
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	go func() {
		if _, ok := <-sigs; ok {
			p.Quit()
		}
	}()
	_, err := p.Run()
	return err
}

// reapLeftovers stops units and removes request directories that a broker
// which stopped mid-run left behind.
func reapLeftovers(runner *sandbox.Runner, cfg *config.Config) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	res, err := runner.Reap(ctx, &sandbox.Sandbox{WorkDir: cfg.Execution.WorkDir})
	switch {
	case err != nil:
		fmt.Fprintln(os.Stderr, "hangman serve: cleaning up after a previous run failed:", err)
	case len(res.Units) > 0:
		fmt.Fprintf(os.Stderr, "hangman serve: stopped %d unit(s) a previous run left: %v\n", len(res.Units), res.Units)
	}
}

// lockInstance makes sure one broker owns the audit log and the units.
func lockInstance(path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // next to the audit log
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { //nolint:gosec // fds fit in an int
		_ = f.Close() //nolint:errcheck // giving up anyway
		return nil, errors.New("another hangman serve is already running with this audit log")
	}
	return func() { _ = f.Close() }, nil //nolint:errcheck // releases the lock
}
