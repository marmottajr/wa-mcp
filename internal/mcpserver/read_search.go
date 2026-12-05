package mcpserver

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/marmottajr/whatsapp-mcp/internal/contract"
)

// buildFTS converte a sintaxe pedida (palavras = AND, "frase", termo*, OR, -excluir) numa
// expressão FTS5 segura: cada termo vai entre aspas (nada do texto pedido é interpretado como
// operador além dos previstos). Pesquisa só a coluna body (texto, legenda, ficheiro, transcrição).
func buildFTS(q string) (expr string, terms []string, ok bool) {
	var pos, neg []string
	pendingOR := false
	rs := []rune(strings.TrimSpace(q))
	if len(rs) == 0 || len(rs) > 300 {
		return "", nil, false
	}
	i := 0
	for i < len(rs) {
		if unicode.IsSpace(rs[i]) {
			i++
			continue
		}
		negate := false
		if rs[i] == '-' {
			negate = true
			i++
		}
		var tok string
		prefix := false
		if i < len(rs) && rs[i] == '"' {
			j := i + 1
			for j < len(rs) && rs[j] != '"' {
				j++
			}
			tok = string(rs[i+1 : min(j, len(rs))])
			i = j + 1
		} else {
			j := i
			for j < len(rs) && !unicode.IsSpace(rs[j]) {
				j++
			}
			tok = string(rs[i:j])
			i = j
			if tok == "OR" && !negate {
				pendingOR = true
				continue
			}
			if strings.HasSuffix(tok, "*") {
				prefix = true
				tok = strings.TrimRight(tok, "*")
			}
		}
		tok = strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) || unicode.IsNumber(r) || r == '\'' {
				return r
			}
			return ' '
		}, tok)
		tok = strings.Join(strings.Fields(tok), " ")
		if tok == "" {
			continue
		}
		e := `"` + strings.ReplaceAll(tok, `"`, ``) + `"`
		if prefix {
			e += "*"
		}
		if negate {
			neg = append(neg, e)
			continue
		}
		terms = append(terms, tok)
		if pendingOR && len(pos) > 0 {
			pos[len(pos)-1] = "(" + pos[len(pos)-1] + " OR " + e + ")"
		} else {
			pos = append(pos, e)
		}
		pendingOR = false
	}
	if len(pos) == 0 || len(pos)+len(neg) > 20 {
		return "", nil, false
	}
	expr = "{body} : (" + strings.Join(pos, " AND ") + ")"
	for _, n := range neg {
		expr += " NOT {body} : (" + n + ")"
	}
	return expr, terms, true
}

// makeSnippet: excerto à volta do primeiro termo encontrado (sem acentos), com «…» a marcar o termo.
func makeSnippet(body string, terms []string) string {
	if body == "" {
		return ""
	}
	r := []rune(body)
	fr := []rune(fold(body))
	if len(fr) != len(r) { // normalização mudou o comprimento: excerto simples
		return snippetCut(body, 160)
	}
	fb := string(fr)
	for _, t := range terms {
		ft := fold(t)
		bi := strings.Index(fb, ft)
		if bi < 0 {
			continue
		}
		start := len([]rune(fb[:bi]))
		end := start + len([]rune(ft))
		a, b := max(0, start-60), min(len(r), end+60)
		s := string(r[a:start]) + "«" + string(r[start:end]) + "»" + string(r[end:b])
		if a > 0 {
			s = "…" + s
		}
		if b < len(r) {
			s += "…"
		}
		return s
	}
	return snippetCut(body, 160)
}

type SearchIn struct {
	Query     string   `json:"query" jsonschema:"palavras (AND), \"frase exata\", termo* (prefixo), OR, -excluir; sem acentos"`
	ChatJID   string   `json:"chat_jid,omitempty"`
	SenderJID string   `json:"sender_jid,omitempty"`
	Types     []string `json:"types,omitempty"`
	Since     string   `json:"since,omitempty"`
	Until     string   `json:"until,omitempty"`
	FromMe    *bool    `json:"from_me,omitempty"`
	Limit     int      `json:"limit,omitempty" jsonschema:"padrão 20, máximo 100"`
	Cursor    string   `json:"cursor,omitempty"`
	Sort      string   `json:"sort,omitempty" jsonschema:"relevance (padrão) ou recent"`
}

type SearchResult struct {
	Message   contract.Message `json:"message"`
	Rank      float64          `json:"rank"`
	Untrusted struct {
		Snippet string `json:"snippet,omitempty"`
	} `json:"untrusted_content"`
}

type SearchOut struct {
	Notice     string         `json:"notice"`
	Results    []SearchResult `json:"results"`
	NextCursor string         `json:"next_cursor,omitempty"`
}

type UpdatesIn struct {
	AfterSeq      int64    `json:"after_seq" jsonschema:"0 na primeira vez; depois o last_seq devolvido"`
	Kinds         []string `json:"kinds,omitempty" jsonschema:"message_new|message_edited|message_revoked|reaction|receipt|chat_update"`
	ChatJID       string   `json:"chat_jid,omitempty"`
	IncludeFromMe bool     `json:"include_from_me,omitempty"`
	Limit         int      `json:"limit,omitempty" jsonschema:"padrão 100, máximo 500"`
}

type UpdateEvent struct {
	Seq      int64              `json:"seq"`
	Kind     string             `json:"kind"`
	TS       contract.Timestamp `json:"ts"`
	ChatJID  string             `json:"chat_jid"`
	ActorJID string             `json:"actor_jid,omitempty"`
	Message  *contract.Message  `json:"message,omitempty"`
	Reaction *struct {
		Ref   string `json:"ref"`
		Emoji string `json:"emoji"`
		By    string `json:"by"`
	} `json:"reaction,omitempty"`
}

type UpdatesOut struct {
	Notice             string        `json:"notice"`
	Events             []UpdateEvent `json:"events"`
	LastSeq            int64         `json:"last_seq"`
	HasMore            bool          `json:"has_more"`
	Gap                bool          `json:"gap,omitempty"`
	OldestAvailableSeq int64         `json:"oldest_available_seq,omitempty"`
}

var feedKinds = map[string]bool{"message_new": true, "message_edited": true, "message_revoked": true, "reaction": true, "receipt": true, "chat_update": true}

func registerSearch(s *mcp.Server, d *Deps) {
	addTool(s, d, "search_messages",
		"Pesquisa full-text (sem acentos, com prefixos) em texto, legendas, nomes de ficheiro e transcrições, em todos os chats ou num só.",
		"read", func(ctx context.Context, in SearchIn) (SearchOut, string) {
			out := SearchOut{Notice: contract.UntrustedNotice, Results: []SearchResult{}}
			expr, terms, ok := buildFTS(in.Query)
			cur, ok2 := decCursor(in.Cursor)
			since, ok3 := parseTSIn(in.Since)
			until, ok4 := parseTSIn(in.Until)
			if !ok || !ok2 || !ok3 || !ok4 || (in.Sort != "" && in.Sort != "relevance" && in.Sort != "recent") {
				return out, "invalid_argument"
			}
			lim := clampLimit(in.Limit, 20, 100)
			q := `SELECT f.rowid, f.rank FROM messages_fts f JOIN messages m ON m.id=f.rowid JOIN chats c ON c.id=m.chat_id WHERE messages_fts MATCH ? AND c.mcp_denied=0`
			args := []any{expr}
			if in.ChatJID != "" {
				chatID, code := chatByJID(ctx, d.DB, in.ChatJID)
				if code != "" {
					return out, code
				}
				q += ` AND m.chat_id=?`
				args = append(args, chatID)
			}
			if in.SenderJID != "" {
				q += ` AND m.sender_jid=?`
				args = append(args, in.SenderJID)
			}
			if in.FromMe != nil {
				q += ` AND m.from_me=?`
				args = append(args, boolInt(*in.FromMe))
			}
			if since > 0 {
				q += ` AND m.ts >= ?`
				args = append(args, since)
			}
			if until > 0 {
				q += ` AND m.ts <= ?`
				args = append(args, until)
			}
			tf, targs, ok := typeFilter(in.Types, "m.type")
			if !ok {
				return out, "invalid_argument"
			}
			q += tf
			args = append(args, targs...)
			if in.Sort == "recent" {
				q += ` ORDER BY m.ts DESC, m.id DESC`
			} else {
				q += ` ORDER BY f.rank, m.id DESC`
			}
			off := 0
			if cur != nil {
				off = cur.Off
			}
			q += ` LIMIT ? OFFSET ?`
			args = append(args, lim+1, off)
			rows, err := d.DB.QueryContext(ctx, q, args...)
			if err != nil {
				return out, "internal"
			}
			var ids []int64
			var ranks []float64
			for rows.Next() {
				var id int64
				var r float64
				if rows.Scan(&id, &r) == nil {
					ids, ranks = append(ids, id), append(ranks, r)
				}
			}
			rows.Close()
			if len(ids) > lim {
				ids, ranks = ids[:lim], ranks[:lim]
				out.NextCursor = encCursor(cursorData{Off: off + lim})
			}
			for i, id := range ids {
				m, err := loadMessage(ctx, d.DB, d.Loc, id, loadOpts{})
				if err != nil {
					continue
				}
				r := SearchResult{Message: *m, Rank: ranks[i]}
				body := strings.TrimSpace(strings.Join([]string{m.Untrusted.Text, m.Untrusted.Caption, m.Untrusted.FileName, m.Untrusted.Transcription}, " "))
				r.Untrusted.Snippet = makeSnippet(body, terms)
				out.Results = append(out.Results, r)
			}
			return out, ""
		})

	addTool(s, d, "get_updates",
		"Alimentação incremental: o que mudou desde after_seq (mensagens novas, edições, revogações, reações). Para polling periódico; guarde o last_seq devolvido.",
		"read", func(ctx context.Context, in UpdatesIn) (UpdatesOut, string) {
			out := UpdatesOut{Notice: contract.UntrustedNotice, Events: []UpdateEvent{}, LastSeq: in.AfterSeq}
			if in.AfterSeq < 0 {
				return out, "invalid_argument"
			}
			kinds := in.Kinds
			if len(kinds) == 0 {
				kinds = []string{"message_new", "message_edited", "message_revoked", "reaction"}
			}
			var ph []string
			args := []any{in.AfterSeq}
			for _, k := range kinds {
				if !feedKinds[k] {
					return out, "invalid_argument"
				}
				ph = append(ph, "?")
				args = append(args, k)
			}
			var oldest sql.NullInt64
			_ = d.DB.QueryRowContext(ctx, `SELECT MIN(seq) FROM events_feed`).Scan(&oldest)
			if in.AfterSeq > 0 && oldest.Valid && in.AfterSeq < oldest.Int64-1 {
				out.Gap, out.OldestAvailableSeq = true, oldest.Int64
				return out, ""
			}
			lim := clampLimit(in.Limit, 100, 500)
			var maxSeq sql.NullInt64
			_ = d.DB.QueryRowContext(ctx, `SELECT MAX(seq) FROM events_feed`).Scan(&maxSeq)
			q := `SELECT f.seq, f.kind, f.ts, c.jid, f.message_id, f.actor_jid, COALESCE(m.from_me,0) FROM events_feed f JOIN chats c ON c.id=f.chat_id LEFT JOIN messages m ON m.id=f.message_id
				WHERE f.seq > ? AND f.seq <= ` + itoa(maxSeq.Int64) + ` AND f.kind IN (` + strings.Join(ph, ",") + `) AND c.mcp_denied=0`
			if in.ChatJID != "" {
				q += ` AND c.jid=?`
				args = append(args, in.ChatJID)
			}
			// sem os meus por defeito (só para message_new: edições/reações minhas também contam como mudanças)
			if !in.IncludeFromMe {
				q += ` AND NOT (f.kind='message_new' AND COALESCE(m.from_me,0)=1)`
			}
			// o last_seq avança também sobre eventos filtrados, para a Donna não os voltar a ler
			q += ` ORDER BY f.seq LIMIT ?`
			args = append(args, lim+1)
			rows, err := d.DB.QueryContext(ctx, q, args...)
			if err != nil {
				return out, "internal"
			}
			type ev struct {
				seq, ts int64
				kind    string
				chat    string
				msg     sql.NullInt64
				actor   sql.NullString
			}
			var evs []ev
			for rows.Next() {
				var e ev
				var fm int
				if rows.Scan(&e.seq, &e.kind, &e.ts, &e.chat, &e.msg, &e.actor, &fm) == nil {
					evs = append(evs, e)
				}
			}
			rows.Close()
			if len(evs) > lim {
				out.HasMore = true
				evs = evs[:lim]
			}
			for _, e := range evs {
				ue := UpdateEvent{Seq: e.seq, Kind: e.kind, TS: contractTS(e.ts, d), ChatJID: e.chat, ActorJID: e.actor.String}
				if e.msg.Valid {
					if m, err := loadMessage(ctx, d.DB, d.Loc, e.msg.Int64, loadOpts{}); err == nil {
						if e.kind == "reaction" {
							var emoji sql.NullString
							_ = d.DB.QueryRowContext(ctx, `SELECT emoji FROM reactions WHERE message_id=? AND reactor_jid=?`, e.msg.Int64, e.actor.String).Scan(&emoji)
							ue.Reaction = &struct {
								Ref   string `json:"ref"`
								Emoji string `json:"emoji"`
								By    string `json:"by"`
							}{Ref: m.Ref, Emoji: emoji.String, By: e.actor.String}
						} else {
							ue.Message = m
						}
					}
				}
				out.Events = append(out.Events, ue)
				out.LastSeq = e.seq
			}
			if !out.HasMore && maxSeq.Int64 > out.LastSeq {
				// eventos que não passaram nos filtros também ficam para trás
				out.LastSeq = maxSeq.Int64
			}
			return out, ""
		})
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
