package process

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

type txn struct {
	*sql.Tx
	p     *Processor
	ctx   context.Context
	now   int64 // received_ts of the raw item being processed (determinism)
	rawID int64 // 0 = from a history batch
	done  bool
}

func (p *Processor) begin(ctx context.Context) (*txn, error) {
	tx, err := p.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	return &txn{Tx: tx, p: p, ctx: ctx}, nil
}

func (t *txn) rollback() {
	if !t.done {
		_ = t.Tx.Rollback()
	}
}

func (t *txn) commit() error {
	t.done = true
	return t.Tx.Commit()
}

// i64 returns (value, found).
func (t *txn) i64(q string, args ...any) (int64, bool, error) {
	var v sql.NullInt64
	err := t.QueryRow(q, args...).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return v.Int64, v.Valid, nil
}

func (t *txn) str(q string, args ...any) (string, bool, error) {
	var v sql.NullString
	err := t.QueryRow(q, args...).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return v.String, v.Valid, nil
}

func jidKind(j string) string {
	switch {
	case j == "status@broadcast":
		return "status"
	case strings.HasSuffix(j, "@s.whatsapp.net"):
		return "pn"
	case strings.HasSuffix(j, "@lid"):
		return "lid"
	case strings.HasSuffix(j, "@g.us"):
		return "group"
	case strings.HasSuffix(j, "@broadcast"):
		return "broadcast"
	case strings.HasSuffix(j, "@newsletter"):
		return "newsletter"
	case strings.HasSuffix(j, "@bot"):
		return "bot"
	}
	return "pn"
}

func chatType(j string) string {
	switch jidKind(j) {
	case "group":
		return "group"
	case "broadcast":
		return "broadcast"
	case "status":
		return "status"
	case "newsletter":
		return "newsletter"
	}
	return "dm"
}

func phoneOf(j string) any {
	if !strings.HasSuffix(j, "@s.whatsapp.net") {
		return nil
	}
	u := strings.SplitN(j, "@", 2)[0]
	if u == "" {
		return nil
	}
	return "+" + u
}

func nz(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// canon: canonical JID of a person (the LID becomes the number when the mapping is known; my
// LID is always my number). Groups and others stay unchanged.
func (t *txn) canon(j string) string {
	if j == "" {
		return ""
	}
	if t.p.OwnLID != "" && j == t.p.OwnLID {
		return t.p.OwnPN
	}
	if !strings.HasSuffix(j, "@lid") {
		return j
	}
	if pn, ok, _ := t.str(`SELECT pn_jid FROM lid_pn_map WHERE lid_jid=? ORDER BY observed_ts LIMIT 1`, j); ok && pn != "" {
		return pn
	}
	return j
}

// ensureJID ensures jids/identities. Returns the identity_id (0 for groups and the like).
func (t *txn) ensureJID(j string) (int64, error) {
	if j == "" {
		return 0, nil
	}
	kind := jidKind(j)
	if _, err := t.Exec(`INSERT INTO jids (jid, kind, phone_e164, first_seen_ts, last_seen_ts) VALUES (?,?,?,?,?)
		ON CONFLICT(jid) DO UPDATE SET last_seen_ts=MAX(last_seen_ts, excluded.last_seen_ts)`, j, kind, phoneOf(j), t.now, t.now); err != nil {
		return 0, err
	}
	if kind != "pn" && kind != "lid" && kind != "bot" {
		return 0, nil
	}
	id, ok, err := t.i64(`SELECT identity_id FROM jids WHERE jid=?`, j)
	if err != nil || ok {
		return id, err
	}
	// the identity of the LID↔PN pair, if it already exists
	var other string
	if kind == "lid" {
		other, _, _ = t.str(`SELECT pn_jid FROM lid_pn_map WHERE lid_jid=? LIMIT 1`, j)
	} else {
		other, _, _ = t.str(`SELECT lid_jid FROM lid_pn_map WHERE pn_jid=? LIMIT 1`, j)
	}
	if other != "" {
		if oid, ok, _ := t.i64(`SELECT identity_id FROM jids WHERE jid=?`, other); ok {
			_, err := t.Exec(`UPDATE jids SET identity_id=? WHERE jid=?`, oid, j)
			return oid, err
		}
	}
	isMe := b2i(j == t.p.OwnPN || (t.p.OwnLID != "" && j == t.p.OwnLID))
	r, err := t.Exec(`INSERT INTO identities (is_me, created_ts, updated_ts) VALUES (?,?,?)`, isMe, t.now, t.now)
	if err != nil {
		return 0, err
	}
	nid, _ := r.LastInsertId()
	_, err = t.Exec(`UPDATE jids SET identity_id=? WHERE jid=?`, nid, j)
	return nid, err
}

// ensureChat returns the chat id (JID already canonical).
func (t *txn) ensureChat(j string) (int64, error) {
	if _, err := t.ensureJID(j); err != nil {
		return 0, err
	}
	if id, ok, err := t.i64(`SELECT id FROM chats WHERE jid=?`, j); err != nil || ok {
		return id, err
	}
	r, err := t.Exec(`INSERT INTO chats (jid, type, updated_ts) VALUES (?,?,?)`, j, chatType(j), t.now)
	if err != nil {
		return 0, err
	}
	return r.LastInsertId()
}

// excluded: status/stories never; newsletters per configuration.
func (t *txn) excluded(chat string) bool {
	if chat == "" || chat == "status@broadcast" {
		return true
	}
	return strings.HasSuffix(chat, "@newsletter") && !t.p.Opt.Newsletters
}
