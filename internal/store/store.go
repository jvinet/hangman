// Package store is hangman's audit log: every request exactly as it was
// received, with its SHA-256, the decision, the reason, timestamps and the
// outcome. It is a SQLite file that only the account that runs hangman can
// write.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // the database/sql driver, pure Go

	"github.com/jvinet/hangman/internal/protocol"
)

const schema = `
CREATE TABLE IF NOT EXISTS requests (
	id              TEXT PRIMARY KEY,
	received_at     INTEGER NOT NULL,
	remote_ip       TEXT NOT NULL,
	host            TEXT NOT NULL,
	raw             BLOB NOT NULL,
	sha256          TEXT NOT NULL,
	kind            TEXT NOT NULL,
	description     TEXT NOT NULL,
	session         TEXT NOT NULL DEFAULT '',
	code            TEXT NOT NULL,
	analysis        TEXT NOT NULL DEFAULT '',
	status          TEXT NOT NULL,
	reason          TEXT NOT NULL DEFAULT '',
	decided_at      INTEGER,
	approved_sha256 TEXT NOT NULL DEFAULT '',
	started_at      INTEGER,
	finished_at     INTEGER,
	retcode         INTEGER,
	signal          TEXT NOT NULL DEFAULT '',
	stdout          BLOB,
	stderr          BLOB,
	truncated       INTEGER NOT NULL DEFAULT 0,
	redactions      TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS requests_received_at ON requests (received_at);
CREATE TABLE IF NOT EXISTS vets (
	request_id      TEXT PRIMARY KEY,
	sha256          TEXT NOT NULL,
	backend         TEXT NOT NULL,
	model           TEXT NOT NULL DEFAULT '',
	prompt_version  TEXT NOT NULL DEFAULT '',
	state           TEXT NOT NULL,
	error           TEXT NOT NULL DEFAULT '',
	started_at      INTEGER,
	finished_at     INTEGER,
	approved_before INTEGER NOT NULL DEFAULT 0,
	result          TEXT NOT NULL DEFAULT ''
);
`

// VetRecord is the AI vetter's report on one request: the state, the
// model and the timestamps as columns, and the whole report as JSON.
// ApprovedBefore means the operator approved the request before the
// vetter reported.
type VetRecord struct {
	StartedAt      time.Time
	FinishedAt     time.Time
	RequestID      string
	SHA256         string
	Backend        string
	Model          string
	PromptVersion  string
	State          string
	Error          string
	Result         string
	ApprovedBefore bool
}

// Record is one row. Vet is the vetter's report, or nil when the request
// was not vetted.
type Record struct {
	ReceivedAt     time.Time
	DecidedAt      time.Time
	StartedAt      time.Time
	FinishedAt     time.Time
	Retcode        *int
	Vet            *VetRecord
	ID             string
	RemoteIP       string
	Host           string
	SHA256         string
	Kind           string
	Description    string
	Session        string
	Code           string
	Analysis       string
	Status         protocol.Status
	Reason         string
	ApprovedSHA256 string
	Signal         string
	Redactions     string
	Raw            []byte
	Stdout         []byte
	Stderr         []byte
	Truncated      bool
}

// Store is an open audit log.
type Store struct {
	db *sql.DB
}

// Open opens or creates the audit log, readable and writable only by the
// current account.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the configured audit path
	if err != nil {
		return nil, err
	}
	if cerr := f.Close(); cerr != nil {
		return nil, cerr
	}
	db, err := sql.Open(
		"sqlite",
		uri(path)+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)",
	)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(context.Background(), schema); err != nil {
		_ = db.Close() //nolint:errcheck // already failing
		return nil, fmt.Errorf("creating the audit schema: %w", err)
	}
	return &Store{db: db}, nil
}

// uri is path as a SQLite URI filename. The driver reads its own
// parameters from after the first '?' and hands SQLite the whole DSN as a
// URI, where a '#' or '?' would end the file's name and %41 would stand
// for "A". So the path is percent-encoded, and an absolute path gets an
// empty authority, or one that starts with // would name a host.
func uri(path string) string {
	p := (&url.URL{Path: path}).EscapedPath()
	if strings.HasPrefix(p, "/") {
		p = "//" + p
	}
	return "file:" + p
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Insert stores a newly received request.
func (s *Store) Insert(ctx context.Context, r *Record) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO requests
		(id, received_at, remote_ip, host, raw, sha256, kind, description, session, code, analysis, status, reason)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, ms(r.ReceivedAt), r.RemoteIP, r.Host, r.Raw, r.SHA256, r.Kind, r.Description,
		r.Session, r.Code, r.Analysis, string(r.Status), r.Reason)
	return err
}

// Update stores a request's decision and outcome.
func (s *Store) Update(ctx context.Context, r *Record) error {
	_, err := s.db.ExecContext(ctx, `UPDATE requests SET
		status = ?, reason = ?, decided_at = ?, approved_sha256 = ?, started_at = ?, finished_at = ?,
		retcode = ?, signal = ?, stdout = ?, stderr = ?, truncated = ?, redactions = ?
		WHERE id = ?`,
		string(r.Status), r.Reason, nullMS(r.DecidedAt), r.ApprovedSHA256, nullMS(r.StartedAt),
		nullMS(r.FinishedAt), r.Retcode, r.Signal, r.Stdout, r.Stderr, r.Truncated, r.Redactions, r.ID)
	return err
}

// PutVet stores or replaces the vetter's report on a request.
func (s *Store) PutVet(ctx context.Context, v *VetRecord) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO vets
		(request_id, sha256, backend, model, prompt_version, state, error, started_at, finished_at,
		approved_before, result)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (request_id) DO UPDATE SET
		sha256 = excluded.sha256, backend = excluded.backend, model = excluded.model,
		prompt_version = excluded.prompt_version, state = excluded.state, error = excluded.error,
		started_at = excluded.started_at, finished_at = excluded.finished_at,
		approved_before = excluded.approved_before, result = excluded.result`,
		v.RequestID, v.SHA256, v.Backend, v.Model, v.PromptVersion, v.State, v.Error, nullMS(v.StartedAt),
		nullMS(v.FinishedAt), v.ApprovedBefore, v.Result)
	return err
}

// Recent returns the newest requests, newest first, each with its vet.
func (s *Store) Recent(ctx context.Context, limit int) ([]Record, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT
		r.id, r.received_at, r.remote_ip, r.host, r.raw, r.sha256, r.kind, r.description, r.session, r.code,
		r.analysis, r.status, r.reason, r.decided_at, r.approved_sha256, r.started_at, r.finished_at,
		r.retcode, r.signal, r.stdout, r.stderr, r.truncated, r.redactions,
		v.request_id, v.sha256, v.backend, v.model, v.prompt_version, v.state, v.error, v.started_at,
		v.finished_at, v.approved_before, v.result
		FROM requests r LEFT JOIN vets v ON v.request_id = r.id
		ORDER BY r.received_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() //nolint:errcheck // rows.Err reports read errors
	var out []Record
	for rows.Next() {
		r, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// vetColumns receives the vets columns of a LEFT JOIN, all NULL when the
// request has no vet.
type vetColumns struct {
	id, sha, backend, model, prompt, state, errText, result sql.NullString
	started, finished, approvedBefore                       sql.NullInt64
}

func (v *vetColumns) targets() []any {
	return []any{
		&v.id, &v.sha, &v.backend, &v.model, &v.prompt, &v.state, &v.errText, &v.started, &v.finished,
		&v.approvedBefore, &v.result,
	}
}

func (v *vetColumns) record() *VetRecord {
	if !v.id.Valid {
		return nil
	}
	return &VetRecord{
		RequestID: v.id.String, SHA256: v.sha.String, Backend: v.backend.String, Model: v.model.String,
		PromptVersion: v.prompt.String, State: v.state.String, Error: v.errText.String,
		StartedAt: fromNull(v.started), FinishedAt: fromNull(v.finished),
		ApprovedBefore: v.approvedBefore.Int64 != 0, Result: v.result.String,
	}
}

func scanRecord(rows *sql.Rows) (Record, error) {
	var (
		r                          Record
		received                   int64
		decided, started, finished sql.NullInt64
		retcode                    sql.NullInt64
		status                     string
		truncated                  int
		vet                        vetColumns
	)
	dest := append([]any{
		&r.ID, &received, &r.RemoteIP, &r.Host, &r.Raw, &r.SHA256, &r.Kind,
		&r.Description, &r.Session, &r.Code, &r.Analysis, &status, &r.Reason, &decided,
		&r.ApprovedSHA256, &started, &finished, &retcode, &r.Signal, &r.Stdout, &r.Stderr,
		&truncated, &r.Redactions,
	}, vet.targets()...)
	if err := rows.Scan(dest...); err != nil {
		return r, err
	}
	r.Vet = vet.record()
	r.Status = protocol.Status(status)
	r.ReceivedAt = time.UnixMilli(received)
	r.DecidedAt, r.StartedAt, r.FinishedAt = fromNull(decided), fromNull(started), fromNull(finished)
	if retcode.Valid {
		n := int(retcode.Int64)
		r.Retcode = &n
	}
	r.Truncated = truncated != 0
	return r, nil
}

// CloseInterrupted settles requests a previous broker left open: pending
// ones expire, and running ones fail, since nobody saw how they ended.
func (s *Store) CloseInterrupted(ctx context.Context) (int64, error) {
	now := ms(time.Now())
	res1, err := s.db.ExecContext(
		ctx,
		`UPDATE requests SET status = ?, reason = 'the broker stopped before anyone approved it', finished_at = ? WHERE status = ?`,
		string(protocol.StatusExpired),
		now,
		string(protocol.StatusPending),
	)
	if err != nil {
		return 0, err
	}
	res2, err := s.db.ExecContext(
		ctx,
		`UPDATE requests SET status = ?, reason = 'the broker stopped while it ran; its outcome is unknown', finished_at = ? WHERE status = ?`,
		string(protocol.StatusFailed),
		now,
		string(protocol.StatusRunning),
	)
	if err != nil {
		return 0, err
	}
	// A vet still queued or running reports to nobody now.
	if _, err := s.db.ExecContext(ctx,
		`UPDATE vets SET state = 'failed', error = 'the broker stopped before the vetter reported',
		finished_at = ? WHERE state IN ('queued', 'running')`, now); err != nil {
		return 0, err
	}
	n1, err1 := res1.RowsAffected()
	n2, err2 := res2.RowsAffected()
	return n1 + n2, errors.Join(err1, err2)
}

func ms(t time.Time) int64 { return t.UnixMilli() }

func nullMS(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UnixMilli()
}

func fromNull(v sql.NullInt64) time.Time {
	if !v.Valid {
		return time.Time{}
	}
	return time.UnixMilli(v.Int64)
}
