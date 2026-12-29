package process

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"wa-mcp/internal/contract"
	"wa-mcp/internal/wa"
)

// enqueueWebhook writes the event to webhook_outbox IN THE SAME transaction as the message (transactional
// outbox). Decided only on trusted metadata (type, from_me, denied chat), never on the text.
func (t *txn) enqueueWebhook(event string, msgID int64, chatJID string, info wa.MsgInfo, m *wa.Message, transcriptionPending bool) error {
	o := t.p.Opt
	if !o.WebhookEnabled || t.p.replay {
		return nil
	}
	if info.FromMe && !o.WebhookIncludeFromMe {
		return nil
	}
	if !typeAllowed(o.WebhookTypes, m.Type) {
		return nil
	}
	if denied, _, _ := t.i64(`SELECT mcp_denied FROM chats WHERE jid=?`, chatJID); denied == 1 {
		return nil
	}
	body, err := t.webhookPayload(event, msgID, transcriptionPending, "")
	if err != nil {
		return err
	}
	_, err = t.Exec(`INSERT OR IGNORE INTO webhook_outbox (event_type, message_id, chat_jid, wa_message_id, payload_json, next_attempt_ts, created_ts)
		VALUES (?,?,?,?,?,?,?)`, event, msgID, chatJID, info.WAMessageID, body, t.now, t.now)
	return err
}

func typeAllowed(types []string, typ string) bool {
	if len(types) == 0 {
		return true
	}
	for _, x := range types {
		if x == typ || (x == "contact" && typ == "contacts") || (x == "location" && typ == "live_location") {
			return true
		}
	}
	return false
}

// WebhookPayload builds the JSON body from the DB (also used by the transcription worker).
func WebhookPayload(q Querier, event string, msgID int64, transcriptionPending bool, transcription string) (string, error) {
	var (
		chatJID, waID, sender, typ                  string
		fromMe, viewOnce, fwd, archived             int
		ts                                          int64
		eph, editedTS, revokedTS, mutedUntil        *int64
		text, caption, chatName, senderName, pushNm *string
		kind, mime, fileName, mediaSHA, state       *string
		size, dur, w, h                             *int64
		chatType                                    string
	)
	err := q.QueryRow(`SELECT c.jid, c.type, c.is_archived, c.muted_until_ts, m.wa_message_id, m.sender_jid, m.type, m.from_me, m.is_view_once, m.is_forwarded, m.ts, m.ephemeral_seconds, m.edited_ts, m.revoked_ts,
		m.current_text, m.caption,
		CASE WHEN c.type='dm' THEN COALESCE((SELECT i.display_name FROM jids j JOIN identities i ON i.id=j.identity_id WHERE j.jid=c.jid), c.name) ELSE c.name END,
		(SELECT i.display_name FROM jids j JOIN identities i ON i.id=j.identity_id WHERE j.jid=m.sender_jid), m.push_name_at_time,
		mm.kind, mm.mimetype, mm.file_name, mm.media_sha256, mm.download_state, mm.file_length, mm.duration_s, mm.width, mm.height
		FROM messages m JOIN chats c ON c.id=m.chat_id LEFT JOIN message_media mm ON mm.message_id=m.id WHERE m.id=?`, msgID).Scan(
		&chatJID, &chatType, &archived, &mutedUntil, &waID, &sender, &typ, &fromMe, &viewOnce, &fwd, &ts, &eph, &editedTS, &revokedTS,
		&text, &caption, &chatName, &senderName, &pushNm,
		&kind, &mime, &fileName, &mediaSHA, &state, &size, &dur, &w, &h)
	if err != nil {
		return "", err
	}
	s := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	sum := sha256.Sum256([]byte(event + "|" + chatJID + "|" + waID))
	ev := contract.WebhookEvent{
		SchemaVersion: 1,
		Event:         event,
		DeliveryID:    "whk_" + hex.EncodeToString(sum[:12]),
		Notice:        contract.UntrustedNotice,
		Message: contract.WebhookMessage{
			MessageID: waID,
			ChatJID:   chatJID,
			IsGroup:   chatType == "group" || chatType == "community",
			SenderJID: sender,
			Type:      typ,
			TS:        contract.TS(ts, nil),
			Flags: contract.MessageFlags{FromMe: fromMe == 1, Edited: editedTS != nil, Revoked: revokedTS != nil, ViewOnce: viewOnce == 1,
				Ephemeral: eph != nil && *eph > 0, Forwarded: fwd == 1},
			HasTranscription:     transcription != "",
			TranscriptionPending: transcriptionPending,
			Muted:                mutedFlag(mutedUntil, time.Now().UnixMilli()),
			Archived:             boolPtr(archived == 1),
		},
		Untrusted: contract.WebhookUntrusted{
			ChatName: s(chatName), SenderName: s(senderName), PushName: s(pushNm),
			Text: s(text), Caption: s(caption), FileName: s(fileName), Transcription: transcription,
		},
	}
	if strings.HasSuffix(sender, "@s.whatsapp.net") {
		ev.Message.SenderPhone = "+" + strings.SplitN(sender, "@", 2)[0]
	}
	if kind != nil {
		md := &contract.MediaMeta{Kind: *kind, MIME: s(mime), State: s(state), SHA256: s(mediaSHA)}
		if size != nil {
			md.SizeBytes = *size
		}
		if dur != nil && *dur > 0 {
			d := float64(*dur)
			md.DurationS = &d
		}
		if w != nil && *w > 0 {
			x := int(*w)
			md.Width = &x
		}
		if h != nil && *h > 0 {
			x := int(*h)
			md.Height = &x
		}
		ev.Message.Media = md
	}
	b, err := json.Marshal(ev)
	return string(b), err
}

// Querier: *sql.DB or *sql.Tx.
type Querier interface {
	QueryRow(query string, args ...any) *sql.Row
}

func (t *txn) webhookPayload(event string, msgID int64, pending bool, transcription string) (string, error) {
	return WebhookPayload(t.Tx, event, msgID, pending, transcription)
}

// ReindexMedia reindexes in FTS the messages that use this media (e.g. a new transcription).
func ReindexMedia(tx *sql.Tx, mediaSHA string) ([]int64, error) {
	rows, err := tx.Query(`SELECT message_id FROM message_media WHERE media_sha256=?`, mediaSHA)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		_ = rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()
	t := &txn{Tx: tx}
	for _, id := range ids {
		if err := t.ftsIndex(id); err != nil {
			return ids, err
		}
	}
	return ids, nil
}

// FeedTranscription writes the opt-in `transcription_ready` event in the SAME transaction that closes the
// transcription job. state is the final job state (done|failed|skipped); no text goes into the feed.
// If the message no longer exists (merged duplicate) nothing is written. See migration 0010 for ext_kind.
func FeedTranscription(tx *sql.Tx, msgID int64, state string, nowMS int64) error {
	b, err := json.Marshal(map[string]string{"state": state})
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO events_feed (kind, ext_kind, chat_id, message_id, actor_jid, payload_json, ts)
		SELECT 'chat_update', 'transcription_ready', chat_id, id, sender_jid, ?, ? FROM messages WHERE id=?`, string(b), nowMS, msgID)
	return err
}

func mutedFlag(until *int64, nowMS int64) *bool {
	if until == nil {
		return nil
	}
	v := *until < 0 || *until > nowMS
	return &v
}

func boolPtr(v bool) *bool { return &v }
