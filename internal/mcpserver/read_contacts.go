package mcpserver

import (
	"context"
	"database/sql"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/marmottajr/whatsapp-mcp/internal/contract"
)

type ContactOut struct {
	contract.Contact
	DMChatJID string `json:"dm_chat_jid,omitempty"`
}

type SearchContactsIn struct {
	Query string `json:"query" jsonschema:"nome, apelido ou parte do número (sem acentos)"`
	Kind  string `json:"kind,omitempty" jsonschema:"person|business|group_member"`
	Limit int    `json:"limit,omitempty" jsonschema:"padrão 20, máximo 100"`
}

type SearchContactsOut struct {
	Notice   string       `json:"notice"`
	Contacts []ContactOut `json:"contacts"`
}

type GetContactIn struct {
	JID        string `json:"jid,omitempty"`
	IdentityID int64  `json:"identity_id,omitempty"`
}

type SharedGroup struct {
	ChatJID   string `json:"chat_jid"`
	Untrusted struct {
		Name string `json:"name,omitempty"`
	} `json:"untrusted_content"`
}

type GetContactOut struct {
	Notice        string              `json:"notice"`
	Contact       ContactOut          `json:"contact"`
	SharedGroups  []SharedGroup       `json:"shared_groups"`
	FirstSeenTS   *contract.Timestamp `json:"first_seen_ts,omitempty"`
	LastMessageTS *contract.Timestamp `json:"last_message_ts,omitempty"`
}

// contactByIdentity monta o contacto; devolve ok=false se o DM estiver na lista de exclusão.
func contactByIdentity(ctx context.Context, d *Deps, idn int64) (*ContactOut, bool, error) {
	c := &ContactOut{}
	c.IdentityID = idn
	var disp, about sql.NullString
	var biz int
	if err := d.DB.QueryRowContext(ctx, `SELECT display_name, is_business, about FROM identities WHERE id=?`, idn).Scan(&disp, &biz, &about); err != nil {
		return nil, false, err
	}
	c.IsBusiness = biz == 1
	c.Untrusted.DisplayName, c.Untrusted.About = disp.String, about.String
	rows, err := d.DB.QueryContext(ctx, `SELECT jid, kind, phone_e164 FROM jids WHERE identity_id=? ORDER BY kind DESC, jid`, idn)
	if err != nil {
		return nil, false, err
	}
	for rows.Next() {
		var j, k string
		var ph sql.NullString
		if rows.Scan(&j, &k, &ph) == nil {
			c.JIDs = append(c.JIDs, contract.JIDEntry{JID: j, Kind: k})
			if c.PhoneE164 == "" && ph.String != "" {
				c.PhoneE164 = ph.String
			}
			if c.PhoneE164 == "" && k == "pn" {
				c.PhoneE164 = phoneOf(j)
			}
		}
	}
	rows.Close()
	rows, err = d.DB.QueryContext(ctx, `SELECT source, name FROM contact_names WHERE identity_id=? ORDER BY CASE source WHEN 'address_book' THEN 0 WHEN 'verified_business' THEN 1 ELSE 2 END, last_seen_ts DESC LIMIT 10`, idn)
	if err != nil {
		return nil, false, err
	}
	for rows.Next() {
		var sn contract.SourceName
		if rows.Scan(&sn.Source, &sn.Name) == nil {
			c.Untrusted.Names = append(c.Untrusted.Names, sn)
		}
	}
	rows.Close()
	if c.Untrusted.DisplayName == "" && len(c.Untrusted.Names) > 0 {
		c.Untrusted.DisplayName = c.Untrusted.Names[0].Name
	}
	var dm string
	var denied int
	err = d.DB.QueryRowContext(ctx, `SELECT c.jid, c.mcp_denied FROM chats c JOIN jids j ON j.jid=c.jid WHERE j.identity_id=? AND c.type='dm' ORDER BY c.last_message_ts DESC LIMIT 1`, idn).Scan(&dm, &denied)
	if err == nil {
		if denied == 1 {
			return nil, false, nil
		}
		c.DMChatJID = dm
	}
	return c, true, nil
}

func registerContacts(s *mcp.Server, d *Deps) {
	addTool(s, d, "search_contacts",
		"Pesquisa contactos por nome (agenda, push name, nome comercial) ou parte do número. Devolve JIDs, telefone e o chat_jid do DM, se existir.",
		"read", func(ctx context.Context, in SearchContactsIn) (SearchContactsOut, string) {
			out := SearchContactsOut{Notice: contract.UntrustedNotice, Contacts: []ContactOut{}}
			q := strings.TrimSpace(in.Query)
			if q == "" || len([]rune(q)) > 100 || (in.Kind != "" && in.Kind != "person" && in.Kind != "business" && in.Kind != "group_member") {
				return out, "invalid_argument"
			}
			fq, dq := fold(q), digits(q)
			// candidatos: nomes (todas as fontes) e números
			type cand struct {
				idn   int64
				score int
			}
			best := map[int64]int{}
			rows, err := d.DB.QueryContext(ctx, `SELECT i.id, COALESCE(i.display_name,''), COALESCE((SELECT group_concat(cn.name, ' | ') FROM contact_names cn WHERE cn.identity_id=i.id),''),
				COALESCE((SELECT group_concat(j.jid, ' ') FROM jids j WHERE j.identity_id=i.id),''), i.is_business,
				EXISTS (SELECT 1 FROM jids j JOIN chat_participants p ON p.jid=j.jid WHERE j.identity_id=i.id)
				FROM identities i WHERE i.is_me=0`)
			if err != nil {
				return out, "internal"
			}
			for rows.Next() {
				var idn int64
				var disp, names, jids string
				var biz, member int
				if rows.Scan(&idn, &disp, &names, &jids, &biz, &member) != nil {
					continue
				}
				switch in.Kind {
				case "person":
					if biz == 1 {
						continue
					}
				case "business":
					if biz == 0 {
						continue
					}
				case "group_member":
					if member == 0 {
						continue
					}
				}
				score := 0
				fd, fn := fold(disp), fold(names)
				switch {
				case fd == fq:
					score = 3
				case strings.HasPrefix(fd, fq) || strings.Contains(" "+fn, " "+fq):
					score = 2
				case strings.Contains(fd, fq) || strings.Contains(fn, fq):
					score = 1
				}
				if score == 0 && len(dq) >= 4 && strings.Contains(jids, dq) {
					score = 2
				}
				if score > 0 {
					best[idn] = score
				}
			}
			rows.Close()
			var cs []cand
			for k, v := range best {
				cs = append(cs, cand{k, v})
			}
			sort.Slice(cs, func(i, j int) bool {
				if cs[i].score != cs[j].score {
					return cs[i].score > cs[j].score
				}
				return cs[i].idn < cs[j].idn
			})
			lim := clampLimit(in.Limit, 20, 100)
			for _, c := range cs {
				if len(out.Contacts) >= lim {
					break
				}
				co, ok, err := contactByIdentity(ctx, d, c.idn)
				if err != nil || !ok {
					continue
				}
				out.Contacts = append(out.Contacts, *co)
			}
			return out, ""
		})

	addTool(s, d, "get_contact",
		"Detalhe de um contacto por jid ou identity_id: JIDs (número e LID), nomes por fonte, grupos em comum, DM e datas.",
		"read", func(ctx context.Context, in GetContactIn) (GetContactOut, string) {
			out := GetContactOut{Notice: contract.UntrustedNotice, SharedGroups: []SharedGroup{}}
			if (in.JID == "") == (in.IdentityID == 0) {
				return out, "invalid_argument"
			}
			idn := in.IdentityID
			if in.JID != "" {
				if !validJID(in.JID) {
					return out, "invalid_argument"
				}
				var v sql.NullInt64
				if err := d.DB.QueryRowContext(ctx, `SELECT identity_id FROM jids WHERE jid=?`, in.JID).Scan(&v); err != nil || !v.Valid {
					return out, "not_found"
				}
				idn = v.Int64
			}
			co, ok, err := contactByIdentity(ctx, d, idn)
			if err == sql.ErrNoRows {
				return out, "not_found"
			}
			if err != nil {
				return out, "internal"
			}
			if !ok {
				return out, "chat_denied"
			}
			out.Contact = *co
			rows, err := d.DB.QueryContext(ctx, `SELECT DISTINCT c.jid, `+chatNameSQL+` FROM chat_participants p JOIN chats c ON c.id=p.chat_id JOIN jids j ON j.jid=p.jid
				WHERE j.identity_id=? AND p.left_ts IS NULL AND c.mcp_denied=0 ORDER BY c.last_message_ts DESC LIMIT 100`, idn)
			if err == nil {
				for rows.Next() {
					var g SharedGroup
					var n sql.NullString
					if rows.Scan(&g.ChatJID, &n) == nil {
						g.Untrusted.Name = n.String
						out.SharedGroups = append(out.SharedGroups, g)
					}
				}
				rows.Close()
			}
			var first, last sql.NullInt64
			_ = d.DB.QueryRowContext(ctx, `SELECT MIN(first_seen_ts) FROM jids WHERE identity_id=?`, idn).Scan(&first)
			_ = d.DB.QueryRowContext(ctx, `SELECT MAX(m.ts) FROM messages m JOIN chats c ON c.id=m.chat_id JOIN jids j ON j.jid=m.sender_jid WHERE j.identity_id=? AND c.mcp_denied=0`, idn).Scan(&last)
			out.FirstSeenTS, out.LastMessageTS = tsPtr(first, d.Loc), tsPtr(last, d.Loc)
			return out, ""
		})
}
