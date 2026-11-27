package broker

import (
	"encoding/json"
	"time"

	"github.com/jvinet/hangman/internal/analyze"
	"github.com/jvinet/hangman/internal/protocol"
	"github.com/jvinet/hangman/internal/store"
	"github.com/jvinet/hangman/internal/vet"
)

// clientGrace is how long after its last poll a client still counts as
// waiting. The client polls back to back, so a longer gap means it left.
const clientGrace = 5 * time.Second

// request is the broker's state for one request. The fields above the
// blank line never change after submit; the rest are guarded by Engine.mu.
//
//nolint:govet // grouped by mutability, not packed
type request struct {
	receivedAt time.Time
	analysis   analyze.Analysis
	req        protocol.Request
	id         string
	code       string
	host       string
	remoteIP   string
	sha256     string
	raw        []byte
	// timeoutSec is how long the request may run once it starts, or 0 when
	// it came from an earlier broker and gave no timeout_sec of its own.
	timeoutSec int

	decidedAt  time.Time
	startedAt  time.Time
	finishedAt time.Time
	lastSeen   time.Time
	outcome    *Outcome
	vet        *vet.Result // nil when the request wasn't vetted
	changed    chan struct{}
	cancel     func()
	ttl        *time.Timer
	status     protocol.Status
	reason     string
	watchers   int
	approved   bool
	// approvedBeforeVet means the operator approved it before the AI
	// vetter reported.
	approvedBeforeVet bool
}

// Outcome is how an executed request ended, after output scanning.
type Outcome struct {
	Retcode    *int
	Signal     string
	Stdout     string
	Stderr     string
	Redactions []protocol.Redaction
	Truncated  bool
}

// View is a copy of a request for the TUI.
type View struct {
	ReceivedAt time.Time
	DecidedAt  time.Time
	StartedAt  time.Time
	FinishedAt time.Time
	Outcome    *Outcome
	Session    *protocol.Session
	// Vet is the AI vetter's state and report, or nil when the request
	// wasn't vetted. What the model wrote in it is untrusted text.
	Vet         *vet.Result
	Analysis    analyze.Analysis
	ID          string
	Code        string
	Host        string
	RemoteIP    string
	SHA256      string
	Kind        string
	Description string
	Script      string
	Reason      string
	Status      protocol.Status
	Argv        []string
	AuxFiles    []protocol.AuxFile
	// TimeoutSec is how long the request may run once it starts: its own
	// timeout_sec, or the broker's default. It is 0 when an earlier broker
	// took the request and it gave no timeout_sec: that broker's default
	// wasn't recorded.
	TimeoutSec    int
	ClientWaiting bool
	// TimeoutIsDefault means the request gave no timeout_sec of its own.
	TimeoutIsDefault bool
	// ApprovedBeforeVet means the operator approved the request before the
	// vetter reported.
	ApprovedBeforeVet bool
}

// markChanged wakes everyone waiting on the request. Call with Engine.mu held.
func (r *request) markChanged() {
	close(r.changed)
	r.changed = make(chan struct{})
}

// response builds the wire response. Call with Engine.mu held.
func (r *request) response() protocol.Response {
	resp := protocol.Response{ID: r.id, Status: r.status, Code: r.code, Reason: r.reason}
	o := r.outcome
	if o == nil || (r.status != protocol.StatusCompleted && r.status != protocol.StatusFailed) {
		return resp
	}
	stdout, stderr, truncated := o.Stdout, o.Stderr, o.Truncated
	resp.Stdout, resp.Stderr, resp.Truncated = &stdout, &stderr, &truncated
	resp.Redactions = append([]protocol.Redaction(nil), o.Redactions...)
	if r.status == protocol.StatusCompleted {
		resp.SetRetcode(o.Retcode)
		resp.Signal = o.Signal
	}
	return resp
}

// view copies the request for the TUI. Call with Engine.mu held.
func (r *request) view(now time.Time) View {
	v := View{
		ReceivedAt: r.receivedAt, DecidedAt: r.decidedAt, StartedAt: r.startedAt, FinishedAt: r.finishedAt,
		Session: r.req.Session, Analysis: r.analysis, ID: r.id, Code: r.code, Host: r.host,
		RemoteIP: r.remoteIP, SHA256: r.sha256, Kind: r.req.Kind, Description: r.req.Description,
		Script: r.req.Script, Reason: r.reason, Status: r.status, Argv: r.req.Argv,
		AuxFiles: r.req.AuxFiles, TimeoutSec: r.timeoutSec, TimeoutIsDefault: r.req.TimeoutSec == 0,
		ClientWaiting: r.watchers > 0 || now.Sub(r.lastSeen) < clientGrace, ApprovedBeforeVet: r.approvedBeforeVet,
	}
	if r.outcome != nil {
		o := *r.outcome
		v.Outcome = &o
	}
	if r.vet != nil {
		res := *r.vet
		v.Vet = &res
	}
	return v
}

// record converts the request for the audit log. Call with Engine.mu held.
func (r *request) record(retention string, retentionCap int) *store.Record {
	rec := &store.Record{
		ReceivedAt: r.receivedAt, DecidedAt: r.decidedAt, StartedAt: r.startedAt, FinishedAt: r.finishedAt,
		ID: r.id, RemoteIP: r.remoteIP, Host: r.host, SHA256: r.sha256, Kind: r.req.Kind,
		Description: r.req.Description, Code: r.code, Status: r.status, Reason: r.reason, Raw: r.raw,
	}
	if r.req.Session != nil {
		if b, err := json.Marshal(r.req.Session); err == nil {
			rec.Session = string(b)
		}
	}
	if b, err := json.Marshal(r.analysis); err == nil {
		rec.Analysis = string(b)
	}
	if r.approved {
		rec.ApprovedSHA256 = r.sha256
	}
	if o := r.outcome; o != nil {
		rec.Retcode, rec.Signal, rec.Truncated = o.Retcode, o.Signal, o.Truncated
		rec.Stdout, rec.Stderr = retain(o.Stdout, retention, retentionCap), retain(o.Stderr, retention, retentionCap)
		if b, err := json.Marshal(o.Redactions); err == nil && len(o.Redactions) > 0 {
			rec.Redactions = string(b)
		}
	}
	return rec
}

func retain(s, policy string, maxBytes int) []byte {
	switch policy {
	case "none":
		return nil
	case "capped":
		if len(s) > maxBytes {
			return []byte(s[:maxBytes])
		}
	}
	return []byte(s)
}

// fromRecord rebuilds a finished request from the audit log, for the TUI's
// history.
func fromRecord(rec *store.Record) *request {
	r := &request{
		receivedAt: rec.ReceivedAt, id: rec.ID, code: rec.Code, host: rec.Host, remoteIP: rec.RemoteIP,
		sha256: rec.SHA256, raw: rec.Raw, decidedAt: rec.DecidedAt, startedAt: rec.StartedAt,
		finishedAt: rec.FinishedAt, status: rec.Status, reason: rec.Reason, changed: make(chan struct{}),
		approved: rec.ApprovedSHA256 != "",
	}
	if req, err := protocol.Decode(rec.Raw); err == nil {
		r.req = req
	} else {
		r.req = protocol.Request{ID: rec.ID, Kind: rec.Kind, Description: rec.Description}
	}
	// The default an earlier broker ran it with isn't recorded, and this
	// broker's may differ, so a request that gave none has no timeout to show.
	r.timeoutSec = r.req.TimeoutSec
	if err := json.Unmarshal([]byte(rec.Analysis), &r.analysis); err != nil {
		r.analysis = analyze.Analysis{ParseError: "the stored analysis is unreadable"}
	}
	if rec.Vet != nil {
		r.vet, r.approvedBeforeVet = vetFromRecord(rec.Vet), rec.Vet.ApprovedBefore
	}
	if rec.Status == protocol.StatusCompleted || rec.Status == protocol.StatusFailed {
		o := &Outcome{
			Retcode: rec.Retcode, Signal: rec.Signal, Stdout: string(rec.Stdout),
			Stderr: string(rec.Stderr), Truncated: rec.Truncated,
		}
		if rec.Redactions != "" {
			if err := json.Unmarshal([]byte(rec.Redactions), &o.Redactions); err != nil {
				o.Redactions = []protocol.Redaction{{Stream: "?", Rule: "unreadable", Count: 1}}
			}
		}
		r.outcome = o
	}
	return r
}
