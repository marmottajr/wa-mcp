package process

import (
	"encoding/json"
	"strings"

	"wa-mcp/internal/wa"
)

func (t *txn) applyReceipt(r *wa.Receipt) error {
	if r == nil || t.excluded(r.ChatJID) {
		return nil
	}
	typ := r.Type
	if typ != "delivered" && typ != "read" && typ != "played" {
		return nil
	}
	chat := r.ChatJID
	if !strings.HasSuffix(chat, "@g.us") {
		chat = t.canon(chat)
	}
	chatID, ok, err := t.i64(`SELECT id FROM chats WHERE jid=?`, chat)
	if err != nil || !ok {
		return err
	}
	who := t.canon(r.SenderJID)
	if r.FromMe || who == "" {
		who = t.p.OwnPN
	}
	ts := r.TS.UnixMilli()
	for _, id := range r.IDs {
		var msgID int64
		var fromMe int
		var status *string
		if err := t.QueryRow(`SELECT id, from_me, status FROM messages WHERE chat_id=? AND wa_message_id=? ORDER BY id LIMIT 1`, chatID, id).Scan(&msgID, &fromMe, &status); err != nil {
			continue // recibo de mensagem que não temos (ou ainda não chegou): fica só no bruto
		}
		if _, err := t.Exec(`INSERT OR IGNORE INTO receipts (message_id, jid, type, ts) VALUES (?,?,?,?)`, msgID, who, typ, ts); err != nil {
			return err
		}
		if fromMe == 1 && !r.FromMe {
			cur := ""
			if status != nil {
				cur = *status
			}
			if statusRank[typ] > statusRank[cur] {
				if _, err := t.Exec(`UPDATE messages SET status=?, updated_ts=? WHERE id=?`, typ, t.now, msgID); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (t *txn) applyOther(o *wa.OtherInfo) error {
	switch o.Kind {
	case "contact", "push_name":
		if o.JID == "" || t.excluded(o.JID) {
			return nil
		}
		if o.AltJID != "" {
			if strings.HasSuffix(o.JID, "@lid") {
				_ = t.addMapping(o.JID, o.AltJID, "contact_action")
			} else if strings.HasSuffix(o.AltJID, "@lid") {
				_ = t.addMapping(o.AltJID, o.JID, "contact_action")
			}
		}
		name := o.Name
		if name == "" {
			name = o.FirstName
		}
		if o.Kind == "push_name" {
			return t.addName(t.canon(o.JID), "push_name", name)
		}
		// contacto da agenda: nome novo substitui o antigo; ação vazia = removido da agenda
		return t.setSourceName(t.canon(o.JID), "address_book", name)
	case "group_info":
		if o.JID == "" {
			return nil
		}
		chatID, err := t.ensureChat(o.JID)
		if err != nil {
			return err
		}
		if o.GroupName != nil {
			if _, err := t.Exec(`UPDATE chats SET name=?, updated_ts=? WHERE id=?`, *o.GroupName, t.now, chatID); err != nil {
				return err
			}
		}
		if o.GroupTopic != nil {
			if _, err := t.Exec(`UPDATE chats SET description=?, updated_ts=? WHERE id=?`, nz(*o.GroupTopic), t.now, chatID); err != nil {
				return err
			}
		}
		ts := o.TS.UnixMilli()
		for _, j := range o.Join {
			if err := t.addParticipant(chatID, t.canon(j), "member", ts); err != nil {
				return err
			}
		}
		for _, j := range o.Leave {
			if _, err := t.Exec(`UPDATE chat_participants SET left_ts=? WHERE chat_id=? AND jid=? AND left_ts IS NULL`, ts, chatID, t.canon(j)); err != nil {
				return err
			}
		}
		for _, j := range o.Promote {
			if _, err := t.Exec(`UPDATE chat_participants SET role='admin' WHERE chat_id=? AND jid=? AND left_ts IS NULL`, chatID, t.canon(j)); err != nil {
				return err
			}
		}
		for _, j := range o.Demote {
			if _, err := t.Exec(`UPDATE chat_participants SET role='member' WHERE chat_id=? AND jid=? AND left_ts IS NULL`, chatID, t.canon(j)); err != nil {
				return err
			}
		}
		_, err = t.Exec(`INSERT INTO events_feed (kind, chat_id, ts) VALUES ('chat_update',?,?)`, chatID, t.now)
		return err
	}
	return nil // media_retry é tratado pelo worker de média; picture: Etapa 3
}

func (t *txn) addName(j, source, name string) error {
	if j == "" || name == "" {
		return nil
	}
	idn, err := t.ensureJID(j)
	if err != nil || idn == 0 {
		return err
	}
	if _, err := t.Exec(`INSERT INTO contact_names (identity_id, source, name, first_seen_ts, last_seen_ts) VALUES (?,?,?,?,?)
		ON CONFLICT(identity_id, source, name) DO UPDATE SET last_seen_ts=MAX(last_seen_ts, excluded.last_seen_ts)`, idn, source, name, t.now, t.now); err != nil {
		return err
	}
	return t.recomputeDisplay(idn)
}

// setSourceName fixa o (único) nome de uma fonte "de verdade do telemóvel" — agenda ou nome
// comercial: o nome novo substitui o anterior; nome vazio remove-o (contacto apagado da agenda).
// Só cria a identidade se há nome para guardar; remover nunca cria nada.
func (t *txn) setSourceName(j, source, name string) error {
	if j == "" {
		return nil
	}
	var idn int64
	if name == "" {
		id, ok, _ := t.i64(`SELECT identity_id FROM jids WHERE jid=?`, j)
		if !ok || id == 0 {
			return nil
		}
		idn = id
	} else {
		var err error
		if idn, err = t.ensureJID(j); err != nil || idn == 0 {
			return err
		}
	}
	if _, err := t.Exec(`DELETE FROM contact_names WHERE identity_id=? AND source=? AND name<>?`, idn, source, name); err != nil {
		return err
	}
	if name != "" {
		if _, err := t.Exec(`INSERT INTO contact_names (identity_id, source, name, first_seen_ts, last_seen_ts) VALUES (?,?,?,?,?)
			ON CONFLICT(identity_id, source, name) DO UPDATE SET last_seen_ts=MAX(last_seen_ts, excluded.last_seen_ts)`, idn, source, name, t.now, t.now); err != nil {
			return err
		}
	}
	return t.recomputeDisplay(idn)
}

// nameRank: agenda > nome comercial (verificado/business) > push name > resto.
const nameRankSQL = `CASE source WHEN 'address_book' THEN 0 WHEN 'verified_business' THEN 1 WHEN 'push_name' THEN 2 ELSE 3 END`

// recomputeDisplay recalcula identities.display_name pela precedência acima e, se mudou,
// reindexa o FTS das mensagens dessa identidade (sender_name / chat_name dos DMs).
func (t *txn) recomputeDisplay(idn int64) error {
	if idn == 0 {
		return nil
	}
	old, _, _ := t.str(`SELECT COALESCE(display_name,'') FROM identities WHERE id=?`, idn)
	nw, _, _ := t.str(`SELECT name FROM contact_names WHERE identity_id=? ORDER BY `+nameRankSQL+`, last_seen_ts DESC, id DESC LIMIT 1`, idn)
	if nw == old {
		return nil
	}
	var v any
	if nw != "" {
		v = nw
	}
	if _, err := t.Exec(`UPDATE identities SET display_name=?, updated_ts=? WHERE id=?`, v, t.now, idn); err != nil {
		return err
	}
	return t.reindexIdentity(idn)
}

// reindexIdentity reindexa (FTS) as mensagens enviadas por esta identidade e as do seu DM.
func (t *txn) reindexIdentity(idn int64) error {
	rows, err := t.Query(`SELECT m.id FROM messages m WHERE m.sender_jid IN (SELECT jid FROM jids WHERE identity_id=?1)
		UNION SELECT m.id FROM messages m JOIN chats c ON c.id=m.chat_id WHERE c.type='dm' AND c.jid IN (SELECT jid FROM jids WHERE identity_id=?1)`, idn)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		if err := t.ftsIndex(id); err != nil {
			return err
		}
	}
	return nil
}

// applyContactsSnapshotJSON aplica um lote do estado de contactos da biblioteca (agenda, nome
// comercial, push name e mapeamento LID↔PN). Mapeamentos primeiro (fundem LID e PN numa
// identidade), depois os nomes por identidade: o nome da agenda aplica-se a ambas as formas.
func (t *txn) applyContactsSnapshotJSON(payload []byte) error {
	var snap wa.ContactsSnapshot
	if err := json.Unmarshal(payload, &snap); err != nil {
		return err
	}
	for _, c := range snap.Contacts {
		if c.JID == "" || c.AltJID == "" || t.excluded(c.JID) {
			continue
		}
		if strings.HasSuffix(c.JID, "@lid") {
			_ = t.addMapping(c.JID, c.AltJID, "contact_store")
		} else if strings.HasSuffix(c.AltJID, "@lid") {
			_ = t.addMapping(c.AltJID, c.JID, "contact_store")
		}
	}
	type agg struct{ agenda, business, push string }
	byID := map[string]*agg{}
	var order []string
	for _, c := range snap.Contacts {
		if c.JID == "" || t.excluded(c.JID) {
			continue
		}
		k := t.canon(c.JID)
		g := byID[k]
		if g == nil {
			g = &agg{}
			byID[k] = g
			order = append(order, k)
		}
		ag := c.AgendaName
		if ag == "" {
			ag = c.AgendaFirst
		}
		if ag != "" && g.agenda == "" {
			g.agenda = ag
		}
		if c.BusinessName != "" && g.business == "" {
			g.business = c.BusinessName
		}
		if c.PushName != "" && g.push == "" {
			g.push = c.PushName
		}
	}
	for _, k := range order {
		g := byID[k]
		// agenda: nome → fixa; vazio → remove (só se a identidade já existe)
		if err := t.setSourceName(k, "address_book", g.agenda); err != nil {
			return err
		}
		if g.business != "" {
			if err := t.setSourceName(k, "verified_business", g.business); err != nil {
				return err
			}
		}
		if g.push != "" {
			// push name: só para identidades já conhecidas (não criar estranhos) e sem apagar o histórico de nomes
			if id, ok, _ := t.i64(`SELECT identity_id FROM jids WHERE jid=?`, k); ok && id != 0 {
				n, _, _ := t.i64(`SELECT COUNT(*) FROM contact_names WHERE identity_id=? AND source='push_name'`, id)
				if n == 0 {
					if err := t.addName(k, "push_name", g.push); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func (t *txn) addParticipant(chatID int64, j, role string, joined int64) error {
	if j == "" {
		return nil
	}
	if _, err := t.ensureJID(j); err != nil {
		return err
	}
	if role == "" {
		role = "member"
	}
	n, _, _ := t.i64(`SELECT COUNT(*) FROM chat_participants WHERE chat_id=? AND jid=? AND left_ts IS NULL`, chatID, j)
	if n > 0 {
		_, err := t.Exec(`UPDATE chat_participants SET role=? WHERE chat_id=? AND jid=? AND left_ts IS NULL`, role, chatID, j)
		return err
	}
	_, err := t.Exec(`INSERT OR IGNORE INTO chat_participants (chat_id, jid, role, joined_ts) VALUES (?,?,?,?)`, chatID, j, role, joined)
	return err
}

// applyGroupMetaJSON: metadados pedidos ao servidor pelo worker de grupos (gravados como bruto).
func (t *txn) applyGroupMetaJSON(payload []byte) error {
	var g wa.GroupMeta
	if err := json.Unmarshal(payload, &g); err != nil {
		return err
	}
	if g.JID == "" {
		return nil
	}
	chatID, err := t.ensureChat(g.JID)
	if err != nil {
		return err
	}
	typ := "group"
	if g.IsCommunity {
		typ = "community"
	}
	var eph, created any
	if g.EphemeralSec > 0 {
		eph = g.EphemeralSec
	}
	if g.CreatedTS > 0 {
		created = g.CreatedTS
	}
	if _, err := t.Exec(`UPDATE chats SET type=?, name=COALESCE(?, name), description=?, created_ts=COALESCE(?, created_ts), created_by_jid=COALESCE(?, created_by_jid),
		announce_only=?, ephemeral_seconds=?, parent_community_jid=?, updated_ts=? WHERE id=?`,
		typ, nz(g.Name), nz(g.Topic), created, nz(t.canon(g.CreatorJID)), b2i(g.Announce), eph, nz(g.ParentJID), t.now, chatID); err != nil {
		return err
	}
	present := map[string]bool{}
	for _, p := range g.Participants {
		j := t.canon(p.JID)
		present[j] = true
		if err := t.addParticipant(chatID, j, p.Role, 0); err != nil {
			return err
		}
	}
	// quem já não está: marcar saída
	rows, err := t.Query(`SELECT jid FROM chat_participants WHERE chat_id=? AND left_ts IS NULL`, chatID)
	if err != nil {
		return err
	}
	var gone []string
	for rows.Next() {
		var j string
		_ = rows.Scan(&j)
		if !present[j] {
			gone = append(gone, j)
		}
	}
	rows.Close()
	if len(g.Participants) > 0 {
		for _, j := range gone {
			if _, err := t.Exec(`UPDATE chat_participants SET left_ts=? WHERE chat_id=? AND jid=? AND left_ts IS NULL`, t.now, chatID, j); err != nil {
				return err
			}
		}
	}
	return nil
}

// applyHistory aplica um lote de history sync (cada conversa num savepoint: um erro não perde o lote).
func (t *txn) applyHistory(hb *wa.HistoryBatch) error {
	for _, m := range hb.LIDMappings {
		if err := t.addMapping(m[0], m[1], "history_sync"); err != nil {
			return err
		}
	}
	for _, pn := range hb.PushNames {
		if t.excluded(pn.JID) {
			continue
		}
		if err := t.addName(t.canon(pn.JID), "push_name", pn.Name); err != nil {
			return err
		}
	}
	for i := range hb.Conversations {
		c := &hb.Conversations[i]
		if t.excluded(c.ChatJID) {
			continue
		}
		if _, err := t.Exec(`SAVEPOINT conv`); err != nil {
			return err
		}
		if err := t.applyConversation(c); err != nil {
			t.p.Log.Warn("conversa do histórico com erro", "err", err)
			t.p.Metrics.add(func(x *Metrics) { x.Errors++ })
			if _, err := t.Exec(`ROLLBACK TO conv`); err != nil {
				return err
			}
		}
		if _, err := t.Exec(`RELEASE conv`); err != nil {
			return err
		}
	}
	return nil
}

func (t *txn) applyConversation(c *wa.HistoryConversation) error {
	isGroup := strings.HasSuffix(c.ChatJID, "@g.us")
	if !isGroup && c.ChatAltJID != "" {
		if strings.HasSuffix(c.ChatJID, "@lid") {
			_ = t.addMapping(c.ChatJID, c.ChatAltJID, "history_sync")
		} else if strings.HasSuffix(c.ChatAltJID, "@lid") {
			_ = t.addMapping(c.ChatAltJID, c.ChatJID, "history_sync")
		}
	}
	chat := c.ChatJID
	if !isGroup {
		chat = t.canon(chat)
	}
	chatID, err := t.ensureChat(chat)
	if err != nil {
		return err
	}
	var eph, muted, unread any
	if c.EphemeralSeconds > 0 {
		eph = c.EphemeralSeconds
	}
	if c.MutedUntilMS != 0 {
		muted = c.MutedUntilMS
	}
	unread = c.UnreadCount
	if _, err := t.Exec(`UPDATE chats SET name=COALESCE(?, name), ephemeral_seconds=COALESCE(?, ephemeral_seconds), is_archived=?, is_pinned=?,
		muted_until_ts=?, unread_count=?, updated_ts=? WHERE id=?`, nz(c.Name), eph, b2i(c.Archived), b2i(c.Pinned), muted, unread, t.now, chatID); err != nil {
		return err
	}
	for _, p := range c.Participants {
		if err := t.addParticipant(chatID, t.canon(p.JID), p.Role, 0); err != nil {
			return err
		}
	}
	for j := range c.Messages {
		pm := &c.Messages[j]
		pm.Info.FromHistory = true
		if err := t.applyParsed(pm, "history_sync"); err != nil {
			return err
		}
	}
	return nil
}
