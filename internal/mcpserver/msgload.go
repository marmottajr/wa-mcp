package mcpserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"wa-mcp/internal/contract"
)

// nameOfJID: nome conhecido para um JID (conteúdo não confiável — vai sempre para untrusted_content).
const nameSQL = `(SELECT COALESCE(
	(SELECT cn.name FROM jids j JOIN contact_names cn ON cn.identity_id=j.identity_id WHERE j.jid=%[1]s AND cn.source='address_book' ORDER BY cn.last_seen_ts DESC LIMIT 1),
	(SELECT i.display_name FROM jids j JOIN identities i ON i.id=j.identity_id WHERE j.jid=%[1]s)))`

func nameOf(col string) string { return strings.ReplaceAll(nameSQL, "%[1]s", col) }

// Nome do chat: grupos usam o nome do grupo; DMs usam o nome da pessoa (agenda > comercial > push),
// e só então o nome que o histórico trouxe para o chat.
var chatNameSQL = `(CASE WHEN c.type='dm' THEN COALESCE(` + nameOf("c.jid") + `, c.name) ELSE COALESCE(c.name, ` + nameOf("c.jid") + `) END)`

type loadOpts struct {
	revisions bool
}

// loadMessages devolve as mensagens pela ordem dos ids pedidos (ids inexistentes são ignorados).
func loadMessages(ctx context.Context, db *sql.DB, loc *time.Location, ids []int64, o loadOpts) ([]contract.Message, error) {
	out := make([]contract.Message, 0, len(ids))
	for _, id := range ids {
		m, err := loadMessage(ctx, db, loc, id, o)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	return out, nil
}

func loadMessage(ctx context.Context, db *sql.DB, loc *time.Location, id int64, o loadOpts) (*contract.Message, error) {
	var (
		chatJID, chatType, waID, sender, typ                          string
		fromMe, fwd, viewOnce                                         int
		ts                                                            int64
		text, curText, caption, quotedWA, quotedSender, pushName, lpj sql.NullString
		status, revokedBy, chatName, senderName                       sql.NullString
		quotedMsg, eph, editedTS, revokedTS, deletedForMe             sql.NullInt64
	)
	err := db.QueryRowContext(ctx, `SELECT c.jid, c.type, m.wa_message_id, m.sender_jid, m.from_me, m.ts, m.type, m.text, m.current_text, m.caption,
		m.quoted_wa_id, m.quoted_sender_jid, m.quoted_message_id, m.is_forwarded, m.is_view_once, m.ephemeral_seconds, m.push_name_at_time, m.link_preview_json,
		m.status, m.edited_ts, m.revoked_ts, m.revoked_by_jid, m.deleted_for_me_ts, `+chatNameSQL+`, `+nameOf("m.sender_jid")+`
		FROM messages m JOIN chats c ON c.id=m.chat_id WHERE m.id=? AND c.mcp_denied=0`, id).Scan(
		&chatJID, &chatType, &waID, &sender, &fromMe, &ts, &typ, &text, &curText, &caption,
		&quotedWA, &quotedSender, &quotedMsg, &fwd, &viewOnce, &eph, &pushName, &lpj,
		&status, &editedTS, &revokedTS, &revokedBy, &deletedForMe, &chatName, &senderName)
	if err != nil {
		return nil, err
	}
	m := &contract.Message{
		Ref: refOf(id), MessageID: waID, ChatJID: chatJID, IsGroup: chatType == "group" || chatType == "community" || chatType == "community_announce",
		SenderJID: sender, SenderPhone: phoneOf(sender), Type: typ, TS: contract.TS(ts, loc),
		EditedTS: tsPtr(editedTS, loc), RevokedTS: tsPtr(revokedTS, loc), RevokedBy: ns(revokedBy),
		Flags: contract.MessageFlags{FromMe: fromMe == 1, Edited: editedTS.Valid, Revoked: revokedTS.Valid, ViewOnce: viewOnce == 1,
			Ephemeral: eph.Valid && eph.Int64 > 0, Forwarded: fwd == 1, DeletedForMe: deletedForMe.Valid},
		Untrusted: contract.MessageUntrusted{ChatName: ns(chatName), SenderName: ns(senderName), PushName: ns(pushName), Caption: ns(caption)},
	}
	if fromMe == 1 {
		m.Status = ns(status)
	}
	m.Untrusted.Text = ns(curText)
	if m.Untrusted.Text == "" {
		m.Untrusted.Text = ns(text)
	}
	if o.revisions && text.Valid && curText.Valid && text.String != curText.String {
		m.Untrusted.OriginalText = text.String
	}
	if lpj.Valid && lpj.String != "" {
		var lp contract.LinkPreview
		if json.Unmarshal([]byte(lpj.String), &lp) == nil && (lp.Title != "" || lp.URL != "" || lp.Description != "") {
			m.Untrusted.LinkPreview = &lp
		}
	}
	// citação
	if quotedWA.Valid && quotedWA.String != "" {
		q := &contract.QuotedMeta{MessageID: quotedWA.String, SenderJID: ns(quotedSender)}
		qu := &contract.QuotedUntrusted{}
		if quotedMsg.Valid {
			var qt, qtext, qcap sql.NullString
			if db.QueryRowContext(ctx, `SELECT m.type, COALESCE(m.current_text, m.text), m.caption FROM messages m JOIN chats c ON c.id=m.chat_id WHERE m.id=? AND c.mcp_denied=0`, quotedMsg.Int64).
				Scan(&qt, &qtext, &qcap) == nil {
				q.Ref, q.Type = refOf(quotedMsg.Int64), ns(qt)
				s := ns(qtext)
				if s == "" {
					s = ns(qcap)
				}
				if qt.String == "audio" || qt.String == "ptt" {
					var tr string
					var dur sql.NullFloat64
					_ = db.QueryRowContext(ctx, `SELECT mt.text, mm.duration_s FROM message_media mm LEFT JOIN media_text mt ON mt.media_sha256=mm.media_sha256 WHERE mm.message_id=? ORDER BY mt.created_ts LIMIT 1`, quotedMsg.Int64).Scan(&tr, &dur)
					if tr != "" {
						var d *float64
						if dur.Valid && dur.Float64 > 0 {
							f := dur.Float64
							d = &f
						}
						s = contract.FormatAudioTranscript(tr, d)
					}
				}
				qu.TextSnippet = snippetCut(s, 160)
			}
		}
		if q.SenderJID != "" {
			var n sql.NullString
			_ = db.QueryRowContext(ctx, `SELECT `+nameOf("?1"), q.SenderJID).Scan(&n)
			qu.SenderName = ns(n)
		}
		m.Quoted = q
		if qu.TextSnippet != "" || qu.SenderName != "" {
			m.Untrusted.Quoted = qu
		}
	}
	// menções
	if rows, err := db.QueryContext(ctx, `SELECT jid FROM message_mentions WHERE message_id=? ORDER BY jid`, id); err == nil {
		for rows.Next() {
			var j string
			if rows.Scan(&j) == nil {
				m.Mentions = append(m.Mentions, j)
			}
		}
		rows.Close()
	}
	// média
	if md, fileName, tr, err := loadMedia(ctx, db, id); err == nil && md != nil {
		m.Media = md
		m.Untrusted.FileName = fileName
		if tr != "" {
			m.HasTranscription = true
			m.Untrusted.Transcription = contract.FormatAudioTranscript(tr, md.DurationS)
		}
	}
	// localização
	var lat, lon sql.NullFloat64
	var lname, laddr sql.NullString
	if db.QueryRowContext(ctx, `SELECT latitude, longitude, name, address FROM message_locations WHERE message_id=?`, id).Scan(&lat, &lon, &lname, &laddr) == nil {
		m.LatLon = &[2]float64{lat.Float64, lon.Float64}
		if lname.String != "" || laddr.String != "" {
			m.Untrusted.Location = &contract.LocationUntrusted{Name: lname.String, Address: laddr.String}
		}
	}
	// contactos (vCards)
	if rows, err := db.QueryContext(ctx, `SELECT display_name, vcard FROM message_contacts WHERE message_id=? ORDER BY id`, id); err == nil {
		for rows.Next() {
			var n sql.NullString
			var v string
			if rows.Scan(&n, &v) == nil {
				m.Untrusted.Contacts = append(m.Untrusted.Contacts, contract.ContactCard{Name: n.String, VCard: v})
			}
		}
		rows.Close()
	}
	// enquete
	var pq, popts string
	if db.QueryRowContext(ctx, `SELECT question, options_json FROM polls WHERE message_id=?`, id).Scan(&pq, &popts) == nil {
		p := &contract.PollUntrusted{Question: pq}
		_ = json.Unmarshal([]byte(popts), &p.Options)
		m.Untrusted.Poll = p
	}
	// reações (atuais; emoji vazio = removida)
	if rows, err := db.QueryContext(ctx, `SELECT emoji, reactor_jid FROM reactions WHERE message_id=? AND emoji IS NOT NULL AND emoji<>'' ORDER BY ts`, id); err == nil {
		idx := map[string]int{}
		for rows.Next() {
			var e, j string
			if rows.Scan(&e, &j) != nil {
				continue
			}
			i, ok := idx[e]
			if !ok {
				i = len(m.Reactions)
				idx[e] = i
				m.Reactions = append(m.Reactions, contract.Reaction{Emoji: e})
			}
			m.Reactions[i].Count++
			m.Reactions[i].By = append(m.Reactions[i].By, j)
		}
		rows.Close()
	}
	return m, nil
}

// loadMedia: metadados técnicos + nome do ficheiro (não confiável) + transcrição (não confiável).
func loadMedia(ctx context.Context, db *sql.DB, msgID int64) (*contract.MediaMeta, string, string, error) {
	var kind, dstate string
	var mime, fname, sha, jobState sql.NullString
	var size, dur, w, h sql.NullInt64
	err := db.QueryRowContext(ctx, `SELECT mm.kind, mm.mimetype, mm.file_name, mm.file_length, mm.duration_s, mm.width, mm.height, mm.media_sha256, mm.download_state,
		(SELECT dj.state FROM download_jobs dj WHERE dj.message_media_id=mm.id)
		FROM message_media mm WHERE mm.message_id=?`, msgID).Scan(&kind, &mime, &fname, &size, &dur, &w, &h, &sha, &dstate, &jobState)
	if err == sql.ErrNoRows {
		return nil, "", "", nil
	}
	if err != nil {
		return nil, "", "", err
	}
	md := &contract.MediaMeta{Kind: kind, MIME: ns(mime), SizeBytes: size.Int64, State: mediaState(dstate, ns(jobState)), SHA256: ns(sha)}
	if dur.Valid && dur.Int64 > 0 {
		f := float64(dur.Int64)
		md.DurationS = &f
	}
	if w.Valid && w.Int64 > 0 {
		x := int(w.Int64)
		md.Width = &x
	}
	if h.Valid && h.Int64 > 0 {
		x := int(h.Int64)
		md.Height = &x
	}
	var tr string
	if sha.Valid {
		_ = db.QueryRowContext(ctx, `SELECT text FROM media_text WHERE media_sha256=? ORDER BY created_ts LIMIT 1`, sha.String).Scan(&tr)
	}
	return md, ns(fname), tr, nil
}

// mediaState: estado exposto (§2.1): ready|downloading|pending|expired|failed|not_available.
func mediaState(dl, job string) string {
	switch dl {
	case "done":
		return "ready"
	case "expired", "failed", "not_available":
		return dl
	}
	switch job {
	case "running", "retry_requested":
		return "downloading"
	case "expired":
		return "expired"
	case "failed":
		return "failed"
	}
	return "pending"
}

func snippetCut(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
