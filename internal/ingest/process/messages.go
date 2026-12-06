package process

import (
	"encoding/hex"
	"encoding/json"
	"strings"

	"wa-mcp/internal/wa"
)

var statusRank = map[string]int{"": 0, "pending": 1, "server_ack": 2, "delivered": 3, "read": 4, "played": 5}

// applyParsed aplica uma mensagem ou mutação descodificada.
func (t *txn) applyParsed(pm *wa.Parsed, source string) error {
	if pm == nil || t.excluded(pm.Info.ChatJID) {
		return nil
	}
	t.learnAlt(pm.Info)
	if pm.Mut != nil {
		return t.applyMutation(pm)
	}
	if pm.Msg == nil {
		return nil
	}
	_, _, err := t.upsertMessage(pm.Info, pm.Msg, source)
	return err
}

// learnAlt regista mapeamentos LID↔PN vistos nos metadados da mensagem.
func (t *txn) learnAlt(i wa.MsgInfo) {
	pair := func(a, b string) {
		if a == "" || b == "" {
			return
		}
		if strings.HasSuffix(a, "@lid") && strings.HasSuffix(b, "@s.whatsapp.net") {
			_ = t.addMapping(a, b, "message")
		} else if strings.HasSuffix(b, "@lid") && strings.HasSuffix(a, "@s.whatsapp.net") {
			_ = t.addMapping(b, a, "message")
		}
	}
	pair(i.SenderJID, i.SenderAltJID)
	if !i.IsGroup {
		pair(i.ChatJID, i.ChatAltJID)
	}
}

type existing struct {
	id          int64
	typ         string
	revoked     bool
	status      string
	placeholder bool // criada a partir de uma edição sem original
}

func (t *txn) findMessage(chatID int64, waID string) (*existing, error) {
	var e existing
	var st, sys *string
	var rts *int64
	err := t.QueryRow(`SELECT id, type, revoked_ts, status, system_event_json FROM messages WHERE chat_id=? AND wa_message_id=? ORDER BY id LIMIT 1`, chatID, waID).Scan(&e.id, &e.typ, &rts, &st, &sys)
	if err != nil {
		return nil, nil //nolint:nilerr // sem linhas
	}
	e.placeholder = sys != nil && *sys == placeholderJSON
	e.revoked = rts != nil
	if st != nil {
		e.status = *st
	}
	return &e, nil
}

// upsertMessage insere (ou funde) a mensagem pela chave natural. Devolve (id, inserida).
func (t *txn) upsertMessage(info wa.MsgInfo, m *wa.Message, source string) (int64, bool, error) {
	chatJID := info.ChatJID
	if !info.IsGroup {
		chatJID = t.canon(chatJID)
	}
	chatID, err := t.ensureChat(chatJID)
	if err != nil {
		return 0, false, err
	}
	sender := t.canon(info.SenderJID)
	alt := info.SenderAltJID
	if sender != info.SenderJID {
		alt = info.SenderJID
	}
	if _, err := t.ensureJID(sender); err != nil {
		return 0, false, err
	}
	tsMS := info.TS.UnixMilli()
	ex, _ := t.findMessage(chatID, info.WAMessageID)
	if ex != nil {
		return ex.id, false, t.mergeMessage(ex, info, m, source, tsMS)
	}
	sentVia := any(nil)
	var dev any
	if info.FromMe {
		dev = info.SenderDevice
		sentVia = "phone"
		if info.SenderDevice > 0 {
			sentVia = "other_device"
		}
		if info.SentVia != "" {
			sentVia = info.SentVia
		}
	}
	var quotedID, quotedSnap any
	if m.QuotedID != "" {
		if q, _ := t.findMessage(chatID, m.QuotedID); q != nil {
			quotedID = q.id
		} else if len(m.QuotedSnapshot) > 0 {
			quotedSnap = m.QuotedSnapshot
		}
	}
	var revokedTS, revokedBy any
	if m.Revoked {
		revokedTS = tsMS
	}
	var eph any
	if m.EphemeralSeconds != 0 {
		eph = m.EphemeralSeconds
	}
	var rawID any
	if t.rawID > 0 {
		rawID = t.rawID
	}
	r, err := t.Exec(`INSERT INTO messages (chat_id, wa_message_id, sender_jid, sender_alt_jid, from_me, sent_from_device, sent_via, ts, type,
		text, current_text, caption, quoted_wa_id, quoted_sender_jid, quoted_message_id, quoted_snapshot, is_forwarded, forwarding_score,
		is_view_once, ephemeral_seconds, is_broadcast, push_name_at_time, link_preview_json, system_event_json, status, revoked_ts, revoked_by_jid,
		starred, source, raw_event_id, created_ts, updated_ts)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		chatID, info.WAMessageID, sender, nz(alt), b2i(info.FromMe), dev, sentVia, tsMS, m.Type,
		nz(m.Text), nz(m.Text), nz(m.Caption), nz(m.QuotedID), nz(t.canon(m.QuotedSender)), quotedID, quotedSnap, b2i(m.IsForwarded), nzInt(m.ForwardingScore),
		b2i(m.IsViewOnce), eph, b2i(info.IsBroadcast), nz(info.PushName), nz(m.LinkPreviewJSON), nz(m.SystemEventJSON), nz(m.Status), revokedTS, revokedBy,
		b2i(m.Starred), source, rawID, t.now, t.now)
	if err != nil {
		return 0, false, err
	}
	id, _ := r.LastInsertId()
	t.p.Metrics.add(func(x *Metrics) { x.MsgInserted++ })
	if err := t.insertChildren(id, chatID, chatJID, sender, info, m, source, tsMS); err != nil {
		return id, true, err
	}
	// citações que chegaram antes desta mensagem
	if _, err := t.Exec(`UPDATE messages SET quoted_message_id=?, quoted_snapshot=NULL WHERE chat_id=? AND quoted_wa_id=? AND quoted_message_id IS NULL`, id, chatID, info.WAMessageID); err != nil {
		return id, true, err
	}
	return id, true, t.applyPending(chatJID, info.WAMessageID)
}

func nzInt(v int) any {
	if v == 0 {
		return nil
	}
	return v
}

func (t *txn) insertChildren(id, chatID int64, chatJID, sender string, info wa.MsgInfo, m *wa.Message, source string, tsMS int64) error {
	for _, mj := range m.Mentions {
		if _, err := t.Exec(`INSERT OR IGNORE INTO message_mentions (message_id, jid) VALUES (?,?)`, id, t.canon(mj)); err != nil {
			return err
		}
	}
	if l := m.Location; l != nil {
		if _, err := t.Exec(`INSERT OR REPLACE INTO message_locations (message_id, latitude, longitude, accuracy_m, name, address, url, is_live) VALUES (?,?,?,?,?,?,?,?)`,
			id, l.Lat, l.Lon, l.AccuracyM, nz(l.Name), nz(l.Address), nz(l.URL), b2i(l.IsLive)); err != nil {
			return err
		}
	}
	for _, c := range m.Contacts {
		if _, err := t.Exec(`INSERT INTO message_contacts (message_id, display_name, vcard) VALUES (?,?,?)`, id, nz(c.DisplayName), c.VCard); err != nil {
			return err
		}
	}
	if pl := m.Poll; pl != nil {
		opts := make([]map[string]string, 0, len(pl.Options))
		for _, o := range pl.Options {
			opts = append(opts, map[string]string{"name": o})
		}
		b, _ := json.Marshal(opts)
		if _, err := t.Exec(`INSERT OR REPLACE INTO polls (message_id, question, options_json, selectable_count) VALUES (?,?,?,?)`, id, pl.Question, string(b), pl.SelectableCount); err != nil {
			return err
		}
	}
	for _, r := range m.Reactions {
		if err := t.setReaction(id, t.canon(r.ReactorJID), r.Emoji, r.TS.UnixMilli()); err != nil {
			return err
		}
	}
	mediaDone := false
	if md := m.Media; md != nil {
		var err error
		if mediaDone, err = t.insertMedia(id, md, source, tsMS); err != nil {
			return err
		}
	}
	if err := t.ftsIndex(id); err != nil {
		return err
	}
	if _, err := t.Exec(`UPDATE chats SET last_message_ts=?, last_message_id=?, updated_ts=? WHERE id=? AND (last_message_ts IS NULL OR last_message_ts <= ?)`,
		tsMS, id, t.now, chatID, tsMS); err != nil {
		return err
	}
	if source == "history_sync" {
		return nil
	}
	if _, err := t.Exec(`INSERT INTO events_feed (kind, chat_id, message_id, actor_jid, ts) VALUES ('message_new',?,?,?,?)`, chatID, id, sender, t.now); err != nil {
		return err
	}
	isAudio := m.Type == "audio" || m.Type == "ptt"
	// Recebidos e enviados (from_me): todos os audios/PTT novos entram na fila assim que a media estiver pronta.
	transcribe := t.p.Opt.TranscribeEnabled && isAudio && m.Media != nil
	if transcribe {
		state := "waiting_media"
		if mediaDone {
			state = "queued"
		}
		if _, err := t.Exec(`INSERT OR IGNORE INTO transcription_jobs (message_id, media_sha256, state, priority, next_attempt_ts, created_ts, updated_ts)
			VALUES (?, (SELECT media_sha256 FROM message_media WHERE message_id=?), ?, ?, ?, ?, ?)`, id, id, state, TranscribePriority(t.now, tsMS), t.now, t.now, t.now); err != nil {
			return err
		}
	}
	return t.enqueueWebhook("message_new", id, chatJID, info, m, transcribe)
}

// mergeMessage: a mesma mensagem chegou outra vez (ao vivo + histórico, reentrega, placeholder).
func (t *txn) mergeMessage(ex *existing, info wa.MsgInfo, m *wa.Message, source string, tsMS int64) error {
	t.p.Metrics.add(func(x *Metrics) { x.MsgUpdated++ })
	if ex.placeholder && m.Type != "revoked" && m.Type != "undecryptable" {
		// chegou o original de uma edição: texto original + tipo + média; o texto atual mantém-se
		if _, err := t.Exec(`UPDATE messages SET type=?, text=?, caption=COALESCE(caption, ?), system_event_json=NULL, ts=?, is_view_once=?, is_forwarded=?,
			quoted_wa_id=COALESCE(quoted_wa_id, ?), updated_ts=? WHERE id=?`, m.Type, nz(m.Text), nz(m.Caption), tsMS, b2i(m.IsViewOnce), b2i(m.IsForwarded),
			nz(m.QuotedID), t.now, ex.id); err != nil {
			return err
		}
		if _, err := t.Exec(`UPDATE message_revisions SET text=?, caption=?, edited_ts=? WHERE message_id=? AND rev_no=0`, nz(m.Text), nz(m.Caption), tsMS, ex.id); err != nil {
			return err
		}
		mm := *m
		mm.Reactions = nil
		if err := t.insertChildrenNoHooks(ex.id, &mm, source, tsMS); err != nil {
			return err
		}
	} else if (ex.typ == "revoked" || ex.typ == "undecryptable") && m.Type != "revoked" && m.Type != "undecryptable" {
		// o conteúdo chegou depois do placeholder (ex.: histórico só tinha o stub)
		if _, err := t.Exec(`UPDATE messages SET type=?, text=?, current_text=COALESCE(current_text, ?), caption=?, link_preview_json=?, system_event_json=?,
			is_view_once=?, is_forwarded=?, updated_ts=? WHERE id=?`, m.Type, nz(m.Text), nz(m.Text), nz(m.Caption), nz(m.LinkPreviewJSON), nz(m.SystemEventJSON),
			b2i(m.IsViewOnce), b2i(m.IsForwarded), t.now, ex.id); err != nil {
			return err
		}
		var chatID int64
		var chatJID, sender string
		_ = t.QueryRow(`SELECT m.chat_id, c.jid, m.sender_jid FROM messages m JOIN chats c ON c.id=m.chat_id WHERE m.id=?`, ex.id).Scan(&chatID, &chatJID, &sender)
		mm := *m
		mm.Reactions = nil
		if err := t.insertChildrenNoHooks(ex.id, &mm, source, tsMS); err != nil {
			return err
		}
	}
	if m.Revoked && !ex.revoked {
		if _, err := t.Exec(`UPDATE messages SET revoked_ts=?, updated_ts=? WHERE id=? AND revoked_ts IS NULL`, tsMS, t.now, ex.id); err != nil {
			return err
		}
	}
	if statusRank[m.Status] > statusRank[ex.status] {
		if _, err := t.Exec(`UPDATE messages SET status=? WHERE id=?`, m.Status, ex.id); err != nil {
			return err
		}
	}
	if source == "history_sync" {
		if _, err := t.Exec(`UPDATE messages SET starred=? WHERE id=?`, b2i(m.Starred), ex.id); err != nil {
			return err
		}
	}
	for _, r := range m.Reactions {
		if err := t.setReaction(ex.id, t.canon(r.ReactorJID), r.Emoji, r.TS.UnixMilli()); err != nil {
			return err
		}
	}
	return nil
}

// insertChildrenNoHooks: filhos de dados sem feed/webhook (preenchimento tardio de placeholder).
func (t *txn) insertChildrenNoHooks(id int64, m *wa.Message, source string, tsMS int64) error {
	for _, mj := range m.Mentions {
		if _, err := t.Exec(`INSERT OR IGNORE INTO message_mentions (message_id, jid) VALUES (?,?)`, id, t.canon(mj)); err != nil {
			return err
		}
	}
	if m.Media != nil {
		if n, _, _ := t.i64(`SELECT COUNT(*) FROM message_media WHERE message_id=?`, id); n == 0 {
			if _, err := t.insertMedia(id, m.Media, source, tsMS); err != nil {
				return err
			}
		}
	}
	return t.ftsIndex(id)
}

// insertMedia cria message_media + download_jobs. Devolve true se a média já está no CAS.
func (t *txn) insertMedia(id int64, md *wa.Media, source string, tsMS int64) (bool, error) {
	sha := ""
	if len(md.FileSHA256) == 32 {
		sha = hex.EncodeToString(md.FileSHA256)
	}
	state := "pending"
	var mediaSHA any
	if sha != "" {
		if _, ok, _ := t.str(`SELECT sha256 FROM media_files WHERE sha256=?`, sha); ok {
			state, mediaSHA = "done", sha
		}
	}
	if md.DirectPath == "" || len(md.MediaKey) == 0 {
		if state != "done" {
			state = "not_available"
		}
	}
	var encSHA any
	if len(md.FileEncSHA256) > 0 {
		encSHA = hex.EncodeToString(md.FileEncSHA256)
	}
	r, err := t.Exec(`INSERT INTO message_media (message_id, kind, mimetype, file_name, file_length, file_sha256, file_enc_sha256, media_key, direct_path,
		media_key_ts, width, height, duration_s, page_count, waveform, is_animated, jpeg_thumbnail, media_sha256, download_state)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, md.Kind, nz(md.Mimetype), nz(md.FileName), md.FileLength, nz(sha), encSHA, md.MediaKey, nz(md.DirectPath),
		nzInt64(md.MediaKeyTS), nzInt(md.Width), nzInt(md.Height), nzInt(md.DurationS), nzInt(md.PageCount), nilIfEmpty(md.Waveform), b2i(md.IsAnimated), nilIfEmpty(md.Thumbnail), mediaSHA, state)
	if err != nil {
		return false, err
	}
	mmID, _ := r.LastInsertId()
	if state == "done" {
		if _, err := t.Exec(`UPDATE media_files SET ref_count=ref_count+1 WHERE sha256=?`, sha); err != nil {
			return true, err
		}
	}
	jobState := map[string]string{"pending": "queued", "done": "done", "not_available": "failed"}[state]
	prio := 1
	if source == "history_sync" {
		prio = 8
		if t.now-tsMS < 90*24*3600*1000 {
			prio = 5
		}
	}
	var lastErr any
	if state == "not_available" {
		lastErr = "sem referência de download"
	}
	_, err = t.Exec(`INSERT INTO download_jobs (message_media_id, state, priority, next_attempt_ts, last_error, created_ts, updated_ts) VALUES (?,?,?,?,?,?,?)`,
		mmID, jobState, prio, t.now, lastErr, t.now, t.now)
	return state == "done", err
}

func nzInt64(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

func nilIfEmpty(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}

// ftsIndex (re)indexa a mensagem: body = texto atual + legenda + nome do ficheiro + transcrição.
func (t *txn) ftsIndex(id int64) error {
	var body, sender, chat string
	err := t.QueryRow(`SELECT trim(COALESCE(m.current_text,'') || ' ' || COALESCE(m.caption,'') || ' ' || COALESCE(mm.file_name,'') || ' ' ||
			COALESCE((SELECT mt.text FROM media_text mt WHERE mt.media_sha256 = mm.media_sha256 ORDER BY mt.created_ts LIMIT 1),'')),
		COALESCE((SELECT i.display_name FROM jids j JOIN identities i ON i.id=j.identity_id WHERE j.jid=m.sender_jid), m.push_name_at_time, ''),
		CASE WHEN c.type='dm' THEN COALESCE((SELECT i.display_name FROM jids j JOIN identities i ON i.id=j.identity_id WHERE j.jid=c.jid), c.name, '') ELSE COALESCE(c.name,'') END
		FROM messages m JOIN chats c ON c.id=m.chat_id LEFT JOIN message_media mm ON mm.message_id=m.id WHERE m.id=?`, id).Scan(&body, &sender, &chat)
	if err != nil {
		return err
	}
	if _, err := t.Exec(`DELETE FROM messages_fts WHERE rowid=?`, id); err != nil {
		return err
	}
	if body == "" && sender == "" && chat == "" {
		return nil
	}
	_, err = t.Exec(`INSERT INTO messages_fts (rowid, body, sender_name, chat_name) VALUES (?,?,?,?)`, id, body, sender, chat)
	return err
}

// Prioridades da fila de transcrição (transcription_jobs.priority); menor = primeiro.
const (
	PrioLive     = 0 // mensagem recebida em tempo real
	PrioOnDemand = 1 // pedida por get_transcription (alguém está à espera)
	PrioBackfill = 2 // mensagem antiga entregue tarde (sessão em baixo, reentrega)

	// LiveWindowMS: uma mensagem com mais do que isto entre o seu timestamp e a ingestão já não é "em tempo real".
	LiveWindowMS = 30 * 60 * 1000
)

// TranscribePriority decide a prioridade de um áudio acabado de ingerir (nowMS = ingestão, tsMS = hora da mensagem).
func TranscribePriority(nowMS, tsMS int64) int {
	if nowMS-tsMS > LiveWindowMS {
		return PrioBackfill
	}
	return PrioLive
}
