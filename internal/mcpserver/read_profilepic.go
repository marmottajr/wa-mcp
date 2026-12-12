package mcpserver

import (
	"context"
	"encoding/base64"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"wa-mcp/internal/contract"
	"wa-mcp/internal/send"
)

// get_profile_picture (escopo `read`): foto de perfil de um contacto ou grupo, pedida ao WhatsApp
// (só leitura) e devolvida INLINE em base64. A URL do CDN nunca é devolvida. Guardas: lista de exclusão,
// kill switch em halt, cache de 5 min, pedido único por chave e limite por hora (ver internal/profilepic).

type GetProfilePictureIn struct {
	JID     string `json:"jid,omitempty" jsonschema:"JID do contacto (…@s.whatsapp.net ou …@lid) ou do grupo (…@g.us); exatamente um de jid ou phone"`
	Phone   string `json:"phone,omitempty" jsonschema:"alternativa ao jid: telefone E.164 (+<cc><número>) ou só dígitos com o código do país"`
	Preview bool   `json:"preview,omitempty" jsonschema:"true = miniatura (pequena); padrão false = alta resolução (se passar do limite inline → media_too_large: repita com preview=true)"`
}

type GetProfilePictureOut struct {
	Notice      string `json:"notice"`
	JID         string `json:"jid"`
	HasPicture  bool   `json:"has_picture"`
	Reason      string `json:"reason,omitempty" jsonschema:"só quando has_picture=false: not_set (sem foto) | unauthorized (a privacidade esconde a foto ao dono)"`
	Preview     bool   `json:"preview"`
	PictureID   string `json:"picture_id,omitempty"`
	MIME        string `json:"mime,omitempty" jsonschema:"detetado pelo conteúdo: image/jpeg | image/png | image/webp"`
	SizeBytes   int64  `json:"size_bytes,omitempty"`
	SHA256      string `json:"sha256,omitempty"`
	ImageBase64 string `json:"image_base64,omitempty" jsonschema:"bytes da imagem em base64 (padrão), como data_base64 em get_media"`
	Cached      bool   `json:"cached" jsonschema:"true se veio do cache em memória (≤ 5 min), sem nova chamada ao WhatsApp"`
}

// profilePicTarget: valida a entrada e devolve o JID canónico (contacto PN/LID sem dispositivo, ou grupo).
func profilePicTarget(in GetProfilePictureIn) (string, bool) {
	j, p := strings.TrimSpace(in.JID), strings.TrimSpace(in.Phone)
	if (j == "") == (p == "") {
		return "", false
	}
	if p != "" {
		return send.PhoneJID(p)
	}
	if !validJID(j) {
		return "", false
	}
	for _, s := range []string{"@s.whatsapp.net", "@lid", "@g.us"} {
		if strings.HasSuffix(j, s) {
			return j, true
		}
	}
	return "", false
}

// profilePicDenied: o alvo (ou outro JID da mesma pessoa: PN↔LID, identidade) está na lista de exclusão.
func profilePicDenied(ctx context.Context, d *Deps, jid string) (bool, error) {
	var n int
	err := d.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM chats WHERE mcp_denied=1 AND (jid=?
		OR jid IN (SELECT j2.jid FROM jids j1 JOIN jids j2 ON j2.identity_id=j1.identity_id WHERE j1.jid=? AND j1.identity_id IS NOT NULL)
		OR jid IN (SELECT pn_jid FROM lid_pn_map WHERE lid_jid=?)
		OR jid IN (SELECT lid_jid FROM lid_pn_map WHERE pn_jid=?))`, jid, jid, jid, jid).Scan(&n)
	return n > 0, err
}

func registerProfilePic(s *mcp.Server, d *Deps) {
	addTool(s, d, "get_profile_picture",
		"Foto de perfil de um contacto (jid @s.whatsapp.net/@lid ou phone E.164) ou de um grupo (@g.us), pedida ao WhatsApp (só leitura; nada é enviado). "+
			"Devolve a imagem INLINE em image_base64 (JPEG/PNG/WebP validado pelo conteúdo), com mime, size_bytes, sha256 e picture_id; nunca devolve URLs do WhatsApp. "+
			"Sem foto ou foto escondida pela privacidade: has_picture=false com reason not_set|unauthorized (não é erro). "+
			"Alta resolução por defeito; se passar do limite inline (media_too_large) use preview=true (miniatura). "+
			"Cache de 5 min por (jid, preview) e limite de chamadas ao WhatsApp por hora (rate_limited com retry_after_s). Chats na lista de exclusão → chat_denied.",
		"read", func(ctx context.Context, in GetProfilePictureIn) (GetProfilePictureOut, string) {
			out := GetProfilePictureOut{Notice: contract.UntrustedNotice, Preview: in.Preview}
			jid, ok := profilePicTarget(in)
			if !ok {
				return out, "invalid_argument"
			}
			out.JID = jid
			denied, err := profilePicDenied(ctx, d, jid)
			if err != nil {
				return out, "internal"
			}
			if denied {
				return out, "chat_denied"
			}
			if d.KS != nil {
				ks, err := d.KS.Get(ctx)
				if err != nil {
					return out, "internal"
				}
				if ks.State == "halt" { // read_only bloqueia só escritas; halt corta qualquer tráfego para o WhatsApp
					setErr(ctx, 0, map[string]any{"state": ks.State})
					return out, "kill_switch_active"
				}
			}
			res, e := d.ProfilePic.Get(ctx, jid, in.Preview)
			if e != nil {
				det := map[string]any{}
				if e.Rule != "" {
					det["rule"] = e.Rule
				}
				if e.Code == "media_too_large" {
					det["max_bytes"] = e.MaxBytes
					if e.SizeBytes > 0 {
						det["size_bytes"] = e.SizeBytes
					}
					if !in.Preview {
						det["hint"] = "preview=true"
					}
				}
				setErr(ctx, e.RetryAfter, det)
				return out, e.Code
			}
			out.HasPicture, out.Reason, out.Cached = res.HasPicture, res.Reason, res.Cached
			if res.HasPicture {
				out.Reason = ""
				out.PictureID, out.MIME, out.SHA256 = res.PictureID, res.MIME, res.SHA256
				out.SizeBytes = int64(len(res.Data))
				out.ImageBase64 = base64.StdEncoding.EncodeToString(res.Data)
			}
			return out, ""
		})
}
