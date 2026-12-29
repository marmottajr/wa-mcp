package mcpserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"wa-mcp/internal/auth"
	"wa-mcp/internal/contract"
	"wa-mcp/internal/feed"
)

// Long-poll limits. Above the caps a call does not wait: it answers right away, like wait_seconds=0.
const (
	maxWaitSeconds   = 25
	maxWaiters       = 32
	maxWaitersPerKey = 8
)

const kindTranscription = "transcription_ready"

type UpdatesIn struct {
	AfterSeq      int64    `json:"after_seq" jsonschema:"0 the first time; then the returned last_seq"`
	Kinds         []string `json:"kinds,omitempty" jsonschema:"message_new|message_edited|message_revoked|reaction|receipt|chat_update|transcription_ready (default: the first four; transcription_ready only when listed here)"`
	ChatJID       string   `json:"chat_jid,omitempty"`
	IncludeFromMe bool     `json:"include_from_me,omitempty"`
	Limit         int      `json:"limit,omitempty" jsonschema:"default 100, max 500"`
	WaitSeconds   int      `json:"wait_seconds,omitempty" jsonschema:"0 to 25, default 0: if no event matches the filters, wait up to this long for one before answering"`
}

type UpdateEvent struct {
	Seq      int64              `json:"seq"`
	Kind     string             `json:"kind"`
	TS       contract.Timestamp `json:"ts"`
	ChatJID  string             `json:"chat_jid"`
	ActorJID string             `json:"actor_jid,omitempty"`
	Message  *contract.Message  `json:"message,omitempty"`
	Reaction *struct {
		Ref   string `json:"ref"`
		Emoji string `json:"emoji"`
		By    string `json:"by"`
	} `json:"reaction,omitempty"`
	Transcription *UpdateTranscription `json:"transcription,omitempty" jsonschema:"only in transcription_ready events"`
}

// UpdateTranscription uses the get_transcription field names (state, model, language, duration_s, untrusted_content.text).
type UpdateTranscription struct {
	State     string   `json:"state" jsonschema:"done|failed|skipped"`
	Model     string   `json:"model,omitempty"`
	Language  string   `json:"language,omitempty"`
	DurationS *float64 `json:"duration_s,omitempty"`
	Untrusted struct {
		Text string `json:"text,omitempty"`
	} `json:"untrusted_content"`
}

type UpdatesOut struct {
	Notice             string        `json:"notice"`
	Events             []UpdateEvent `json:"events"`
	LastSeq            int64         `json:"last_seq"`
	HasMore            bool          `json:"has_more"`
	Gap                bool          `json:"gap,omitempty"`
	OldestAvailableSeq int64         `json:"oldest_available_seq,omitempty"`
}

var feedKinds = map[string]bool{"message_new": true, "message_edited": true, "message_revoked": true, "reaction": true, "receipt": true, "chat_update": true, kindTranscription: true}

func registerUpdates(s *mcp.Server, d *Deps) {
	slots := &feed.Slots{Total: maxWaiters, PerKey: maxWaitersPerKey}
	addTool(s, d, "get_updates",
		"Incremental feed: what changed since after_seq (new messages, edits, revocations, reactions; finished transcriptions on request). For periodic polling, or long-polling with wait_seconds; store the returned last_seq.",
		"read", func(ctx context.Context, in UpdatesIn) (UpdatesOut, string) {
			if in.WaitSeconds < 0 || in.WaitSeconds > maxWaitSeconds {
				return UpdatesOut{Notice: contract.UntrustedNotice, Events: []UpdateEvent{}, LastSeq: in.AfterSeq}, "invalid_argument"
			}
			changed := d.Feed.Changed() // before the query: a commit in between is not missed
			out, code := queryUpdates(ctx, d, in)
			if in.WaitSeconds == 0 || code != "" || len(out.Events) > 0 || out.Gap {
				return out, code
			}
			release, ok := slots.Acquire(keyIDFrom(ctx))
			if !ok {
				return out, ""
			}
			defer release()
			return waitUpdates(ctx, d, in, out, changed)
		})
}

// waitUpdates repeats the query each time the feed changes, until an event matches, the time runs out, the client
// goes away or the service shuts down. No database connection is held while waiting.
func waitUpdates(ctx context.Context, d *Deps, in UpdatesIn, out UpdatesOut, changed <-chan struct{}) (UpdatesOut, string) {
	timer := time.NewTimer(time.Duration(in.WaitSeconds) * time.Second)
	defer timer.Stop()
	gone, _ := ctx.Value(ctxGone{}).(<-chan struct{})
	for last := false; !last; {
		select {
		case <-ctx.Done():
			return out, ""
		case <-gone:
			return out, ""
		case <-d.Stop:
			return out, ""
		case <-timer.C:
			last = true // one final look, in case a writer did not signal
		case <-changed:
		}
		changed = d.Feed.Changed()
		in.AfterSeq = out.LastSeq // what did not match is not read again
		next, code := queryUpdates(ctx, d, in)
		if code != "" {
			return next, code
		}
		out = next
		if len(out.Events) > 0 || out.Gap {
			break
		}
	}
	// The key was checked when the request arrived; revoking it (or removing the scope) takes effect immediately,
	// including for a call that was already waiting.
	if len(out.Events) > 0 && !keyStillReads(ctx, d) {
		return UpdatesOut{Notice: contract.UntrustedNotice, Events: []UpdateEvent{}, LastSeq: in.AfterSeq}, "forbidden"
	}
	return out, ""
}

func keyStillReads(ctx context.Context, d *Deps) bool {
	k, err := (&auth.Store{DB: d.DB}).Get(ctx, keyIDFrom(ctx))
	return err == nil && !k.RevokedTS.Valid && (!k.ExpiresTS.Valid || k.ExpiresTS.Int64 > time.Now().UnixMilli()) && k.Has("read")
}

// queryUpdates is one read of the feed.
func queryUpdates(ctx context.Context, d *Deps, in UpdatesIn) (UpdatesOut, string) {
	out := UpdatesOut{Notice: contract.UntrustedNotice, Events: []UpdateEvent{}, LastSeq: in.AfterSeq}
	if in.AfterSeq < 0 {
		return out, "invalid_argument"
	}
	kinds := in.Kinds
	if len(kinds) == 0 {
		kinds = []string{"message_new", "message_edited", "message_revoked", "reaction"}
	}
	var ph []string
	args := []any{in.AfterSeq}
	for _, k := range kinds {
		if !feedKinds[k] {
			return out, "invalid_argument"
		}
		ph = append(ph, "?")
		args = append(args, k)
	}
	var oldest sql.NullInt64
	_ = d.DB.QueryRowContext(ctx, `SELECT MIN(seq) FROM events_feed`).Scan(&oldest)
	if in.AfterSeq > 0 && oldest.Valid && in.AfterSeq < oldest.Int64-1 {
		out.Gap, out.OldestAvailableSeq = true, oldest.Int64
		return out, ""
	}
	lim := clampLimit(in.Limit, 100, 500)
	var maxSeq sql.NullInt64
	_ = d.DB.QueryRowContext(ctx, `SELECT MAX(seq) FROM events_feed`).Scan(&maxSeq)
	// ext_kind: real kind of the events added after the original closed list (migration 0010)
	q := `SELECT f.seq, COALESCE(f.ext_kind, f.kind), f.ts, c.jid, f.message_id, f.actor_jid, f.payload_json FROM events_feed f JOIN chats c ON c.id=f.chat_id LEFT JOIN messages m ON m.id=f.message_id
		WHERE f.seq > ? AND f.seq <= ` + itoa(maxSeq.Int64) + ` AND COALESCE(f.ext_kind, f.kind) IN (` + strings.Join(ph, ",") + `) AND c.mcp_denied=0`
	if in.ChatJID != "" {
		q += ` AND c.jid=?`
		args = append(args, in.ChatJID)
	}
	// without my own by default (only for message_new and the transcription of my own audio: my own edits/reactions
	// also count as changes)
	if !in.IncludeFromMe {
		q += ` AND NOT (COALESCE(f.ext_kind, f.kind) IN ('message_new','` + kindTranscription + `') AND COALESCE(m.from_me,0)=1)`
	}
	// last_seq also advances over filtered events, so the agent does not read them again
	q += ` ORDER BY f.seq LIMIT ?`
	args = append(args, lim+1)
	rows, err := d.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return out, "internal"
	}
	type ev struct {
		seq, ts int64
		kind    string
		chat    string
		msg     sql.NullInt64
		actor   sql.NullString
		payload sql.NullString
	}
	var evs []ev
	for rows.Next() {
		var e ev
		if rows.Scan(&e.seq, &e.kind, &e.ts, &e.chat, &e.msg, &e.actor, &e.payload) == nil {
			evs = append(evs, e)
		}
	}
	rerr := rows.Err()
	rows.Close()
	if rerr != nil { // an incomplete read must not move the cursor
		return out, "internal"
	}
	if len(evs) > lim {
		out.HasMore = true
		evs = evs[:lim]
	}
	for _, e := range evs {
		ue := UpdateEvent{Seq: e.seq, Kind: e.kind, TS: contractTS(e.ts, d), ChatJID: e.chat, ActorJID: e.actor.String}
		if e.msg.Valid {
			if m, err := loadMessage(ctx, d.DB, d.Loc, e.msg.Int64, loadOpts{}); err == nil {
				if e.kind == "reaction" {
					var emoji sql.NullString
					_ = d.DB.QueryRowContext(ctx, `SELECT emoji FROM reactions WHERE message_id=? AND reactor_jid=?`, e.msg.Int64, e.actor.String).Scan(&emoji)
					ue.Reaction = &struct {
						Ref   string `json:"ref"`
						Emoji string `json:"emoji"`
						By    string `json:"by"`
					}{Ref: m.Ref, Emoji: emoji.String, By: e.actor.String}
				} else {
					ue.Message = m
				}
			}
		}
		if e.kind == kindTranscription {
			ue.Transcription = loadTranscriptionEvent(ctx, d, e.payload.String, ue.Message)
		}
		out.Events = append(out.Events, ue)
		out.LastSeq = e.seq
	}
	if !out.HasMore && maxSeq.Int64 > out.LastSeq {
		// events that did not pass the filters are also left behind
		out.LastSeq = maxSeq.Int64
	}
	return out, ""
}

// loadTranscriptionEvent: state recorded in the event + current text (same display format as get_transcription).
func loadTranscriptionEvent(ctx context.Context, d *Deps, payload string, m *contract.Message) *UpdateTranscription {
	t := &UpdateTranscription{}
	var p struct {
		State string `json:"state"`
	}
	_ = json.Unmarshal([]byte(payload), &p)
	t.State = p.State
	if m == nil || m.Media == nil {
		return t
	}
	t.DurationS = m.Media.DurationS
	if t.State == "done" {
		t.Untrusted.Text = m.Untrusted.Transcription
		var model, lang sql.NullString
		_ = d.DB.QueryRowContext(ctx, `SELECT model, language FROM media_text WHERE media_sha256=? ORDER BY created_ts LIMIT 1`, m.Media.SHA256).Scan(&model, &lang)
		t.Model, t.Language = model.String, lang.String
	}
	return t
}
