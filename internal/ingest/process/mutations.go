package process

import (
	"context"
	"database/sql"
	"encoding/json"

	"wa-mcp/internal/wa"
)

// applyMutation: edit, delete-for-everyone, reaction. If the target message does not exist yet, stores it
// in pending_mutations and applies it when the message arrives (arrival order does not matter).
func (t *txn) applyMutation(pm *wa.Parsed) error {
	mu := pm.Mut
	t.p.Metrics.add(func(x *Metrics) { x.Mutations++ })
	switch mu.Kind {
	case "edit", "revoke", "reaction":
	case "ephemeral_setting":
		chat := pm.Info.ChatJID
		if !pm.Info.IsGroup {
			chat = t.canon(chat)
		}
		id, err := t.ensureChat(chat)
		if err != nil {
			return err
		}
		var sec any
		if mu.Seconds > 0 {
			sec = mu.Seconds
		}
		_, err = t.Exec(`UPDATE chats SET ephemeral_seconds=?, updated_ts=? WHERE id=?`, sec, t.now, id)
		return err
	default:
		return nil // unsupported (encrypted poll votes, etc.): they stay in the raw data
	}
	// The mutation always happens in the chat where it arrives. In a DM the target message key comes from the
	// point of view of whoever sent it (RemoteJID = MY JID), so it cannot be used to find the chat.
	targetChat := pm.Info.ChatJID
	if !pm.Info.IsGroup {
		targetChat = t.canon(targetChat)
	}
	chatID, err := t.ensureChat(targetChat)
	if err != nil {
		return err
	}
	ex, _ := t.findMessage(chatID, mu.TargetID)
	if ex == nil && mu.Kind == "edit" && pm.Info.FromHistory {
		// History sync brings many edits WITHOUT the original message (confirmed in the blobs). The message is
		// stored with the original id, the current text and marked as "original unavailable"; if the original
		// arrives later, it is merged (mergeMessage fills in the original text and the media).
		id, err := t.editPlaceholder(chatID, pm)
		if err != nil {
			return err
		}
		return t.mutate(id, chatID, pm)
	}
	if ex == nil {
		b, _ := json.Marshal(pm)
		var rawID any
		if t.rawID > 0 {
			rawID = t.rawID
		}
		t.p.Metrics.add(func(x *Metrics) { x.Pending++ })
		_, err := t.Exec(`INSERT INTO pending_mutations (target_chat_jid, target_wa_id, mutation_json, raw_event_id, created_ts) VALUES (?,?,?,?,?)`,
			targetChat, mu.TargetID, string(b), rawID, t.now)
		return err
	}
	return t.mutate(ex.id, chatID, pm)
}

func (t *txn) mutate(msgID, chatID int64, pm *wa.Parsed) error {
	mu := pm.Mut
	actor := t.canon(pm.Info.SenderJID)
	ts := pm.Info.TS.UnixMilli()
	switch mu.Kind {
	case "reaction":
		if err := t.setReaction(msgID, actor, mu.Emoji, ts); err != nil {
			return err
		}
		return t.feed("reaction", chatID, msgID, actor, pm.Info.Source())
	case "revoke":
		r, err := t.Exec(`UPDATE messages SET revoked_ts=?, revoked_by_jid=?, updated_ts=? WHERE id=? AND revoked_ts IS NULL`, ts, actor, t.now, msgID)
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n > 0 {
			return t.feed("message_revoked", chatID, msgID, actor, pm.Info.Source())
		}
		return nil
	case "edit":
		if !pm.EditTS.IsZero() {
			ts = pm.EditTS.UnixMilli()
		}
		var rawID any
		if t.rawID > 0 {
			rawID = t.rawID
		}
		// revision 0 = original
		if _, err := t.Exec(`INSERT OR IGNORE INTO message_revisions (message_id, rev_no, text, caption, edited_ts)
			SELECT id, 0, text, caption, ts FROM messages WHERE id=?`, msgID); err != nil {
			return err
		}
		dup, _, _ := t.i64(`SELECT COUNT(*) FROM message_revisions WHERE message_id=? AND rev_no>0 AND edited_ts=? AND COALESCE(text,'')=? AND COALESCE(caption,'')=?`,
			msgID, ts, mu.Text, mu.Caption)
		if dup > 0 {
			return nil
		}
		if _, err := t.Exec(`INSERT INTO message_revisions (message_id, rev_no, text, caption, edited_ts, raw_event_id)
			VALUES (?, (SELECT COALESCE(MAX(rev_no),0)+1 FROM message_revisions WHERE message_id=?), ?, ?, ?, ?)`,
			msgID, msgID, nz(mu.Text), nz(mu.Caption), ts, rawID); err != nil {
			return err
		}
		// current text = most recent revision by edited_ts (out-of-order edits resolve themselves)
		if _, err := t.Exec(`UPDATE messages SET
			current_text = COALESCE((SELECT text FROM message_revisions WHERE message_id=?1 AND rev_no>0 ORDER BY edited_ts DESC, rev_no DESC LIMIT 1), text),
			caption = CASE WHEN (SELECT caption FROM message_revisions WHERE message_id=?1 AND rev_no>0 ORDER BY edited_ts DESC, rev_no DESC LIMIT 1) IS NOT NULL
			          THEN (SELECT caption FROM message_revisions WHERE message_id=?1 AND rev_no>0 ORDER BY edited_ts DESC, rev_no DESC LIMIT 1) ELSE caption END,
			edited_ts = (SELECT MAX(edited_ts) FROM message_revisions WHERE message_id=?1 AND rev_no>0),
			updated_ts = ?2 WHERE id=?1`, msgID, t.now); err != nil {
			return err
		}
		if err := t.ftsIndex(msgID); err != nil {
			return err
		}
		return t.feed("message_edited", chatID, msgID, actor, pm.Info.Source())
	}
	return nil
}

// setReaction: only applies if ts is >= the stored one (the most recent wins).
func (t *txn) setReaction(msgID int64, reactor, emoji string, ts int64) error {
	if reactor == "" {
		return nil
	}
	_, err := t.Exec(`INSERT INTO reactions (message_id, reactor_jid, emoji, ts) VALUES (?,?,?,?)
		ON CONFLICT(message_id, reactor_jid) DO UPDATE SET emoji=excluded.emoji, ts=excluded.ts WHERE excluded.ts >= reactions.ts`,
		msgID, reactor, nz(emoji), ts)
	return err
}

// feed: events_feed only for non-history events.
func (t *txn) feed(kind string, chatID, msgID int64, actor, source string) error {
	if source == "history_sync" {
		return nil
	}
	_, err := t.Exec(`INSERT INTO events_feed (kind, chat_id, message_id, actor_jid, ts) VALUES (?,?,?,?,?)`, kind, chatID, msgID, nz(actor), t.now)
	return err
}

// applyPending applies the mutations that arrived before the message.
func (t *txn) applyPending(chatJID, waID string) error {
	rows, err := t.Query(`SELECT id, mutation_json FROM pending_mutations WHERE target_chat_jid=? AND target_wa_id=? ORDER BY id`, chatJID, waID)
	if err != nil {
		return err
	}
	type pend struct {
		id int64
		js string
	}
	var list []pend
	for rows.Next() {
		var p pend
		if err := rows.Scan(&p.id, &p.js); err != nil {
			rows.Close()
			return err
		}
		list = append(list, p)
	}
	rows.Close()
	if len(list) == 0 {
		return nil
	}
	chatID, err := t.ensureChat(chatJID)
	if err != nil {
		return err
	}
	ex, _ := t.findMessage(chatID, waID)
	if ex == nil {
		return nil
	}
	for _, p := range list {
		var pm wa.Parsed
		if err := json.Unmarshal([]byte(p.js), &pm); err == nil && pm.Mut != nil {
			if err := t.mutate(ex.id, chatID, &pm); err != nil {
				return err
			}
		}
		if _, err := t.Exec(`DELETE FROM pending_mutations WHERE id=?`, p.id); err != nil {
			return err
		}
	}
	return nil
}

// RetryPending reapplies all pending mutations (e.g. after a fix in target
// resolution). Those still without a target go back to the table.
func (p *Processor) RetryPending(ctx context.Context) (applied int, err error) {
	p.init()
	if p.OwnPN == "" && p.Ident != nil {
		if d, pn, lid := p.Ident(); pn != "" {
			p.Dec, p.OwnPN, p.OwnLID = d, pn, lid
		}
	}
	if p.OwnPN == "" {
		return 0, nil
	}
	rows, err := p.DB.QueryContext(ctx, `SELECT id, mutation_json, raw_event_id, created_ts FROM pending_mutations ORDER BY id`)
	if err != nil {
		return 0, err
	}
	type pend struct {
		id, created int64
		raw         sql.NullInt64
		js          string
	}
	var list []pend
	for rows.Next() {
		var x pend
		if err := rows.Scan(&x.id, &x.js, &x.raw, &x.created); err == nil {
			list = append(list, x)
		}
	}
	rows.Close()
	before := len(list)
	for i := 0; i < len(list); i += 200 {
		tx, err := p.begin(ctx)
		if err != nil {
			return 0, err
		}
		for _, x := range list[i:min(i+200, len(list))] {
			var pm wa.Parsed
			if json.Unmarshal([]byte(x.js), &pm) != nil || pm.Mut == nil {
				continue
			}
			if _, err := tx.Exec(`DELETE FROM pending_mutations WHERE id=?`, x.id); err != nil {
				tx.rollback()
				return 0, err
			}
			tx.now, tx.rawID = x.created, x.raw.Int64
			if err := tx.applyMutation(&pm); err != nil {
				tx.rollback()
				return 0, err
			}
		}
		if err := tx.commit(); err != nil {
			return 0, err
		}
	}
	var after int
	_ = p.DB.QueryRowContext(ctx, `SELECT count(*) FROM pending_mutations`).Scan(&after)
	return before - after, nil
}

const placeholderJSON = `{"placeholder":"edit_without_original"}`

func (t *txn) editPlaceholder(chatID int64, pm *wa.Parsed) (int64, error) {
	mu := pm.Mut
	sender := mu.TargetSender
	fromMe := mu.TargetFromMe
	if fromMe || sender == "" {
		if fromMe {
			sender = t.p.OwnPN
		} else {
			sender = pm.Info.SenderJID
		}
	}
	sender = t.canon(sender)
	if _, err := t.ensureJID(sender); err != nil {
		return 0, err
	}
	typ := "text"
	if mu.Text == "" {
		typ = "unknown" // caption edit: the original media type did not come
	}
	ts := pm.Info.TS.UnixMilli()
	r, err := t.Exec(`INSERT INTO messages (chat_id, wa_message_id, sender_jid, from_me, ts, type, system_event_json, source, created_ts, updated_ts)
		VALUES (?,?,?,?,?,?,?, 'history_sync', ?, ?)`, chatID, mu.TargetID, sender, b2i(fromMe), ts, typ, placeholderJSON, t.now, t.now)
	if err != nil {
		return 0, err
	}
	id, _ := r.LastInsertId()
	t.p.Metrics.add(func(x *Metrics) { x.MsgInserted++ })
	_, err = t.Exec(`UPDATE chats SET last_message_ts=?, last_message_id=? WHERE id=? AND (last_message_ts IS NULL OR last_message_ts <= ?)`, ts, id, chatID, ts)
	return id, err
}
