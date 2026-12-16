package process

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"strings"
)

// Dump "natural": as mesmas tabelas, mas com ids internos substituídos por chaves naturais
// (jid do chat, id WhatsApp + remetente, jid mínimo da identidade). Assim a comparação vivo vs
// reprocess não depende da ordem em que as linhas foram criadas (ids autoincrementais).
const mk = `(SELECT cq.jid||'|'||mq.wa_message_id||'|'||mq.sender_jid FROM messages mq JOIN chats cq ON cq.id=mq.chat_id WHERE mq.id=%s)`
const ik = `(SELECT min(jx.jid) FROM jids jx WHERE jx.identity_id=%s)`

func k(tpl, col string) string { return fmt.Sprintf(tpl, col) }

type natSpec struct{ table, query string }

func (n natSpec) Table() string { return n.table }
func (n natSpec) Query() string { return n.query }

var NaturalDumpSpec = []natSpec{
	{"identities", `SELECT ` + k(ik, "i.id") + ` AS k, display_name, is_business, is_me FROM identities i ORDER BY 1,2`},
	{"jids", `SELECT jid, ` + k(ik, "j.identity_id") + `, kind, phone_e164 FROM jids j ORDER BY 1`},
	{"lid_pn_map", `SELECT lid_jid, pn_jid FROM lid_pn_map ORDER BY 1,2`},
	{"contact_names", `SELECT ` + k(ik, "n.identity_id") + `, source, name FROM contact_names n ORDER BY 1,2,3`},
	{"chats", `SELECT jid, type, name, description, ephemeral_seconds, is_archived, is_pinned, last_message_ts FROM chats ORDER BY 1`},
	{"chat_participants", `SELECT c.jid, p.jid, p.role, p.joined_ts, p.left_ts FROM chat_participants p JOIN chats c ON c.id=p.chat_id ORDER BY 1,2,4`},
	{"messages", `SELECT c.jid, m.wa_message_id, m.sender_jid, m.from_me, m.ts, m.type, m.text, m.current_text, m.caption, m.quoted_wa_id, ` + k(mk, "m.quoted_message_id") +
		`, m.is_forwarded, m.is_view_once, m.ephemeral_seconds, m.status, m.edited_ts, m.revoked_ts, m.starred, m.source FROM messages m JOIN chats c ON c.id=m.chat_id ORDER BY 1,2,3`},
	{"message_revisions", `SELECT ` + k(mk, "r.message_id") + `, rev_no, text, caption, edited_ts FROM message_revisions r ORDER BY 1,2`},
	{"reactions", `SELECT ` + k(mk, "r.message_id") + `, reactor_jid, emoji, ts FROM reactions r ORDER BY 1,2`},
	{"receipts", `SELECT ` + k(mk, "r.message_id") + `, jid, type, ts FROM receipts r ORDER BY 1,2,3`},
	{"message_media", `SELECT ` + k(mk, "x.message_id") + `, kind, mimetype, file_name, file_length, file_sha256 FROM message_media x ORDER BY 1`},
	{"message_mentions", `SELECT ` + k(mk, "x.message_id") + `, jid FROM message_mentions x ORDER BY 1,2`},
	{"message_locations", `SELECT ` + k(mk, "x.message_id") + `, latitude, longitude, name FROM message_locations x ORDER BY 1`},
	{"message_contacts", `SELECT ` + k(mk, "x.message_id") + `, display_name, vcard FROM message_contacts x ORDER BY 1,2,3`},
	{"polls", `SELECT ` + k(mk, "x.message_id") + `, question, options_json FROM polls x ORDER BY 1`},
	{"pending_mutations", `SELECT target_chat_jid, target_wa_id, mutation_json FROM pending_mutations ORDER BY 1,2,3`},
}

// NaturalDump: contagem + sha256 por tabela, com chaves naturais. Devolve também, por tabela,
// as linhas (hash por linha) para localizar diferenças sem expor conteúdo.
func NaturalDump(ctx context.Context, db *sql.DB) ([]DumpRow, map[string]map[string]int, error) {
	var out []DumpRow
	lines := map[string]map[string]int{}
	for _, s := range NaturalDumpSpec {
		rows, err := db.QueryContext(ctx, s.query)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", s.table, err)
		}
		cols, _ := rows.Columns()
		h := sha256.New()
		set := map[string]int{}
		n := 0
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		for rows.Next() {
			if err := rows.Scan(ptrs...); err != nil {
				rows.Close()
				return nil, nil, err
			}
			var sb strings.Builder
			for _, v := range vals {
				if b, ok := v.([]byte); ok {
					v = string(b)
				}
				fmt.Fprintf(&sb, "%v\x1f", v)
			}
			h.Write([]byte(sb.String() + "\n"))
			lh := sha256.Sum256([]byte(sb.String()))
			set[hex.EncodeToString(lh[:8])]++
			n++
		}
		rows.Close()
		lines[s.table] = set
		out = append(out, DumpRow{s.table, n, hex.EncodeToString(h.Sum(nil))[:16]})
	}
	return out, lines, nil
}

// DiffCounts: quantas linhas só existem em a e só em b (multiconjunto de hashes de linha).
func DiffCounts(a, b map[string]int) (onlyA, onlyB int) {
	for h, n := range a {
		if d := n - b[h]; d > 0 {
			onlyA += d
		}
	}
	for h, n := range b {
		if d := n - a[h]; d > 0 {
			onlyB += d
		}
	}
	return
}
