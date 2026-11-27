// Package config loads the broker's configuration (`hangman serve`) from a
// TOML file. Every setting has a default except where the operator must
// decide: the listen address and the allowlist.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/jvinet/hangman/internal/notify"
)

// DefaultPath is used when `hangman serve` is given no --config.
func DefaultPath() string {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		dir = filepath.Join(homeDir(), ".config")
	}
	return filepath.Join(dir, "hangman", "serve.toml")
}

// Duration is a time.Duration written as "15m" in the file.
type Duration struct{ time.Duration }

// UnmarshalText parses a Go duration string.
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

// Config is the whole file.
type Config struct {
	Listen    string    `toml:"listen"`
	Audit     Audit     `toml:"audit"`
	Allow     []Allow   `toml:"allow"`
	Execution Execution `toml:"execution"`
	Vetting   Vetting   `toml:"vetting"`
	Tools     Tools     `toml:"tools"`
	Notify    Notify    `toml:"notify"`
	Requests  Requests  `toml:"requests"`
}

// Vetting backends.
const (
	VetOpenAI = "openai"
	VetClaude = "claude"
)

// Response formats an OpenAI-compatible endpoint is asked for.
const (
	FormatJSONSchema = "json_schema"
	FormatJSONObject = "json_object"
	FormatNone       = "none"
)

// Vetting configures the AI vetter: a model that reads each request before
// the operator decides on it, and warns. It never approves. An empty
// backend turns it off.
type Vetting struct {
	Backend       string       `toml:"backend"`
	Notes         string       `toml:"notes"`
	Claude        ClaudeVetter `toml:"claude"`
	OpenAI        OpenAIVetter `toml:"openai"`
	Timeout       Duration     `toml:"timeout"`
	MaxInputBytes int          `toml:"max_input_bytes"`
	MaxRunning    int          `toml:"max_running"`
}

// OpenAIVetter is an OpenAI-compatible chat completions endpoint.
type OpenAIVetter struct {
	URL            string `toml:"url"`
	Model          string `toml:"model"`
	APIKeyFile     string `toml:"api_key_file"`
	ResponseFormat string `toml:"response_format"`
	MaxTokens      int    `toml:"max_tokens"`
}

// ClaudeVetter is Claude Code in print mode (claude -p), run as an account
// of its own.
type ClaudeVetter struct {
	Program string `toml:"program"`
	RunAs   string `toml:"run_as"`
	Model   string `toml:"model"`
	Effort  string `toml:"effort"`
}

// Notify says how the console tells the operator a request is waiting.
type Notify struct {
	Method     string   `toml:"method"`
	Expire     Expiry   `toml:"expire"`
	Remind     Duration `toml:"remind"`
	TmuxLayers int      `toml:"tmux_layers"`
	Bell       bool     `toml:"bell"`
	tmuxAuto   bool     // the file doesn't set tmux_layers
}

// Layers is how many tmux servers to wrap a notification for: tmux_layers,
// or, when the file doesn't set it, the number hangman detected.
func (n *Notify) Layers(detected int) int {
	if n.tmuxAuto {
		return detected
	}
	return n.TmuxLayers
}

// Expiry is notify.expire: "default", "never" or a duration.
type Expiry struct {
	Duration time.Duration
	Never    bool
}

// UnmarshalText parses an expiry.
func (e *Expiry) UnmarshalText(b []byte) error {
	switch s := string(b); s {
	case "", "default":
		*e = Expiry{}
	case "never":
		*e = Expiry{Never: true}
	default:
		d, err := time.ParseDuration(s)
		if err != nil || d <= 0 {
			return fmt.Errorf(`want "default", "never" or a duration such as "30s", not %q`, s)
		}
		*e = Expiry{Duration: d}
	}
	return nil
}

// Set reports whether the expiry is anything but the desktop's default.
func (e Expiry) Set() bool { return e.Never || e.Duration > 0 }

// Allow maps one allowlisted tailnet IP to the host name the TUI shows.
type Allow struct {
	IP   string `toml:"ip"`
	Host string `toml:"host"`
}

// Requests holds the limits on requests.
type Requests struct {
	PendingTTL     Duration `toml:"pending_ttl"`
	TimeoutDefault Duration `toml:"timeout_default"`
	TimeoutMax     Duration `toml:"timeout_max"`
	MaxBodyBytes   int      `toml:"max_body_bytes"`
	MaxRunning     int      `toml:"max_running"`
}

// Execution says how approved commands run.
type Execution struct {
	Env           map[string]string `toml:"env"`
	RunAs         string            `toml:"run_as"`
	HelperBinary  string            `toml:"helper_binary"`
	Sudo          string            `toml:"sudo"`
	Path          string            `toml:"path"`
	WorkDir       string            `toml:"work_dir"`
	Bash          []string          `toml:"bash"`
	Python        []string          `toml:"python"`
	WritablePaths []string          `toml:"writable_paths"`
	OutputCap     int               `toml:"output_cap"`
}

// Audit configures the audit log.
type Audit struct {
	DB              string `toml:"db"`
	OutputRetention string `toml:"output_retention"`
	RetentionCap    int    `toml:"retention_cap"`
}

// Retention settings.
const (
	RetainFull   = "full"
	RetainCapped = "capped"
	RetainNone   = "none"
)

// Tools configures the tool manifest.
type Tools struct {
	Notes        string    `toml:"notes"`
	Featured     []Feature `toml:"featured"`
	ProbeTimeout Duration  `toml:"probe_timeout"`
}

// Feature is a tool the manifest lists with its version and a note.
type Feature struct {
	Name    string   `toml:"name"`
	Note    string   `toml:"note"`
	Version []string `toml:"version"`
}

// Load reads, defaults and validates a config file.
func Load(path string) (*Config, error) {
	var c Config
	md, err := toml.DecodeFile(path, &c)
	if err != nil {
		return nil, err
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		return nil, fmt.Errorf("unknown setting %q", undecoded[0].String())
	}
	c.setDefaults(md)
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) setDefaults(md toml.MetaData) {
	r := &c.Requests
	setDur(&r.PendingTTL, 15*time.Minute)
	setDur(&r.TimeoutDefault, 5*time.Minute)
	setDur(&r.TimeoutMax, time.Hour)
	setInt(&r.MaxBodyBytes, 1<<20)
	setInt(&r.MaxRunning, 4)
	e := &c.Execution
	if !md.IsDefined("execution", "run_as") {
		e.RunAs = "ops"
	}
	if e.HelperBinary == "" && e.RunAs != "" {
		e.HelperBinary = "/usr/local/bin/hangman"
	}
	setStr(&e.Sudo, "sudo")
	setStr(&e.Path, "/usr/local/sbin:/usr/local/bin:/usr/bin")
	if !md.IsDefined("execution", "bash") {
		e.Bash = []string{"/usr/bin/bash"}
	}
	if !md.IsDefined("execution", "python") {
		e.Python = []string{"/usr/bin/python3"}
	}
	setInt(&e.OutputCap, 1<<20)
	e.WorkDir = expandHome(e.WorkDir)
	a := &c.Audit
	if a.DB == "" {
		a.DB = filepath.Join(stateDir(), "audit.db")
	}
	a.DB = expandHome(a.DB)
	setStr(&a.OutputRetention, RetainFull)
	setInt(&a.RetentionCap, 64<<10)
	setDur(&c.Tools.ProbeTimeout, 10*time.Second)
	for i := range c.Tools.Featured {
		f := &c.Tools.Featured[i]
		if len(f.Version) == 0 {
			f.Version = []string{f.Name, "--version"}
		}
	}
	n := &c.Notify
	setStr(&n.Method, string(notify.OSC777))
	if !md.IsDefined("notify", "bell") {
		n.Bell = true
	}
	n.tmuxAuto = !md.IsDefined("notify", "tmux_layers")
	v := &c.Vetting
	setDur(&v.Timeout, 3*time.Minute)
	setInt(&v.MaxInputBytes, 128<<10)
	setInt(&v.MaxRunning, 2)
	setStr(&v.OpenAI.ResponseFormat, FormatJSONObject)
	v.OpenAI.APIKeyFile = expandHome(v.OpenAI.APIKeyFile)
	if !md.IsDefined("vetting", "claude", "run_as") {
		v.Claude.RunAs = "hangman-vetter"
	}
}

func (c *Config) validate() error {
	checks := []func() error{
		c.validateNetwork, c.validateRequests, c.validateExecution, c.validateAudit, c.validateTools, c.validateNotify,
		c.validateVetting,
	}
	for _, check := range checks {
		if err := check(); err != nil {
			return err
		}
	}
	return nil
}

func (c *Config) validateNetwork() error {
	host, _, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || ip.IsUnspecified() {
		return errors.New(
			"listen must name one address, such as this machine's tailnet IP: on any other interface a source IP proves nothing",
		)
	}
	if len(c.Allow) == 0 {
		return errors.New("allow: list at least one tailnet IP")
	}
	for _, a := range c.Allow {
		if _, err := netip.ParseAddr(a.IP); err != nil {
			return fmt.Errorf("allow: %q is not an IP address", a.IP)
		}
		if strings.TrimSpace(a.Host) == "" {
			return fmt.Errorf("allow: %s needs a host name", a.IP)
		}
	}
	return nil
}

func (c *Config) validateRequests() error {
	r := c.Requests
	switch {
	case r.TimeoutDefault.Duration > r.TimeoutMax.Duration:
		return errors.New("requests: timeout_default is above timeout_max")
	case r.PendingTTL.Duration <= 0 || r.TimeoutDefault.Duration <= 0:
		return errors.New("requests: durations must be positive")
	case r.MaxBodyBytes <= 0 || r.MaxBodyBytes > 64<<20:
		return errors.New("requests: max_body_bytes must be between 1 and 64 MiB")
	case r.MaxRunning <= 0:
		return errors.New("requests: max_running must be positive")
	}
	return nil
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (c *Config) validateExecution() error {
	e := c.Execution
	if u, err := user.Current(); err == nil && e.RunAs != "" && e.RunAs == u.Username {
		return fmt.Errorf(
			"execution.run_as is %q, the account that runs hangman: an approved command could then rewrite hangman's config and audit log",
			e.RunAs,
		)
	}
	if err := e.validatePaths(); err != nil {
		return err
	}
	for name, argv := range map[string][]string{"bash": e.Bash, "python": e.Python} {
		if len(argv) > 0 && !filepath.IsAbs(argv[0]) {
			return fmt.Errorf("execution.%s: the interpreter must be an absolute path", name)
		}
	}
	for k := range e.Env {
		if !envName.MatchString(k) || k == "PATH" || k == "TMPDIR" {
			return fmt.Errorf("execution.env: %q is not a variable hangman lets you set", k)
		}
	}
	if e.OutputCap <= 0 || e.OutputCap > 64<<20 {
		return errors.New("execution.output_cap must be between 1 and 64 MiB")
	}
	return nil
}

func (e *Execution) validatePaths() error {
	for _, dir := range filepath.SplitList(e.Path) {
		if err := plainAbs("execution.path", dir); err != nil {
			return err
		}
	}
	for _, p := range e.WritablePaths {
		if err := plainAbs("execution.writable_paths", p); err != nil {
			return err
		}
	}
	if e.WorkDir != "" {
		return plainAbs("execution.work_dir", e.WorkDir)
	}
	return nil
}

// plainAbs requires an absolute path with no whitespace: systemd reads
// ReadWritePaths= as a space-separated list.
func plainAbs(setting, p string) error {
	if !filepath.IsAbs(p) || strings.ContainsAny(p, " \t\n\"'\\") {
		return fmt.Errorf("%s: %q must be an absolute path with no spaces or quotes", setting, p)
	}
	return nil
}

func (c *Config) validateAudit() error {
	switch c.Audit.OutputRetention {
	case RetainFull, RetainCapped, RetainNone:
		return nil
	}
	return fmt.Errorf("audit.output_retention must be full, capped or none, not %q", c.Audit.OutputRetention)
}

func (c *Config) validateTools() error {
	seen := map[string]bool{}
	for _, f := range c.Tools.Featured {
		if f.Name == "" || strings.Contains(f.Name, "/") {
			return fmt.Errorf("tools.featured: %q must be a bare program name", f.Name)
		}
		if seen[f.Name] {
			return fmt.Errorf("tools.featured: %q appears twice", f.Name)
		}
		seen[f.Name] = true
	}
	return nil
}

func (c *Config) validateNotify() error {
	n := &c.Notify
	switch r := n.Remind.Duration; {
	case !slices.Contains(notify.Methods, notify.Method(n.Method)):
		return fmt.Errorf("notify.method must be osc777, osc9, osc99 or none, not %q", n.Method)
	case n.Expire.Set() && n.Method != string(notify.OSC99):
		return errors.New(`notify.expire works only with method = "osc99": with OSC 777 and OSC 9, ` +
			"the desktop decides how long a notification stays")
	case r < 0 || (r > 0 && r < notify.MinRemind):
		return fmt.Errorf("notify.remind must be 0s (never) or at least %s", notify.MinRemind)
	case n.TmuxLayers < 0 || n.TmuxLayers > 4:
		return errors.New("notify.tmux_layers must be between 0 and 4")
	}
	return nil
}

// efforts are the levels claude --effort takes, and "" for its default.
var efforts = []string{"", "low", "medium", "high", "xhigh", "max"}

func (c *Config) validateVetting() error {
	v := &c.Vetting
	switch {
	case v.Backend == "":
		return nil
	case v.Backend != VetOpenAI && v.Backend != VetClaude:
		return fmt.Errorf(`vetting.backend must be "openai" or "claude", or unset to turn vetting off, not %q`, v.Backend)
	case v.Timeout.Duration <= 0:
		return errors.New("vetting.timeout must be positive")
	case v.MaxInputBytes < 1<<10 || v.MaxInputBytes > 16<<20:
		return errors.New("vetting.max_input_bytes must be between 1 KiB and 16 MiB")
	case v.MaxRunning <= 0:
		return errors.New("vetting.max_running must be positive")
	}
	if v.Backend == VetOpenAI {
		return v.OpenAI.validate()
	}
	return c.validateClaudeVetter()
}

func (o *OpenAIVetter) validate() error {
	u, err := url.Parse(o.URL)
	switch {
	case o.URL == "" || err != nil || u.Host == "":
		return errors.New("vetting.openai.url must be the endpoint's whole URL, " +
			"such as https://opencode.ai/inference/openai/v1/chat/completions")
	case u.Scheme != "https" && (u.Scheme != "http" || !loopback(u.Hostname())):
		return errors.New("vetting.openai.url must use https; http is allowed only to a loopback address")
	case strings.TrimSpace(o.Model) == "":
		return errors.New("vetting.openai.model is required: the model's id, as the endpoint lists it")
	case o.APIKeyFile == "":
		return errors.New("vetting.openai.api_key_file is required: the file that holds the endpoint's API key")
	case !slices.Contains([]string{FormatJSONSchema, FormatJSONObject, FormatNone}, o.ResponseFormat):
		return fmt.Errorf("vetting.openai.response_format must be json_schema, json_object or none, not %q",
			o.ResponseFormat)
	case o.MaxTokens < 0:
		return errors.New("vetting.openai.max_tokens must not be negative")
	}
	return nil
}

func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

// validateClaudeVetter checks the account Claude Code runs as. It reads
// attacker-written text, so it runs as an account of its own: one that
// can't write hangman's files, use hangman's sudo rule, or reach the cloud
// credentials. An empty run_as runs it as hangman's own account, for
// testing only.
func (c *Config) validateClaudeVetter() error {
	cl := &c.Vetting.Claude
	if !filepath.IsAbs(cl.Program) {
		return errors.New("vetting.claude.program must be the absolute path of the claude binary: " +
			"the sudoers rule names it")
	}
	if !slices.Contains(efforts, cl.Effort) {
		return fmt.Errorf("vetting.claude.effort must be low, medium, high, xhigh or max, not %q", cl.Effort)
	}
	switch u, err := user.Current(); {
	case cl.RunAs == "":
		return nil
	case err == nil && cl.RunAs == u.Username:
		return fmt.Errorf("vetting.claude.run_as is %q, the account that runs hangman: Claude Code reads "+
			"attacker-written text, so it runs as an account that can't touch hangman's files or its sudo rule",
			cl.RunAs)
	case cl.RunAs == "root":
		return errors.New("vetting.claude.run_as must not be root")
	case cl.RunAs == c.Execution.RunAs:
		return fmt.Errorf("vetting.claude.run_as is %q, the account approved commands run as, "+
			"which holds the cloud credentials", cl.RunAs)
	}
	return nil
}

// HostFor returns the host name for an allowlisted IP, or "" when the IP is
// not allowed.
func (c *Config) HostFor(ip netip.Addr) string {
	for _, a := range c.Allow {
		if allowed, err := netip.ParseAddr(a.IP); err == nil && allowed == ip.Unmap() {
			return a.Host
		}
	}
	return ""
}

func stateDir() string {
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "hangman")
	}
	return filepath.Join(homeDir(), ".local", "state", "hangman")
}

func expandHome(p string) string {
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		return filepath.Join(homeDir(), rest)
	}
	return p
}

// homeDir is $HOME. Without one, paths under it come out relative, and the
// audit log then lands in the working directory, so say so loudly.
func homeDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "hangman: no home directory:", err)
		return "."
	}
	return home
}

func setDur(d *Duration, def time.Duration) {
	if d.Duration == 0 {
		d.Duration = def
	}
}

func setInt(v *int, def int) {
	if *v == 0 {
		*v = def
	}
}

func setStr(v *string, def string) {
	if *v == "" {
		*v = def
	}
}
