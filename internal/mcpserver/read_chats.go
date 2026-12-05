package mcpserver

import (
	"context"
	"database/sql"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/marmottajr/whatsapp-mcp/internal/contract"
)

type chatRow struct {
	id   int64
	c    contract.Chat
	last int64
	fold string
}

// loadChats: todos os chats visíveis (lista de exclusão e status ficam de fora).
func loadChats(ctx context.Context, d *Deps, where string, args ...any) ([]chatRow, error) {
	rows, err := d.DB.QueryContext(ctx, `SELECT c.id, c.jid, c.type, `+chatNameSQL+`, c.description, c.is_archived, c.is_pinned, c.muted_until_ts, c.unread_count,
		c.last_message_ts, c.ephemeral_seconds,
		(SELECT count(*) FROM chat_participants p WHERE p.chat_id=c.id AND p.left_ts IS NULL),
		(SELECT CASE WHEN m.revoked_ts IS NOT NULL THEN '' ELSE COALESCE(m.current_text, m.text, m.caption, '') END FROM messages m WHERE m.id=c.last_message_id)
		FROM chats c WHERE c.mcp_denied=0 AND c.type<>'status' `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []chatRow
	for rows.Next() {
		var r chatRow
		var name, desc, preview sql.NullString
		var arch, pin int
		var muted, unread, last, eph sql.NullInt64
		var parts int
		if err := rows.Scan(&r.id, &r.c.ChatJID, &r.c.Type, &name, &desc, &arch, &pin, &muted, &unread, &last, &eph, &parts, &preview); err != nil {
			return nil, err
		}
		r.c.IsGroup = r.c.Type == "group" || r.c.Type == "community" || r.c.Type == "community_announce"
		r.c.IsArchived, r.c.IsPinned = arch == 1, pin == 1
		r.c.MutedUntil, r.c.LastMessageTS = tsPtr(muted, d.Loc), tsPtr(last, d.Loc)
		if unread.Valid {
			u := int(unread.Int64)
			r.c.UnreadCount = &u
		}
		if eph.Valid && eph.Int64 > 0 {
			e := int(eph.Int64)
			r.c.EphemeralSeconds = &e
		}
		if r.c.IsGroup {
			r.c.ParticipantCount = &parts
		}
		r.c.Untrusted = contract.ChatUntrusted{Name: name.String, Description: desc.String, LastMessagePreview: snippetCut(preview.String, 100)}
		r.last = last.Int64
		r.fold = fold(name.String + " " + r.c.ChatJID)
		out = append(out, r)
	}
	return out, rows.Err()
}

type ListChatsIn struct {
	Query        string `json:"query,omitempty" jsonschema:"casa com o nome do chat/contacto ou parte do número, sem acentos"`
	Type         string `json:"type,omitempty" jsonschema:"dm|group|community|community_announce|broadcast|newsletter"`
	Archived     string `json:"archived,omitempty" jsonschema:"include|only|exclude (padrão exclude)"`
	UnreadOnly   bool   `json:"unread_only,omitempty"`
	UpdatedSince string `json:"updated_since,omitempty"`
	Sort         string `json:"sort,omitempty" jsonschema:"recent (padrão) ou name"`
	Limit        int    `json:"limit,omitempty" jsonschema:"padrão 50, máximo 100"`
	Cursor       string `json:"cursor,omitempty"`
}

type ListChatsOut struct {
	Notice     string          `json:"notice"`
	Chats      []contract.Chat `json:"chats"`
	NextCursor string          `json:"next_cursor,omitempty"`
}

type GetChatIn struct {
	ChatJID string `json:"chat_jid"`
}

type MediaCounts struct {
	Image    int `json:"image"`
	Video    int `json:"video"`
	Audio    int `json:"audio"`
	Document int `json:"document"`
	Sticker  int `json:"sticker"`
}

type GetChatOut struct {
	Notice         string              `json:"notice"`
	Chat           contract.Chat       `json:"chat"`
	FirstMessageTS *contract.Timestamp `json:"first_message_ts,omitempty"`
	MessagesTotal  int                 `json:"messages_total"`
	MediaCounts    MediaCounts         `json:"media_counts"`
}

type GroupsIn struct {
	Query     string `json:"query,omitempty"`
	MemberJID string `json:"member_jid,omitempty" jsonschema:"só grupos em que esta pessoa está"`
	Limit     int    `json:"limit,omitempty"`
	Cursor    string `json:"cursor,omitempty"`
}

type GroupItem struct {
	ChatJID          string              `json:"chat_jid"`
	ParticipantCount int                 `json:"participant_count"`
	IAmAdmin         bool                `json:"i_am_admin"`
	LastMessageTS    *contract.Timestamp `json:"last_message_ts,omitempty"`
	Untrusted        struct {
		Name string `json:"name,omitempty"`
	} `json:"untrusted_content"`
}

type GroupsOut struct {
	Notice     string      `json:"notice"`
	Groups     []GroupItem `json:"groups"`
	NextCursor string      `json:"next_cursor,omitempty"`
}

type GroupInfoIn struct {
	ChatJID             string `json:"chat_jid"`
	IncludeParticipants *bool  `json:"include_participants,omitempty" jsonschema:"padrão true"`
	IncludeHistory      bool   `json:"include_history,omitempty" jsonschema:"eventos de sistema do grupo (até 100 mais recentes)"`
}

type Participant struct {
	JID       string              `json:"jid"`
	Phone     string              `json:"phone_e164,omitempty"`
	Role      string              `json:"role"`
	JoinedTS  *contract.Timestamp `json:"joined_ts,omitempty"`
	LeftTS    *contract.Timestamp `json:"left_ts,omitempty"`
	Untrusted struct {
		Name string `json:"name,omitempty"`
	} `json:"untrusted_content"`
}

type GroupEvent struct {
	Ref       string             `json:"ref"`
	TS        contract.Timestamp `json:"ts"`
	SenderJID string             `json:"sender_jid"`
	Untrusted struct {
		EventJSON string `json:"event_json,omitempty"`
	} `json:"untrusted_content"`
}

type GroupInfoOut struct {
	Notice           string              `json:"notice"`
	ChatJID          string              `json:"chat_jid"`
	Type             string              `json:"type"`
	CreatedTS        *contract.Timestamp `json:"created_ts,omitempty"`
	CreatedBy        string              `json:"created_by,omitempty"`
	EphemeralSeconds *int                `json:"ephemeral_seconds,omitempty"`
	AnnounceOnly     bool                `json:"announce_only"`
	ParentCommunity  string              `json:"parent_community_jid,omitempty"`
	Participants     []Participant       `json:"participants,omitempty"`
	Events           []GroupEvent        `json:"events,omitempty"`
	Untrusted        struct {
		Name        string `json:"name,omitempty"`
		Description string `json:"description,omitempty"`
	} `json:"untrusted_content"`
}

func ownPN(ctx context.Context, d *Deps) string {
	var pn string
	_ = d.DB.QueryRowContext(ctx, `SELECT value FROM sync_state WHERE key='own_pn'`).Scan(&pn)
	return pn
}

func registerChats(s *mcp.Server, d *Deps) {
	addTool(s, d, "list_chats",
		"Lista e pesquisa chats (forma de resolver nome → chat_jid). Filtros por tipo, arquivados, não lidos, data. Nomes e pré-visualizações vêm em untrusted_content.",
		"read", func(ctx context.Context, in ListChatsIn) (ListChatsOut, string) {
			out := ListChatsOut{Notice: contract.UntrustedNotice, Chats: []contract.Chat{}}
			cur, ok := decCursor(in.Cursor)
			since, ok2 := parseTSIn(in.UpdatedSince)
			if !ok || !ok2 || (in.Archived != "" && in.Archived != "include" && in.Archived != "only" && in.Archived != "exclude") ||
				(in.Sort != "" && in.Sort != "recent" && in.Sort != "name") || len([]rune(in.Query)) > 100 {
				return out, "invalid_argument"
			}
			all, err := loadChats(ctx, d, "")
			if err != nil {
				return out, "internal"
			}
			fq, dq := fold(strings.TrimSpace(in.Query)), digits(in.Query)
			var sel []chatRow
			for _, r := range all {
				if in.Type != "" && r.c.Type != in.Type {
					continue
				}
				switch in.Archived {
				case "only":
					if !r.c.IsArchived {
						continue
					}
				case "include":
				default:
					if r.c.IsArchived && fq == "" {
						continue
					}
				}
				if in.UnreadOnly && (r.c.UnreadCount == nil || *r.c.UnreadCount == 0) {
					continue
				}
				if since > 0 && r.last < since {
					continue
				}
				if fq != "" && !strings.Contains(r.fold, fq) && !(len(dq) >= 4 && strings.Contains(r.c.ChatJID, dq)) {
					continue
				}
				sel = append(sel, r)
			}
			if in.Sort == "name" {
				sort.SliceStable(sel, func(i, j int) bool { return sel[i].fold < sel[j].fold })
			} else {
				sort.SliceStable(sel, func(i, j int) bool {
					if sel[i].c.IsPinned != sel[j].c.IsPinned && fq == "" {
						return sel[i].c.IsPinned
					}
					return sel[i].last > sel[j].last
				})
			}
			off := 0
			if cur != nil {
				off = cur.Off
			}
			lim := clampLimit(in.Limit, 50, 100)
			for i := off; i < len(sel) && i < off+lim; i++ {
				out.Chats = append(out.Chats, sel[i].c)
			}
			if off+lim < len(sel) {
				out.NextCursor = encCursor(cursorData{Off: off + lim})
			}
			return out, ""
		})

	addTool(s, d, "get_chat",
		"Detalhe de um chat: metadados, primeira mensagem, total de mensagens e contagem de média por tipo.",
		"read", func(ctx context.Context, in GetChatIn) (GetChatOut, string) {
			out := GetChatOut{Notice: contract.UntrustedNotice}
			id, code := chatByJID(ctx, d.DB, in.ChatJID)
			if code != "" {
				return out, code
			}
			rs, err := loadChats(ctx, d, "AND c.id=?", id)
			if err != nil || len(rs) == 0 {
				return out, "not_found"
			}
			out.Chat = rs[0].c
			var first sql.NullInt64
			_ = d.DB.QueryRowContext(ctx, `SELECT count(*), MIN(ts) FROM messages WHERE chat_id=?`, id).Scan(&out.MessagesTotal, &first)
			out.FirstMessageTS = tsPtr(first, d.Loc)
			rows, err := d.DB.QueryContext(ctx, `SELECT mm.kind, count(*) FROM message_media mm JOIN messages m ON m.id=mm.message_id WHERE m.chat_id=? AND m.revoked_ts IS NULL GROUP BY mm.kind`, id)
			if err == nil {
				for rows.Next() {
					var k string
					var n int
					if rows.Scan(&k, &n) != nil {
						continue
					}
					switch k {
					case "image":
						out.MediaCounts.Image += n
					case "video", "gif", "ptv":
						out.MediaCounts.Video += n
					case "audio", "ptt":
						out.MediaCounts.Audio += n
					case "document":
						out.MediaCounts.Document += n
					case "sticker":
						out.MediaCounts.Sticker += n
					}
				}
				rows.Close()
			}
			return out, ""
		})

	addTool(s, d, "list_groups",
		"Lista grupos (opcionalmente filtrados por nome ou por um membro), com nº de participantes e se sou admin.",
		"read", func(ctx context.Context, in GroupsIn) (GroupsOut, string) {
			out := GroupsOut{Notice: contract.UntrustedNotice, Groups: []GroupItem{}}
			cur, ok := decCursor(in.Cursor)
			if !ok || len([]rune(in.Query)) > 100 || (in.MemberJID != "" && !validJID(in.MemberJID)) {
				return out, "invalid_argument"
			}
			where, args := "AND c.type IN ('group','community','community_announce')", []any{}
			if in.MemberJID != "" {
				where += " AND EXISTS (SELECT 1 FROM chat_participants p WHERE p.chat_id=c.id AND p.jid=? AND p.left_ts IS NULL)"
				args = append(args, in.MemberJID)
			}
			all, err := loadChats(ctx, d, where, args...)
			if err != nil {
				return out, "internal"
			}
			me := ownPN(ctx, d)
			fq := fold(strings.TrimSpace(in.Query))
			var sel []chatRow
			for _, r := range all {
				if fq == "" || strings.Contains(r.fold, fq) {
					sel = append(sel, r)
				}
			}
			sort.SliceStable(sel, func(i, j int) bool { return sel[i].last > sel[j].last })
			off := 0
			if cur != nil {
				off = cur.Off
			}
			lim := clampLimit(in.Limit, 50, 100)
			for i := off; i < len(sel) && i < off+lim; i++ {
				r := sel[i]
				g := GroupItem{ChatJID: r.c.ChatJID, LastMessageTS: r.c.LastMessageTS}
				if r.c.ParticipantCount != nil {
					g.ParticipantCount = *r.c.ParticipantCount
				}
				var role sql.NullString
				_ = d.DB.QueryRowContext(ctx, `SELECT role FROM chat_participants WHERE chat_id=? AND jid=? AND left_ts IS NULL`, r.id, me).Scan(&role)
				g.IAmAdmin = role.String == "admin" || role.String == "superadmin"
				g.Untrusted.Name = r.c.Untrusted.Name
				out.Groups = append(out.Groups, g)
			}
			if off+lim < len(sel) {
				out.NextCursor = encCursor(cursorData{Off: off + lim})
			}
			return out, ""
		})

	addTool(s, d, "get_group_info",
		"Informação de um grupo: criação, definições, participantes com papel (member/admin/superadmin) e, opcionalmente, eventos de sistema.",
		"read", func(ctx context.Context, in GroupInfoIn) (GroupInfoOut, string) {
			out := GroupInfoOut{Notice: contract.UntrustedNotice}
			id, code := chatByJID(ctx, d.DB, in.ChatJID)
			if code != "" {
				return out, code
			}
			var name, desc, createdBy, parent sql.NullString
			var created, eph sql.NullInt64
			var ann int
			if err := d.DB.QueryRowContext(ctx, `SELECT jid, type, name, description, created_ts, created_by_jid, ephemeral_seconds, announce_only, parent_community_jid FROM chats WHERE id=?`, id).
				Scan(&out.ChatJID, &out.Type, &name, &desc, &created, &createdBy, &eph, &ann, &parent); err != nil {
				return out, "internal"
			}
			if out.Type != "group" && out.Type != "community" && out.Type != "community_announce" {
				return out, "invalid_argument"
			}
			out.CreatedTS, out.CreatedBy, out.AnnounceOnly, out.ParentCommunity = tsPtr(created, d.Loc), createdBy.String, ann == 1, parent.String
			if eph.Valid && eph.Int64 > 0 {
				e := int(eph.Int64)
				out.EphemeralSeconds = &e
			}
			out.Untrusted.Name, out.Untrusted.Description = name.String, desc.String
			if in.IncludeParticipants == nil || *in.IncludeParticipants {
				rows, err := d.DB.QueryContext(ctx, `SELECT p.jid, p.role, p.joined_ts, p.left_ts, `+nameOf("p.jid")+` FROM chat_participants p WHERE p.chat_id=? ORDER BY p.left_ts IS NOT NULL, p.role DESC, p.jid`, id)
				if err != nil {
					return out, "internal"
				}
				for rows.Next() {
					var p Participant
					var joined, left sql.NullInt64
					var n sql.NullString
					if rows.Scan(&p.JID, &p.Role, &joined, &left, &n) == nil {
						p.Phone, p.JoinedTS, p.LeftTS = phoneOf(p.JID), tsPtr(joined, d.Loc), tsPtr(left, d.Loc)
						p.Untrusted.Name = n.String
						out.Participants = append(out.Participants, p)
					}
				}
				rows.Close()
			}
			if in.IncludeHistory {
				rows, err := d.DB.QueryContext(ctx, `SELECT id, ts, sender_jid, system_event_json FROM messages WHERE chat_id=? AND type='system' ORDER BY ts DESC LIMIT 100`, id)
				if err == nil {
					for rows.Next() {
						var e GroupEvent
						var mid, ts int64
						var j sql.NullString
						if rows.Scan(&mid, &ts, &e.SenderJID, &j) == nil {
							e.Ref, e.TS = refOf(mid), contractTS(ts, d)
							e.Untrusted.EventJSON = j.String
							out.Events = append(out.Events, e)
						}
					}
					rows.Close()
				}
			}
			return out, ""
		})
}
