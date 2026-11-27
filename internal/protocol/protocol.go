// Package protocol defines hangman's wire format: the requests the client
// builds in vm-dev, the responses the broker returns, and the checks every
// request must pass before an operator ever sees it.
package protocol

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Request kinds.
const (
	KindExec   = "exec"
	KindBash   = "bash"
	KindPython = "python"
)

// Script file names, written into the request's working directory. An aux
// file may not take either name.
const (
	ScriptNameBash   = "script.sh"
	ScriptNamePython = "script.py"
)

// Limits on the parts of a request that are not covered by the broker's
// configured body size.
const (
	MaxDescriptionBytes = 2000
	MaxSessionFieldLen  = 200
	MaxAuxFiles         = 32
	MaxAuxNameBytes     = 255
)

// Status is a request's place in its lifecycle.
type Status string

// The statuses a request can have. Pending and running are the only ones
// that change again.
const (
	StatusPending   Status = "pending"
	StatusRunning   Status = "running"
	StatusCompleted Status = "completed"
	StatusDenied    Status = "denied"
	StatusExpired   Status = "expired"
	StatusCanceled  Status = "canceled"
	StatusRefused   Status = "refused"
	StatusFailed    Status = "failed"
)

// Final reports whether the status can no longer change.
func (s Status) Final() bool {
	return s != StatusPending && s != StatusRunning
}

// AuxFile is a file written into the request's directory before it runs.
type AuxFile struct {
	Name string `json:"name"`
	Body string `json:"body"`
}

// Session is the client's self-reported origin. It is used for display only.
type Session struct {
	Harness string `json:"harness,omitempty"`
	ID      string `json:"id,omitempty"`
	Name    string `json:"name,omitempty"`
}

// Request is what the client submits.
type Request struct {
	Session     *Session  `json:"session,omitempty"`
	ID          string    `json:"id"`
	Kind        string    `json:"kind"`
	Description string    `json:"description"`
	Script      string    `json:"script,omitempty"`
	Argv        []string  `json:"argv,omitempty"`
	AuxFiles    []AuxFile `json:"aux_files,omitempty"`
	TimeoutSec  int       `json:"timeout_sec,omitempty"`
}

// Redaction records that output scanning replaced matches of one rule in one
// stream.
type Redaction struct {
	Stream string `json:"stream"`
	Rule   string `json:"rule"`
	Count  int    `json:"count"`
}

// Response is what the broker returns for a request. Retcode is raw JSON
// because a completed request always carries it, and it is null when a
// signal ended the command; use SetRetcode and ExitStatus.
type Response struct {
	Stdout     *string         `json:"stdout,omitempty"`
	Stderr     *string         `json:"stderr,omitempty"`
	Truncated  *bool           `json:"truncated,omitempty"`
	ID         string          `json:"id"`
	Status     Status          `json:"status"`
	Code       string          `json:"code,omitempty"`
	Signal     string          `json:"signal,omitempty"`
	Reason     string          `json:"reason,omitempty"`
	Retcode    json.RawMessage `json:"retcode,omitempty"`
	Redactions []Redaction     `json:"redactions,omitempty"`
}

// SetRetcode sets the retcode field: the exit status, or null when code is
// nil because a signal ended the command.
func (r *Response) SetRetcode(code *int) {
	if code == nil {
		r.Retcode = json.RawMessage("null")
		return
	}
	r.Retcode = json.RawMessage(strconv.Itoa(*code))
}

// ExitStatus returns the command's exit status, and false when there is none
// (the request did not complete, or a signal ended the command).
func (r *Response) ExitStatus() (int, bool) {
	if len(r.Retcode) == 0 || string(r.Retcode) == "null" {
		return 0, false
	}
	n, err := strconv.Atoi(string(r.Retcode))
	if err != nil {
		return 0, false
	}
	return n, true
}

// ErrorBody is the body of a 4xx or 5xx response that carries no request.
type ErrorBody struct {
	Error string `json:"error"`
}

// NewID returns a new UUIDv7: a millisecond timestamp, then random bits.
func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("crypto/rand: %v", err))
	}
	ms := uint64(time.Now().UnixMilli()) //nolint:gosec // the clock is after 1970
	for i := range 6 {
		b[i] = byte(ms >> (40 - 8*i))
	}
	b[6] = b[6]&0x0f | 0x70
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// ValidID reports whether s is a lowercase UUIDv7.
func ValidID(s string) bool {
	if len(s) != 36 || s[14] != '7' {
		return false
	}
	for i := range len(s) {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}
	}
	return strings.ContainsRune("89ab", rune(s[19]))
}

// Decode parses a request body strictly: unknown fields and trailing data
// are errors, because the client never sends them.
func Decode(raw []byte) (Request, error) {
	var req Request
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return Request{}, fmt.Errorf("request is not valid JSON: %w", err)
	}
	if dec.More() {
		return Request{}, errors.New("request has data after the JSON object")
	}
	return req, nil
}

// Validate checks everything about a request that does not depend on the
// broker's configuration. The error text goes back to the agent.
func (r *Request) Validate() error {
	if !ValidID(r.ID) {
		return errors.New("id must be a lowercase UUIDv7")
	}
	if err := validateDescription(r.Description); err != nil {
		return err
	}
	if err := r.validateBody(); err != nil {
		return err
	}
	if r.TimeoutSec < 0 {
		return errors.New("timeout_sec must not be negative")
	}
	if err := ValidateAuxFiles(r.AuxFiles); err != nil {
		return err
	}
	return r.Session.validate()
}

func validateDescription(d string) error {
	switch {
	case strings.TrimSpace(d) == "":
		return errors.New("description is required")
	case len(d) > MaxDescriptionBytes:
		return fmt.Errorf("description is longer than %d bytes", MaxDescriptionBytes)
	case !utf8.ValidString(d):
		return errors.New("description is not valid UTF-8")
	}
	return nil
}

func (r *Request) validateBody() error {
	switch r.Kind {
	case KindExec:
		if r.Script != "" {
			return errors.New("an exec request takes argv, not script")
		}
		if len(r.Argv) == 0 || r.Argv[0] == "" {
			return errors.New("an exec request needs argv, starting with the program")
		}
		for _, a := range r.Argv {
			if strings.ContainsRune(a, 0) {
				return errors.New("argv contains a NUL byte")
			}
		}
	case KindBash, KindPython:
		if len(r.Argv) != 0 {
			return fmt.Errorf("a %s request takes script, not argv", r.Kind)
		}
		if strings.TrimSpace(r.Script) == "" {
			return fmt.Errorf("a %s request needs a script", r.Kind)
		}
		if strings.ContainsRune(r.Script, 0) {
			return errors.New("script contains a NUL byte")
		}
	default:
		return fmt.Errorf("kind must be exec, bash or python, not %q", r.Kind)
	}
	return nil
}

// ValidateAuxFiles checks aux file names: plain, unique names that do not
// collide with the script.
func ValidateAuxFiles(files []AuxFile) error {
	if len(files) > MaxAuxFiles {
		return fmt.Errorf("at most %d aux files", MaxAuxFiles)
	}
	seen := make(map[string]bool, len(files))
	for _, f := range files {
		if err := ValidateAuxName(f.Name); err != nil {
			return err
		}
		if seen[f.Name] {
			return fmt.Errorf("aux file %q appears twice", f.Name)
		}
		seen[f.Name] = true
		if strings.ContainsRune(f.Body, 0) {
			return fmt.Errorf("aux file %q contains a NUL byte", f.Name)
		}
	}
	return nil
}

// ValidateAuxName checks one aux file name.
func ValidateAuxName(name string) error {
	switch {
	case name == "" || name == "." || name == "..":
		return fmt.Errorf("aux file name %q is not a file name", name)
	case strings.ContainsAny(name, "/\x00"):
		return fmt.Errorf("aux file name %q must not contain / or NUL", name)
	case len(name) > MaxAuxNameBytes:
		return fmt.Errorf("aux file name is longer than %d bytes", MaxAuxNameBytes)
	case name == ScriptNameBash || name == ScriptNamePython:
		return fmt.Errorf("aux file name %q is reserved for the script", name)
	case !utf8.ValidString(name):
		return errors.New("aux file name is not valid UTF-8")
	}
	return nil
}

func (s *Session) validate() error {
	if s == nil {
		return nil
	}
	for _, f := range []string{s.Harness, s.ID, s.Name} {
		if len(f) > MaxSessionFieldLen || !utf8.ValidString(f) {
			return fmt.Errorf("session fields must be valid UTF-8, at most %d bytes", MaxSessionFieldLen)
		}
	}
	return nil
}
