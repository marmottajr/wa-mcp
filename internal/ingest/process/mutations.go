package process

import (
	"encoding/json"

	"github.com/marmottajr/whatsapp-mcp/internal/wa"
)

// applyMutation: edição, apagar-para-todos, reação. Se a mensagem alvo ainda não existe, guarda
// em pending_mutations e aplica quando ela chegar (ordem de chegada não importa).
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
		return nil // unsupported (votos de enquete cifrados, etc.): ficam no bruto
	}
	targetChat := mu.TargetChat
	if targetChat == "" {
		targetChat = pm.Info.ChatJID
	}
	if !pm.Info.IsGroup {
		targetChat = t.canon(targetChat)
	}
	chatID, err := t.ensureChat(targetChat)
	if err != nil {
		return err
	}
	ex, _ := t.findMessage(chatID, mu.TargetID)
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
		// revisão 0 = original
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
		// texto atual = revisão mais recente por edited_ts (edições fora de ordem resolvem-se sozinhas)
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

// setReaction: só aplica se o ts for >= ao guardado (a mais recente ganha).
func (t *txn) setReaction(msgID int64, reactor, emoji string, ts int64) error {
	if reactor == "" {
		return nil
	}
	_, err := t.Exec(`INSERT INTO reactions (message_id, reactor_jid, emoji, ts) VALUES (?,?,?,?)
		ON CONFLICT(message_id, reactor_jid) DO UPDATE SET emoji=excluded.emoji, ts=excluded.ts WHERE excluded.ts >= reactions.ts`,
		msgID, reactor, nz(emoji), ts)
	return err
}

// feed: events_feed só para eventos não-históricos.
func (t *txn) feed(kind string, chatID, msgID int64, actor, source string) error {
	if source == "history_sync" {
		return nil
	}
	_, err := t.Exec(`INSERT INTO events_feed (kind, chat_id, message_id, actor_jid, ts) VALUES (?,?,?,?,?)`, kind, chatID, msgID, nz(actor), t.now)
	return err
}

// applyPending aplica as mutações que chegaram antes da mensagem.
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
