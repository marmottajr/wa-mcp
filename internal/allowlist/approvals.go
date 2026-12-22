package allowlist

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
)

// Two-step approval storage. State machine: pending → approved | cancelled | expired | rejected. Every transition is a
// conditional UPDATE, so two concurrent confirmations can never both win.

// MaxPending caps the approvals waiting at the same time (each one may hold a media file).
const MaxPending = 100

var (
	ErrNotFound   = errors.New("approval not found")
	ErrTooMany    = errors.New("too many pending approvals")
	ErrNotPending = errors.New("approval is not pending")
)

type Pending struct {
	ID, Tool, Summary, State string
	Targets                  []string
	Payload                  []byte
	CreatedTS, ExpiresTS     int64
}

func NewApprovalID() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return "apr_" + hex.EncodeToString(b)
}

// Stage stores a new pending approval.
func Stage(ctx context.Context, db *sql.DB, p Pending) error {
	if p.Targets == nil {
		p.Targets = []string{}
	}
	t, err := json.Marshal(p.Targets)
	if err != nil {
		return err
	}
	res, err := db.ExecContext(ctx, `INSERT INTO pending_approvals(id,tool_name,target_jids,payload_json,summary,created_ts,expires_ts)
		SELECT ?,?,?,?,?,?,? WHERE (SELECT COUNT(*) FROM pending_approvals WHERE state='pending' AND expires_ts > ?) < ?`,
		p.ID, p.Tool, string(t), string(p.Payload), p.Summary, p.CreatedTS, p.ExpiresTS, p.CreatedTS, MaxPending)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrTooMany
	}
	return nil
}

const pendingCols = `SELECT id, tool_name, target_jids, payload_json, summary, state, created_ts, expires_ts FROM pending_approvals `

func scanPending(s interface{ Scan(...any) error }) (Pending, error) {
	var p Pending
	var t, payload string
	if err := s.Scan(&p.ID, &p.Tool, &t, &payload, &p.Summary, &p.State, &p.CreatedTS, &p.ExpiresTS); err != nil {
		return p, err
	}
	p.Payload = []byte(payload)
	return p, json.Unmarshal([]byte(t), &p.Targets)
}

// Get returns an approval; one past its deadline is first moved to 'expired'.
func Get(ctx context.Context, db *sql.DB, id string, now int64) (Pending, error) {
	if _, err := db.ExecContext(ctx, `UPDATE pending_approvals SET state='expired', resolved_ts=? WHERE id=? AND state='pending' AND expires_ts <= ?`, now, id, now); err != nil {
		return Pending{}, err
	}
	p, err := scanPending(db.QueryRowContext(ctx, pendingCols+`WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

// FindRequest returns the live pending approval created by the same key with the same client_request_id.
func FindRequest(ctx context.Context, db *sql.DB, keyID, clientRequestID string, now int64) (Pending, bool, error) {
	p, err := scanPending(db.QueryRowContext(ctx, pendingCols+`WHERE state='pending' AND expires_ts > ?
		AND json_extract(payload_json,'$.key_id')=? AND json_extract(payload_json,'$.client_request_id')=? LIMIT 1`, now, keyID, clientRequestID))
	if errors.Is(err, sql.ErrNoRows) {
		return p, false, nil
	}
	return p, err == nil, err
}

// ListPending returns the approvals still waiting, oldest first.
func ListPending(ctx context.Context, db *sql.DB, now int64) ([]Pending, error) {
	rows, err := db.QueryContext(ctx, pendingCols+`WHERE state='pending' AND expires_ts > ? ORDER BY created_ts, id`, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Pending
	for rows.Next() {
		p, err := scanPending(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func move(ctx context.Context, db *sql.DB, query string, args ...any) error {
	res, err := db.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotPending
	}
	return nil
}

// Claim atomically takes a pending, unexpired approval for execution. ErrNotPending = somebody else got it first.
func Claim(ctx context.Context, db *sql.DB, id string, now int64) error {
	return move(ctx, db, `UPDATE pending_approvals SET state='approved', resolved_ts=? WHERE id=? AND state='pending' AND expires_ts > ?`, now, id, now)
}

// Release gives a claimed approval back when a guard stopped it before anything reached WhatsApp.
func Release(ctx context.Context, db *sql.DB, id, code string) error {
	return move(ctx, db, `UPDATE pending_approvals SET state='pending', resolved_ts=NULL, error_text=? WHERE id=? AND state='approved'`, code, id)
}

// Reject closes a claimed approval that may no longer run (e.g. a target left the allowlist).
func Reject(ctx context.Context, db *sql.DB, id, code string) error {
	return move(ctx, db, `UPDATE pending_approvals SET state='rejected', error_text=? WHERE id=? AND state='approved'`, code, id)
}

// Finish records the outcome of an executed approval.
func Finish(ctx context.Context, db *sql.DB, id string, result []byte, code string) error {
	var r, c any
	if len(result) > 0 {
		r = string(result)
	}
	if code != "" {
		c = code
	}
	return move(ctx, db, `UPDATE pending_approvals SET result_json=?, error_text=? WHERE id=? AND state='approved'`, r, c, id)
}

func Cancel(ctx context.Context, db *sql.DB, id string, now int64) error {
	return move(ctx, db, `UPDATE pending_approvals SET state='cancelled', resolved_ts=? WHERE id=? AND state='pending' AND expires_ts > ?`, now, id, now)
}

// ExpireStale closes every approval past its deadline.
func ExpireStale(ctx context.Context, db *sql.DB, now int64) error {
	_, err := db.ExecContext(ctx, `UPDATE pending_approvals SET state='expired', resolved_ts=? WHERE state='pending' AND expires_ts <= ?`, now, now)
	return err
}
