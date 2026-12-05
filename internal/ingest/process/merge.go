package process

import "strings"

// addMapping regista LID↔PN. Se é novo, funde imediatamente o que existia com o LID no número
// (chats, remetentes, reações, recibos, participantes, identidades).
func (t *txn) addMapping(lid, pn, source string) error {
	if !strings.HasSuffix(lid, "@lid") || !strings.HasSuffix(pn, "@s.whatsapp.net") {
		return nil
	}
	if t.p.OwnLID != "" && lid == t.p.OwnLID {
		pn = t.p.OwnPN
	}
	r, err := t.Exec(`INSERT OR IGNORE INTO lid_pn_map (lid_jid, pn_jid, source, observed_ts) VALUES (?,?,?,?)`, lid, pn, source, t.now)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return nil
	}
	// só funde se este é o mapeamento canónico do LID (o mais antigo)
	if t.canon(lid) != pn {
		return nil
	}
	return t.merge(lid, pn)
}

func (t *txn) merge(lid, pn string) error {
	pnIdn, err := t.ensureJID(pn)
	if err != nil {
		return err
	}
	// identidades
	if lidIdn, ok, _ := t.i64(`SELECT identity_id FROM jids WHERE jid=?`, lid); ok && lidIdn != pnIdn && pnIdn != 0 {
		if _, err := t.Exec(`INSERT OR IGNORE INTO contact_names (identity_id, source, name, first_seen_ts, last_seen_ts)
			SELECT ?, source, name, first_seen_ts, last_seen_ts FROM contact_names WHERE identity_id=?`, pnIdn, lidIdn); err != nil {
			return err
		}
		if _, err := t.Exec(`DELETE FROM contact_names WHERE identity_id=?`, lidIdn); err != nil {
			return err
		}
		if _, err := t.Exec(`UPDATE identities SET display_name=COALESCE(display_name, (SELECT display_name FROM identities WHERE id=?)) WHERE id=?`, lidIdn, pnIdn); err != nil {
			return err
		}
		if _, err := t.Exec(`UPDATE jids SET identity_id=? WHERE identity_id=?`, pnIdn, lidIdn); err != nil {
			return err
		}
		if _, err := t.Exec(`DELETE FROM identities WHERE id=?`, lidIdn); err != nil {
			return err
		}
	}
	// chat DM do LID
	lidChat, hasLid, _ := t.i64(`SELECT id FROM chats WHERE jid=?`, lid)
	if hasLid {
		pnChat, hasPN, _ := t.i64(`SELECT id FROM chats WHERE jid=?`, pn)
		if !hasPN {
			if _, err := t.Exec(`UPDATE chats SET jid=?, updated_ts=? WHERE id=?`, pn, t.now, lidChat); err != nil {
				return err
			}
		} else {
			if err := t.moveChat(lidChat, pnChat); err != nil {
				return err
			}
		}
	}
	// remetente LID em qualquer chat (grupos): apagar duplicados que já existam com o PN, mover o resto
	if err := t.dropDuplicatesSender(lid, pn); err != nil {
		return err
	}
	if _, err := t.Exec(`UPDATE messages SET sender_jid=?, sender_alt_jid=COALESCE(sender_alt_jid, ?) WHERE sender_jid=?`, pn, lid, lid); err != nil {
		return err
	}
	if _, err := t.Exec(`UPDATE messages SET quoted_sender_jid=? WHERE quoted_sender_jid=?`, pn, lid); err != nil {
		return err
	}
	if _, err := t.Exec(`UPDATE OR IGNORE message_mentions SET jid=? WHERE jid=?`, pn, lid); err != nil {
		return err
	}
	if _, err := t.Exec(`DELETE FROM message_mentions WHERE jid=?`, lid); err != nil {
		return err
	}
	// reações: a mais recente ganha
	if _, err := t.Exec(`DELETE FROM reactions WHERE reactor_jid=? AND EXISTS (SELECT 1 FROM reactions r2 WHERE r2.message_id=reactions.message_id AND r2.reactor_jid=? AND r2.ts >= reactions.ts)`, lid, pn); err != nil {
		return err
	}
	if _, err := t.Exec(`DELETE FROM reactions WHERE reactor_jid=? AND EXISTS (SELECT 1 FROM reactions r2 WHERE r2.message_id=reactions.message_id AND r2.reactor_jid=?)`, pn, lid); err != nil {
		return err
	}
	if _, err := t.Exec(`UPDATE reactions SET reactor_jid=? WHERE reactor_jid=?`, pn, lid); err != nil {
		return err
	}
	if _, err := t.Exec(`UPDATE OR IGNORE receipts SET jid=? WHERE jid=?`, pn, lid); err != nil {
		return err
	}
	if _, err := t.Exec(`DELETE FROM receipts WHERE jid=?`, lid); err != nil {
		return err
	}
	if _, err := t.Exec(`UPDATE OR IGNORE chat_participants SET jid=? WHERE jid=?`, pn, lid); err != nil {
		return err
	}
	if _, err := t.Exec(`DELETE FROM chat_participants WHERE jid=?`, lid); err != nil {
		return err
	}
	if _, err := t.Exec(`UPDATE events_feed SET actor_jid=? WHERE actor_jid=?`, pn, lid); err != nil {
		return err
	}
	// mutações pendentes dirigidas ao chat LID
	_, err = t.Exec(`UPDATE pending_mutations SET target_chat_jid=? WHERE target_chat_jid=?`, pn, lid)
	if err != nil {
		return err
	}
	// pendentes que agora encontram a mensagem
	rows, err := t.Query(`SELECT DISTINCT target_wa_id FROM pending_mutations WHERE target_chat_jid=?`, pn)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		ids = append(ids, s)
	}
	rows.Close()
	for _, id := range ids {
		if err := t.applyPending(pn, id); err != nil {
			return err
		}
	}
	return nil
}

// dropDuplicatesSender: mensagens com remetente LID que já existem com o remetente PN no mesmo chat.
func (t *txn) dropDuplicatesSender(lid, pn string) error {
	rows, err := t.Query(`SELECT m.id, m2.id FROM messages m JOIN messages m2 ON m2.chat_id=m.chat_id AND m2.wa_message_id=m.wa_message_id AND m2.sender_jid=?
		WHERE m.sender_jid=?`, pn, lid)
	if err != nil {
		return err
	}
	type pair struct{ drop, keep int64 }
	var list []pair
	for rows.Next() {
		var p pair
		_ = rows.Scan(&p.drop, &p.keep)
		list = append(list, p)
	}
	rows.Close()
	for _, p := range list {
		if err := t.deleteMessage(p.drop, p.keep); err != nil {
			return err
		}
	}
	return nil
}

// moveChat funde o chat `from` (LID) no `to` (PN).
func (t *txn) moveChat(from, to int64) error {
	// duplicados (mesmo wa id nos dois chats): fica a do chat PN
	rows, err := t.Query(`SELECT m.id, m2.id FROM messages m JOIN messages m2 ON m2.chat_id=? AND m2.wa_message_id=m.wa_message_id WHERE m.chat_id=?`, to, from)
	if err != nil {
		return err
	}
	type pair struct{ drop, keep int64 }
	var list []pair
	for rows.Next() {
		var p pair
		_ = rows.Scan(&p.drop, &p.keep)
		list = append(list, p)
	}
	rows.Close()
	for _, p := range list {
		if err := t.deleteMessage(p.drop, p.keep); err != nil {
			return err
		}
	}
	stmts := []string{
		`UPDATE messages SET chat_id=?1 WHERE chat_id=?2`,
		`UPDATE events_feed SET chat_id=?1 WHERE chat_id=?2`,
		`UPDATE OR IGNORE chat_participants SET chat_id=?1 WHERE chat_id=?2`,
		`DELETE FROM chat_participants WHERE chat_id=?2`,
		`UPDATE chats SET
			name=COALESCE(name, (SELECT name FROM chats WHERE id=?2)),
			is_archived=MAX(is_archived, (SELECT is_archived FROM chats WHERE id=?2)),
			is_pinned=MAX(is_pinned, (SELECT is_pinned FROM chats WHERE id=?2)),
			mcp_denied=MAX(mcp_denied, (SELECT mcp_denied FROM chats WHERE id=?2)),
			send_blocked=MAX(send_blocked, (SELECT send_blocked FROM chats WHERE id=?2)),
			last_message_ts=(SELECT MAX(ts) FROM messages WHERE chat_id=?1),
			last_message_id=(SELECT id FROM messages WHERE chat_id=?1 ORDER BY ts DESC, id DESC LIMIT 1)
			WHERE id=?1`,
		`DELETE FROM chats WHERE id=?2`,
	}
	for _, s := range stmts {
		if _, err := t.Exec(s, to, from); err != nil {
			return err
		}
	}
	return nil
}

// deleteMessage remove uma cópia duplicada (os filhos úteis passam para `keep`).
func (t *txn) deleteMessage(id, keep int64) error {
	stmts := []string{
		`UPDATE OR IGNORE reactions SET message_id=?2 WHERE message_id=?1`,
		`DELETE FROM reactions WHERE message_id=?1`,
		`UPDATE OR IGNORE receipts SET message_id=?2 WHERE message_id=?1`,
		`DELETE FROM receipts WHERE message_id=?1`,
		`DELETE FROM message_mentions WHERE message_id=?1`,
		`UPDATE OR IGNORE message_revisions SET message_id=?2 WHERE message_id=?1 AND NOT EXISTS (SELECT 1 FROM message_revisions WHERE message_id=?2)`,
		`DELETE FROM message_revisions WHERE message_id=?1`,
		`DELETE FROM message_locations WHERE message_id=?1`,
		`DELETE FROM message_contacts WHERE message_id=?1`,
		`DELETE FROM poll_votes WHERE poll_message_id=?1`,
		`DELETE FROM polls WHERE message_id=?1`,
		`DELETE FROM download_jobs WHERE message_media_id IN (SELECT id FROM message_media WHERE message_id=?1)`,
		`UPDATE media_files SET ref_count=MAX(ref_count-1,0) WHERE sha256=(SELECT media_sha256 FROM message_media WHERE message_id=?1)`,
		`DELETE FROM message_media WHERE message_id=?1`,
		`DELETE FROM transcription_jobs WHERE message_id=?1`,
		`UPDATE webhook_outbox SET message_id=?2 WHERE message_id=?1`,
		`UPDATE events_feed SET message_id=?2 WHERE message_id=?1`,
		`UPDATE messages SET quoted_message_id=?2 WHERE quoted_message_id=?1`,
		`UPDATE outbox SET message_id=?2 WHERE message_id=?1`,
		`UPDATE send_audit SET message_id=?2 WHERE message_id=?1`,
		`UPDATE chats SET last_message_id=?2 WHERE last_message_id=?1`,
		`DELETE FROM messages_fts WHERE rowid=?1`,
		`DELETE FROM messages WHERE id=?1`,
	}
	for _, s := range stmts {
		if _, err := t.Exec(s, id, keep); err != nil {
			return err
		}
	}
	return nil
}
