// Package killswitch: states off|read_only|halt (§2.2, §4.6).
// Rules: API keys and automatic triggers can only ESCALATE; turning it off only via the local CLI
// (`wa-mcp killswitch off`). Sentinel file <control>/KILL activates read_only in < 5 s.
package killswitch

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"time"
)

var rank = map[string]int{"off": 0, "read_only": 1, "halt": 2}

type Status struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
	SetBy  string `json:"set_by,omitempty"`
	Since  int64  `json:"since_ms,omitempty"`
}

type KS struct {
	DB           *sql.DB
	SentinelPath string
}

func (k *KS) Get(ctx context.Context) (Status, error) {
	var s Status
	var reason, by sql.NullString
	err := k.DB.QueryRowContext(ctx, `SELECT state, reason, set_by, since_ts FROM kill_switch WHERE id=1`).Scan(&s.State, &reason, &by, &s.Since)
	s.Reason, s.SetBy = reason.String, by.String
	if err == nil && s.State == "off" && k.SentinelPath != "" {
		if _, e := os.Stat(k.SentinelPath); e == nil {
			s = Status{State: "read_only", Reason: "KILL sentinel file present", SetBy: "sentinel", Since: time.Now().UnixMilli()}
		}
	}
	return s, err
}

// Engage escalates the state (never lowers it). setBy: 'auto:<rule>' | 'key:<key_id>' | 'cli' | 'sentinel'.
func (k *KS) Engage(ctx context.Context, state, reason, setBy string) (Status, error) {
	if state != "read_only" && state != "halt" {
		return Status{}, errors.New("invalid state")
	}
	cur, err := k.Get(ctx)
	if err != nil {
		return cur, err
	}
	if rank[state] <= rank[cur.State] && cur.SetBy != "sentinel" {
		return cur, nil
	}
	now := time.Now().UnixMilli()
	_, err = k.DB.ExecContext(ctx, `UPDATE kill_switch SET state=?, reason=?, set_by=?, since_ts=? WHERE id=1`, state, reason, setBy, now)
	return Status{State: state, Reason: reason, SetBy: setBy, Since: now}, err
}

// Off: only the local CLI calls this (there is no MCP tool to deactivate).
func (k *KS) Off(ctx context.Context) error {
	_, err := k.DB.ExecContext(ctx, `UPDATE kill_switch SET state='off', reason=NULL, set_by='cli', since_ts=? WHERE id=1`, time.Now().UnixMilli())
	return err
}
