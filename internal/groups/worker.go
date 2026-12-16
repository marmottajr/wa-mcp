// Package groups requests group metadata from the server (name, description, participants,
// creator) and writes the response as raw "other:GroupMeta" — ingestion applies it like any
// other event, so `reprocess` reproduces the result without going back to the network.
// Low rate (one request every Interval) so as not to draw WhatsApp's attention.
package groups

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"strconv"
	"time"

	"wa-mcp/internal/wa"
)

type Fetcher interface {
	GroupInfo(ctx context.Context, jid string) (*wa.GroupMeta, error)
}

type Saver interface {
	SaveEvent(ctx context.Context, ev wa.Event) (bool, error)
}

type Worker struct {
	DB        *sql.DB
	Fetch     Fetcher
	Raw       Saver
	Connected func() bool
	OnSaved   func()
	Interval  time.Duration // between requests (5 s)
	Refresh   time.Duration // refresh each group (7 days)
	Log       *slog.Logger
}

func (w *Worker) Run(ctx context.Context) {
	if w.Interval == 0 {
		w.Interval = 5 * time.Second
	}
	if w.Refresh == 0 {
		w.Refresh = 7 * 24 * time.Hour
	}
	if w.Log == nil {
		w.Log = slog.Default()
	}
	// give startup/history sync time
	select {
	case <-ctx.Done():
		return
	case <-time.After(2 * time.Minute):
	}
	for ctx.Err() == nil {
		did := false
		if w.Connected == nil || w.Connected() {
			did = w.one(ctx)
		}
		d := w.Interval
		if !did {
			d = 10 * time.Minute
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(d):
		}
	}
}

func (w *Worker) one(ctx context.Context) bool {
	cutoff := time.Now().Add(-w.Refresh).UnixMilli()
	var jid string
	err := w.DB.QueryRowContext(ctx, `SELECT c.jid FROM chats c LEFT JOIN sync_state s ON s.key = 'groupmeta:' || c.jid
		WHERE c.type IN ('group','community') AND (s.updated_ts IS NULL OR s.updated_ts < ?)
		ORDER BY s.updated_ts IS NOT NULL, c.last_message_ts DESC LIMIT 1`, cutoff).Scan(&jid)
	if err != nil {
		return false
	}
	now := time.Now().UnixMilli()
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	g, ferr := w.Fetch.GroupInfo(cctx, jid)
	result := "ok"
	if ferr != nil {
		result = "erro" // e.g. no longer a member (stays marked; retried in the next refresh cycle)
	} else if g != nil {
		b, _ := json.Marshal(g)
		if _, err := w.Raw.SaveEvent(ctx, wa.Event{Kind: wa.EvOther, Subtype: "GroupMeta", Payload: b, PayloadFormat: "json/v1", ChatJID: jid}); err != nil {
			w.Log.Warn("groups: save raw event", "err", err)
			return true
		}
		if w.OnSaved != nil {
			w.OnSaved()
		}
	}
	_, _ = w.DB.ExecContext(ctx, `INSERT INTO sync_state (key, value, updated_ts) VALUES (?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_ts=excluded.updated_ts`,
		"groupmeta:"+jid, result+":"+strconv.FormatInt(now, 10), now)
	return true
}
