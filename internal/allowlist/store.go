package allowlist

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Entry management. Only the local CLI (`wa-mcp allowlist`) calls these functions: no MCP tool can change the list.

type Entry struct {
	JID, Kind, Label     string
	Level                Level
	CreatedTS, UpdatedTS int64
}

const maxLabel = 100

func ParseLevel(s string) (Level, error) {
	if l := Level(s); l == Read || l == Auto {
		return l, nil
	}
	return None, errors.New(`level must be "read" or "auto"`)
}

func checkLabel(l string) error {
	if len([]rune(l)) > maxLabel || strings.ContainsFunc(l, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return fmt.Errorf("label must have at most %d characters and no control characters", maxLabel)
	}
	return nil
}

// existing returns the stored entries that mean the same chat (both forms of a Brazilian mobile number).
func existing(ctx context.Context, tx *sql.Tx, jid, kind string) ([]Entry, error) {
	keys := []string{jid}
	if kind == "dm" {
		keys = Variants(jid)
	}
	return entries(ctx, tx, ` WHERE jid IN (`+marks(len(keys))+`)`, anys(keys)...)
}

func entries(ctx context.Context, q Querier, where string, args ...any) ([]Entry, error) {
	rows, err := q.QueryContext(ctx, `SELECT jid, kind, level, label, created_ts, updated_ts FROM chat_allowlist`+where+` ORDER BY kind, jid`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.JID, &e.Kind, &e.Level, &e.Label, &e.CreatedTS, &e.UpdatedTS); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func audit(ctx context.Context, tx *sql.Tx, now int64, action string, e Entry, detail string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO allowlist_audit(ts,action,jid,level,label,detail) VALUES(?,?,?,?,?,?)`, now, action, e.JID, string(e.Level), e.Label, detail)
	return err
}

func inTx(ctx context.Context, db *sql.DB, f func(tx *sql.Tx, now int64) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := f(tx, time.Now().UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

// Add creates an entry; a chat that is already listed is refused (use Set).
func Add(ctx context.Context, db *sql.DB, target string, level Level, label string) (Entry, error) {
	jid, kind, err := Normalize(target)
	if err != nil {
		return Entry{}, err
	}
	if _, err := ParseLevel(string(level)); err != nil {
		return Entry{}, err
	}
	if err := checkLabel(label); err != nil {
		return Entry{}, err
	}
	e := Entry{JID: jid, Kind: kind, Level: level, Label: label}
	err = inTx(ctx, db, func(tx *sql.Tx, now int64) error {
		old, err := existing(ctx, tx, jid, kind)
		if err != nil {
			return err
		}
		if len(old) > 0 {
			return fmt.Errorf("already in the allowlist as %s (level %s); use `allowlist set`", old[0].JID, old[0].Level)
		}
		e.CreatedTS, e.UpdatedTS = now, now
		if _, err := tx.ExecContext(ctx, `INSERT INTO chat_allowlist(jid,kind,level,label,created_ts,updated_ts) VALUES(?,?,?,?,?,?)`, e.JID, e.Kind, string(e.Level), e.Label, now, now); err != nil {
			return err
		}
		return audit(ctx, tx, now, "add", e, "cli")
	})
	return e, err
}

// Set changes the level (and the label, when not nil) of a listed chat.
func Set(ctx context.Context, db *sql.DB, target string, level Level, label *string) ([]Entry, error) {
	jid, kind, err := Normalize(target)
	if err != nil {
		return nil, err
	}
	if _, err := ParseLevel(string(level)); err != nil {
		return nil, err
	}
	if label != nil {
		if err := checkLabel(*label); err != nil {
			return nil, err
		}
	}
	var out []Entry
	err = inTx(ctx, db, func(tx *sql.Tx, now int64) error {
		if out, err = existing(ctx, tx, jid, kind); err != nil {
			return err
		}
		if len(out) == 0 {
			return errors.New("not in the allowlist; use `allowlist add`")
		}
		for i := range out {
			detail := "cli; previous level " + string(out[i].Level)
			out[i].Level, out[i].UpdatedTS = level, now
			if label != nil {
				out[i].Label = *label
			}
			if _, err := tx.ExecContext(ctx, `UPDATE chat_allowlist SET level=?, label=?, updated_ts=? WHERE jid=?`, string(level), out[i].Label, now, out[i].JID); err != nil {
				return err
			}
			if err := audit(ctx, tx, now, "set", out[i], detail); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// Remove deletes the chat, including the other form of a Brazilian mobile number (otherwise it would still match).
func Remove(ctx context.Context, db *sql.DB, target string) ([]Entry, error) {
	jid, kind, err := Normalize(target)
	if err != nil {
		return nil, err
	}
	var out []Entry
	err = inTx(ctx, db, func(tx *sql.Tx, now int64) error {
		if out, err = existing(ctx, tx, jid, kind); err != nil {
			return err
		}
		if len(out) == 0 {
			return errors.New("not in the allowlist")
		}
		for _, e := range out {
			if _, err := tx.ExecContext(ctx, `DELETE FROM chat_allowlist WHERE jid=?`, e.JID); err != nil {
				return err
			}
			if err := audit(ctx, tx, now, "remove", e, "cli"); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

func List(ctx context.Context, db *sql.DB) ([]Entry, error) { return entries(ctx, db, "") }

// Summary: counts for get_connection_status and /status.
type Summary struct {
	Enabled bool `json:"allowlist_enabled"`
	Count   int  `json:"allowlist_count"`
	Read    int  `json:"allowlist_read_count"`
	Auto    int  `json:"allowlist_auto_count"`
	Pending int  `json:"pending_approvals_count"`
}

func (e *Engine) Summary(ctx context.Context) Summary {
	s := Summary{Enabled: e.On()}
	_ = e.DB.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(level='read'),0), COALESCE(SUM(level='auto'),0) FROM chat_allowlist`).Scan(&s.Count, &s.Read, &s.Auto)
	_ = e.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_approvals WHERE state='pending' AND expires_ts > ?`, time.Now().UnixMilli()).Scan(&s.Pending)
	return s
}
