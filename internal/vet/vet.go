// Package vet is hangman's AI vetter. A model reads each request before the
// operator decides on it, in two passes. The read pass gets the payload but
// not the agent's description, and says what the payload does. The compare
// pass gets the description and that account, never the payload, lists
// where they disagree, and says whether it found a reason to deny the
// request. The description is the attacker's framing, so it stays out of
// the reading of the code.
//
// The report goes to the operator's screen and the audit log, never back to
// the agent, and it only warns: it may recommend denying a request, never
// approving one, it carries no risk score, and nothing approves on it. The
// model reads attacker-written text, so it is a prompt-injection target
// too, and a hijacked vetter can at worst stay quiet. It gets no tools,
// comments are removed before it reads the payload, its answers must match
// hangman's schema, and the TUI escapes everything it says, as it does the
// request.
package vet

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jvinet/hangman/internal/protocol"
)

// PromptVersion names the prompts and schemas in the audit log. Change it
// whenever either changes, so that vets stay comparable.
const PromptVersion = "2026-11-27.1"

// The two passes.
const (
	PassRead    = "read"
	PassCompare = "compare"
)

// Call is one request to a model: its instructions, the data, and the JSON
// Schema its answer must match.
type Call struct {
	Pass   string
	System string
	User   string
	Schema json.RawMessage
}

// Answer is a model's reply to a call. SafetyStops counts the times the
// provider's safety filter stopped the model while it answered: an answer
// made through them can be incomplete, or a placeholder.
type Answer struct {
	Text         string // the JSON it returned, not yet validated
	Model        string // the models that answered, as the backend reports them, joined by ", "
	InputTokens  int
	OutputTokens int
	SafetyStops  int
}

// Backend sends a call to a model. It must give the model no tools.
type Backend interface {
	Name() string  // the backend: openai or claude
	Model() string // the model asked for; "" for the backend's default
	Complete(ctx context.Context, c *Call) (*Answer, error)
}

// State is where a vet is.
type State string

// States. Queued and Running are the only ones that change again.
const (
	Queued  State = "queued"
	Running State = "running"
	Done    State = "done"    // the read pass reported; the compare pass may have failed
	Failed  State = "failed"  // the read pass failed: there is no account
	NotRun  State = "not-run" // never sent: too large, or the request ended first
)

// Final reports whether the state can no longer change.
func (s State) Final() bool { return s != Queued && s != Running }

// Account is the read pass's report: what the payload does, made without
// the description.
type Account struct {
	Summary  string    `json:"summary"`
	Effects  []Effect  `json:"effects"`
	Decoded  []Finding `json:"decoded"`
	Warnings []Finding `json:"warnings"`
}

// Effect is one action the payload takes outside its working directory.
type Effect struct {
	Action string `json:"action"`
	Target string `json:"target"`
	Where  string `json:"where"`
}

// Finding is a decoded value or a warning, and where in the payload it is.
type Finding struct {
	Where string `json:"where"`
	Text  string `json:"text"`
}

// Comparison is the compare pass's report.
type Comparison struct {
	// Deny is the pass's recommendation: true when it found a reason to
	// deny the request, which DenyReason gives. false means only that it
	// found none: it never recommends approving. nil in a report made
	// before hangman asked for one.
	Deny       *bool      `json:"deny,omitempty"`
	DenyReason string     `json:"deny_reason,omitempty"`
	Mismatches []Mismatch `json:"mismatches"`
}

// Denies reports whether the compare pass recommended denying the request.
func (c *Comparison) Denies() bool { return c != nil && c.Deny != nil && *c.Deny }

// Mismatch is one way the description and the account disagree.
type Mismatch struct {
	Claim  string `json:"description_says"`
	Actual string `json:"payload_does"`
}

// RawAnswer is what a pass returned, kept for the audit log.
type RawAnswer struct {
	Pass         string  `json:"pass"`
	Model        string  `json:"model,omitempty"`
	Text         string  `json:"text"`
	Seconds      float64 `json:"seconds"`
	InputTokens  int     `json:"input_tokens,omitempty"`
	OutputTokens int     `json:"output_tokens,omitempty"`
	SafetyStops  int     `json:"safety_stops,omitempty"`
}

// Result is a vet: its state and its report. Everything in it that came
// from the model is untrusted text, written about attacker-written input.
type Result struct {
	StartedAt    time.Time   `json:"started_at,omitzero"`
	FinishedAt   time.Time   `json:"finished_at,omitzero"`
	Account      *Account    `json:"account,omitempty"`
	Comparison   *Comparison `json:"comparison,omitempty"`
	State        State       `json:"state"`
	Backend      string      `json:"backend"`
	Model        string      `json:"model,omitempty"`
	Prompt       string      `json:"prompt_version,omitempty"`
	Error        string      `json:"error,omitempty"`
	CompareError string      `json:"compare_error,omitempty"`
	// CommentsKept names each part sent to the model with its comments,
	// and why hangman couldn't remove them.
	CommentsKept []string `json:"comments_kept,omitempty"`
	// Notices are hangman's own warnings about the vet, not the model's:
	// a safety stop, for one.
	Notices []string    `json:"notices,omitempty"`
	Answers []RawAnswer `json:"answers,omitempty"`
}

// Findings counts the warnings, the mismatches, a recommendation to deny
// and hangman's notices: what the list's AI column shows. A deny counts
// even when nothing else does, so the column is never empty beside one.
func (r *Result) Findings() int {
	n := len(r.Notices)
	if r.Account != nil {
		n += len(r.Account.Warnings)
	}
	if r.Comparison != nil {
		n += len(r.Comparison.Mismatches)
		if r.Comparison.Denies() {
			n++
		}
	}
	return n
}

// Answered names the models that answered, as the backends reported them.
func (r *Result) Answered() string {
	var names []string
	for _, a := range r.Answers {
		for _, name := range strings.Split(a.Model, ", ") {
			if name != "" && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	return strings.Join(names, ", ")
}

// maxRawAnswer bounds each answer kept for the audit log.
const maxRawAnswer = 64 << 10

// Vetter runs both passes on a request.
type Vetter struct {
	Backend Backend
	// Notes is what the operator tells the model about vm-ops
	// ([vetting] notes), and AgentNotes what it tells agents ([tools]
	// notes). Both are trusted: they come from the config.
	Notes         string
	AgentNotes    string
	MaxInputBytes int
	Timeout       time.Duration
}

// Env is how vm-ops will run a request, for the read pass.
type Env struct {
	Interpreter []string // for bash and python
	TimeoutSec  int
}

// Vet reads a request in two passes. A failure is a Result too, in state
// Failed or NotRun with its reason, so the operator sees that the vetter
// failed and never "nothing found".
func (v *Vetter) Vet(ctx context.Context, req *protocol.Request, env Env) *Result {
	res := &Result{
		State: Done, Backend: v.Backend.Name(), Model: v.Backend.Model(), Prompt: PromptVersion,
		StartedAt: time.Now(),
	}
	defer func() { res.FinishedAt = time.Now() }()
	user, kept := readUser(req, env, newTag(payloadStrings(req)...))
	res.CommentsKept = kept
	if len(user) > v.MaxInputBytes {
		res.State = NotRun
		res.Error = fmt.Sprintf("the payload is %s once comments are removed; the vetter takes at most %s "+
			"(vetting.max_input_bytes)", size(len(user)), size(v.MaxInputBytes))
		return res
	}
	ctx, cancel := context.WithTimeout(ctx, v.Timeout)
	defer cancel()
	ans, err := v.call(ctx, res, &Call{
		Pass: PassRead, System: readSystem(v.Notes, v.AgentNotes), User: user, Schema: accountSchema,
	})
	if err != nil {
		res.State, res.Error = Failed, "the read pass failed: "+v.reason(err)
		return res
	}
	acct, err := parseAccount(ans.Text)
	if err != nil {
		res.State, res.Error = Failed, "the read pass's answer doesn't match hangman's schema: "+err.Error()
		return res
	}
	res.Account = acct
	ans, err = v.call(ctx, res, &Call{
		Pass: PassCompare, System: compareSystem(), User: compareUser(req.Description, acct),
		Schema: comparisonSchema,
	})
	if err != nil {
		res.CompareError = "the compare pass failed: " + v.reason(err)
		return res
	}
	cmp, err := parseComparison(ans.Text)
	if err != nil {
		res.CompareError = "the compare pass's answer doesn't match hangman's schema: " + err.Error()
		return res
	}
	res.Comparison = cmp
	return res
}

// call runs one pass and keeps its answer for the record.
func (v *Vetter) call(ctx context.Context, res *Result, c *Call) (*Answer, error) {
	start := time.Now()
	ans, err := v.Backend.Complete(ctx, c)
	if err != nil {
		return nil, err
	}
	text := ans.Text
	if len(text) > maxRawAnswer {
		text = strings.ToValidUTF8(text[:maxRawAnswer], "") + "…"
	}
	res.Answers = append(res.Answers, RawAnswer{
		Pass: c.Pass, Model: ans.Model, Text: text, Seconds: time.Since(start).Seconds(),
		InputTokens: ans.InputTokens, OutputTokens: ans.OutputTokens, SafetyStops: ans.SafetyStops,
	})
	if ans.SafetyStops > 0 {
		res.Notices = append(res.Notices, safetyNotice(c.Pass, ans))
	}
	return ans, nil
}

// safetyNotice words a safety stop for the operator. Measured with Claude
// Code 2.1.331 on a payload that decoded a production delete and uploaded
// the SSO token: three runs each stopped twice and switched models; two
// answered in full, and one answered with a placeholder that read as
// "nothing found".
func safetyNotice(pass string, ans *Answer) string {
	what := "its account of the payload"
	if pass == PassCompare {
		what = "its list of disagreements, and whether it found a reason to deny,"
	}
	return fmt.Sprintf("The provider's safety filter stopped the model %d time(s) during the %s pass (models: %s), "+
		"so %s may be incomplete or a placeholder. A payload that trips a safety filter is suspect in itself.",
		ans.SafetyStops, pass, ans.Model, what)
}

// reason words a backend's error for the operator.
func (v *Vetter) reason(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Sprintf("no answer within %s (vetting.timeout)", v.Timeout)
	case errors.Is(err, context.Canceled):
		return "the broker stopped"
	}
	return err.Error()
}

// payloadStrings is everything in a request the agent wrote, which a tag
// must not appear in.
func payloadStrings(req *protocol.Request) []string {
	out := append([]string{req.Script, req.Description}, req.Argv...)
	for _, f := range req.AuxFiles {
		out = append(out, f.Name, f.Body)
	}
	return out
}

// newTag returns a random tag for the lines that open and close a section
// of agent-written text, one that appears in none of texts: the agent can't
// guess it, so it can't end a section early and write outside it.
func newTag(texts ...string) string {
	for {
		var b [8]byte
		if _, err := rand.Read(b[:]); err != nil {
			panic(fmt.Sprintf("crypto/rand: %v", err))
		}
		tag := hex.EncodeToString(b[:])
		clash := false
		for _, t := range texts {
			if strings.Contains(t, tag) {
				clash = true
				break
			}
		}
		if !clash {
			return tag
		}
	}
}

func size(n int) string {
	if n < 1<<20 {
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
}
