package mcpserver

import (
	"context"
	"database/sql"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/marmottajr/whatsapp-mcp/internal/contract"
)

var validTypes = map[string]bool{"text": true, "image": true, "video": true, "gif": true, "ptv": true, "audio": true, "ptt": true, "document": true, "sticker": true,
	"location": true, "live_location": true, "contact": true, "contacts": true, "poll": true, "event": true, "system": true, "revoked": true, "unknown": true,
	"view_once_placeholder": true, "unsupported": true}

func typeFilter(types []string, col string) (string, []any, bool) {
	if len(types) == 0 {
		return "", nil, true
	}
	var ph []string
	var args []any
	for _, t := range types {
		if !validTypes[t] {
			return "", nil, false
		}
		ph = append(ph, "?")
		args = append(args, t)
		if t == "contact" {
			ph, args = append(ph, "?"), append(args, "contacts")
		}
		if t == "location" {
			ph, args = append(ph, "?"), append(args, "live_location")
		}
	}
	return " AND " + col + " IN (" + strings.Join(ph, ",") + ")", args, true
}

type ListMessagesIn struct {
	ChatJID          string   `json:"chat_jid" jsonschema:"JID exato do chat (de list_chats/search_contacts)"`
	Limit            int      `json:"limit,omitempty" jsonschema:"padrão 50, máximo 200"`
	Cursor           string   `json:"cursor,omitempty" jsonschema:"next_cursor da página anterior"`
	Order            string   `json:"order,omitempty" jsonschema:"desc (padrão, mais recentes primeiro) ou asc"`
	Since            string   `json:"since,omitempty" jsonschema:"ISO-8601 com offset ou epoch ms"`
	Until            string   `json:"until,omitempty" jsonschema:"ISO-8601 com offset ou epoch ms"`
	SenderJID        string   `json:"sender_jid,omitempty"`
	FromMe           *bool    `json:"from_me,omitempty"`
	Types            []string `json:"types,omitempty" jsonschema:"ex. [image video] ou [ptt audio]"`
	HasMedia         *bool    `json:"has_media,omitempty"`
	TextContains     string   `json:"text_contains,omitempty" jsonschema:"filtro simples por substring"`
	IncludeRevoked   *bool    `json:"include_revoked,omitempty" jsonschema:"padrão true"`
	IncludeRevisions bool     `json:"include_revisions,omitempty"`
}

type ListMessagesOut struct {
	Notice     string             `json:"notice"`
	Messages   []contract.Message `json:"messages"`
	NextCursor string             `json:"next_cursor,omitempty"`
	HasMore    bool               `json:"has_more"`
}

type GetMessageIn struct {
	MessageRefIn
	IncludeRevisions bool `json:"include_revisions,omitempty"`
	IncludeReceipts  bool `json:"include_receipts,omitempty"`
}

type Revision struct {
	RevNo     int                `json:"rev_no"`
	EditedTS  contract.Timestamp `json:"edited_ts"`
	Untrusted struct {
		Text    string `json:"text,omitempty"`
		Caption string `json:"caption,omitempty"`
	} `json:"untrusted_content"`
}

type ReceiptOut struct {
	JID  string             `json:"jid"`
	Type string             `json:"type"`
	TS   contract.Timestamp `json:"ts"`
}

type GetMessageOut struct {
	Notice    string           `json:"notice"`
	Message   contract.Message `json:"message"`
	Revisions []Revision       `json:"revisions,omitempty"`
	Receipts  []ReceiptOut     `json:"receipts,omitempty"`
}

type ContextIn struct {
	MessageRefIn
	Before int `json:"before,omitempty" jsonschema:"padrão 10, máximo 50"`
	After  int `json:"after,omitempty" jsonschema:"padrão 10, máximo 50"`
}

type ContextOut struct {
	Notice string             `json:"notice"`
	Anchor contract.Message   `json:"anchor"`
	Before []contract.Message `json:"before"`
	After  []contract.Message `json:"after"`
}

func registerMessages(s *mcp.Server, d *Deps) {
	addTool(s, d, "list_messages",
		"Lê as mensagens de um chat com paginação (cursor) e filtros (intervalo, remetente, tipos, média, substring). Ferramenta base de leitura. Para pesquisa por palavras use search_messages.",
		"read", func(ctx context.Context, in ListMessagesIn) (ListMessagesOut, string) {
			out := ListMessagesOut{Notice: contract.UntrustedNotice, Messages: []contract.Message{}}
			chatID, code := chatByJID(ctx, d.DB, in.ChatJID)
			if code != "" {
				return out, code
			}
			lim := clampLimit(in.Limit, 50, 200)
			cur, ok := decCursor(in.Cursor)
			since, ok1 := parseTSIn(in.Since)
			until, ok2 := parseTSIn(in.Until)
			if !ok || !ok1 || !ok2 || (in.Order != "" && in.Order != "asc" && in.Order != "desc") {
				return out, "invalid_argument"
			}
			asc := in.Order == "asc"
			q := `SELECT m.id, m.ts FROM messages m WHERE m.chat_id=?`
			args := []any{chatID}
			if since > 0 {
				q += ` AND m.ts >= ?`
				args = append(args, since)
			}
			if until > 0 {
				q += ` AND m.ts <= ?`
				args = append(args, until)
			}
			if in.SenderJID != "" {
				q += ` AND m.sender_jid = ?`
				args = append(args, in.SenderJID)
			}
			if in.FromMe != nil {
				q += ` AND m.from_me = ?`
				args = append(args, boolInt(*in.FromMe))
			}
			tf, targs, ok := typeFilter(in.Types, "m.type")
			if !ok {
				return out, "invalid_argument"
			}
			q += tf
			args = append(args, targs...)
			if in.HasMedia != nil {
				if *in.HasMedia {
					q += ` AND EXISTS (SELECT 1 FROM message_media mm WHERE mm.message_id=m.id)`
				} else {
					q += ` AND NOT EXISTS (SELECT 1 FROM message_media mm WHERE mm.message_id=m.id)`
				}
			}
			if in.TextContains != "" {
				if len([]rune(in.TextContains)) > 200 {
					return out, "invalid_argument"
				}
				q += ` AND instr(lower(COALESCE(m.current_text, m.text, '') || ' ' || COALESCE(m.caption, '')), lower(?)) > 0`
				args = append(args, in.TextContains)
			}
			if in.IncludeRevoked != nil && !*in.IncludeRevoked {
				q += ` AND m.revoked_ts IS NULL`
			}
			if cur != nil {
				if asc {
					q += ` AND (m.ts > ? OR (m.ts = ? AND m.id > ?))`
				} else {
					q += ` AND (m.ts < ? OR (m.ts = ? AND m.id < ?))`
				}
				args = append(args, cur.TS, cur.TS, cur.ID)
			}
			if asc {
				q += ` ORDER BY m.ts ASC, m.id ASC`
			} else {
				q += ` ORDER BY m.ts DESC, m.id DESC`
			}
			q += ` LIMIT ?`
			args = append(args, lim+1)
			ids, tss, err := idTS(ctx, d.DB, q, args...)
			if err != nil {
				return out, "internal"
			}
			if len(ids) > lim {
				out.HasMore = true
				ids, tss = ids[:lim], tss[:lim]
				out.NextCursor = encCursor(cursorData{TS: tss[lim-1], ID: ids[lim-1]})
			}
			msgs, err := loadMessages(ctx, d.DB, d.Loc, ids, loadOpts{revisions: in.IncludeRevisions})
			if err != nil {
				return out, "internal"
			}
			out.Messages = msgs
			return out, ""
		})

	addTool(s, d, "get_message",
		"Uma mensagem pelo ref (ou chat_jid + message_id), com revisões (edições) e recibos opcionais.",
		"read", func(ctx context.Context, in GetMessageIn) (GetMessageOut, string) {
			out := GetMessageOut{Notice: contract.UntrustedNotice}
			id, code := resolveMsg(ctx, d.DB, in.MessageRefIn)
			if code != "" {
				return out, code
			}
			m, err := loadMessage(ctx, d.DB, d.Loc, id, loadOpts{revisions: in.IncludeRevisions})
			if err != nil {
				return out, "internal"
			}
			out.Message = *m
			if in.IncludeRevisions {
				rows, err := d.DB.QueryContext(ctx, `SELECT rev_no, text, caption, edited_ts FROM message_revisions WHERE message_id=? ORDER BY rev_no`, id)
				if err == nil {
					for rows.Next() {
						var r Revision
						var t, c sql.NullString
						var ts int64
						if rows.Scan(&r.RevNo, &t, &c, &ts) == nil {
							r.EditedTS = contractTS(ts, d)
							r.Untrusted.Text, r.Untrusted.Caption = t.String, c.String
							out.Revisions = append(out.Revisions, r)
						}
					}
					rows.Close()
				}
			}
			if in.IncludeReceipts {
				rows, err := d.DB.QueryContext(ctx, `SELECT jid, type, ts FROM receipts WHERE message_id=? ORDER BY ts`, id)
				if err == nil {
					for rows.Next() {
						var r ReceiptOut
						var ts int64
						if rows.Scan(&r.JID, &r.Type, &ts) == nil {
							r.TS = contractTS(ts, d)
							out.Receipts = append(out.Receipts, r)
						}
					}
					rows.Close()
				}
			}
			return out, ""
		})

	addTool(s, d, "get_message_context",
		"Mensagens à volta de uma mensagem (antes e depois, ordem cronológica) no mesmo chat.",
		"read", func(ctx context.Context, in ContextIn) (ContextOut, string) {
			out := ContextOut{Notice: contract.UntrustedNotice, Before: []contract.Message{}, After: []contract.Message{}}
			id, code := resolveMsg(ctx, d.DB, in.MessageRefIn)
			if code != "" {
				return out, code
			}
			var chatID, ts int64
			if d.DB.QueryRowContext(ctx, `SELECT chat_id, ts FROM messages WHERE id=?`, id).Scan(&chatID, &ts) != nil {
				return out, "internal"
			}
			b, a := clampLimit(in.Before, 10, 50), clampLimit(in.After, 10, 50)
			bids, _, err1 := idTS(ctx, d.DB, `SELECT id, ts FROM messages WHERE chat_id=? AND (ts < ? OR (ts = ? AND id < ?)) ORDER BY ts DESC, id DESC LIMIT ?`, chatID, ts, ts, id, b)
			aids, _, err2 := idTS(ctx, d.DB, `SELECT id, ts FROM messages WHERE chat_id=? AND (ts > ? OR (ts = ? AND id > ?)) ORDER BY ts ASC, id ASC LIMIT ?`, chatID, ts, ts, id, a)
			if err1 != nil || err2 != nil {
				return out, "internal"
			}
			for i, j := 0, len(bids)-1; i < j; i, j = i+1, j-1 {
				bids[i], bids[j] = bids[j], bids[i]
			}
			anchor, err := loadMessage(ctx, d.DB, d.Loc, id, loadOpts{})
			if err != nil {
				return out, "internal"
			}
			out.Anchor = *anchor
			if out.Before, err = loadMessages(ctx, d.DB, d.Loc, bids, loadOpts{}); err != nil {
				return out, "internal"
			}
			if out.After, err = loadMessages(ctx, d.DB, d.Loc, aids, loadOpts{}); err != nil {
				return out, "internal"
			}
			return out, ""
		})
}

func idTS(ctx context.Context, db *sql.DB, q string, args ...any) ([]int64, []int64, error) {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var ids, tss []int64
	for rows.Next() {
		var id, ts int64
		if err := rows.Scan(&id, &ts); err != nil {
			return nil, nil, err
		}
		ids, tss = append(ids, id), append(tss, ts)
	}
	return ids, tss, rows.Err()
}

func contractTS(ms int64, d *Deps) contract.Timestamp { return contract.TS(ms, d.Loc) }
