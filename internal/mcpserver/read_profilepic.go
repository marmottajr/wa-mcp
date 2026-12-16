package mcpserver

import (
	"context"
	"encoding/base64"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"wa-mcp/internal/contract"
	"wa-mcp/internal/send"
)

// get_profile_picture (scope `read`): profile picture of a contact or group, requested from WhatsApp
// (read-only) and returned INLINE as base64. The CDN URL is never returned. Guards: exclusion list,
// kill switch in halt, 5 min cache, single request per key and hourly limit (see internal/profilepic).

type GetProfilePictureIn struct {
	JID     string `json:"jid,omitempty" jsonschema:"contact JID (…@s.whatsapp.net or …@lid) or group JID (…@g.us); exactly one of jid or phone"`
	Phone   string `json:"phone,omitempty" jsonschema:"alternative to jid: E.164 phone (+<cc><number>) or digits only including the country code"`
	Preview bool   `json:"preview,omitempty" jsonschema:"true = thumbnail (small); default false = high resolution (if it exceeds the inline limit → media_too_large: retry with preview=true)"`
}

type GetProfilePictureOut struct {
	Notice      string `json:"notice"`
	JID         string `json:"jid"`
	HasPicture  bool   `json:"has_picture"`
	Reason      string `json:"reason,omitempty" jsonschema:"only when has_picture=false: not_set (no picture) | unauthorized (privacy hides the picture from the owner)"`
	Preview     bool   `json:"preview"`
	PictureID   string `json:"picture_id,omitempty"`
	MIME        string `json:"mime,omitempty" jsonschema:"detected from the content: image/jpeg | image/png | image/webp"`
	SizeBytes   int64  `json:"size_bytes,omitempty"`
	SHA256      string `json:"sha256,omitempty"`
	ImageBase64 string `json:"image_base64,omitempty" jsonschema:"image bytes in base64 (standard), like data_base64 in get_media"`
	Cached      bool   `json:"cached" jsonschema:"true if it came from the in-memory cache (≤ 5 min), without a new call to WhatsApp"`
}

// profilePicTarget: validates the input and returns the canonical JID (PN/LID contact without device, or group).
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

// profilePicDenied: the target (or another JID of the same person: PN↔LID, identity) is on the exclusion list.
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
		"Profile picture of a contact (jid @s.whatsapp.net/@lid or E.164 phone) or of a group (@g.us), fetched from WhatsApp (read-only; nothing is sent). "+
			"Returns the image INLINE in image_base64 (JPEG/PNG/WebP validated by content), with mime, size_bytes, sha256 and picture_id; never returns WhatsApp URLs. "+
			"No picture, or picture hidden by privacy: has_picture=false with reason not_set|unauthorized (not an error). "+
			"High resolution by default; if it exceeds the inline limit (media_too_large) use preview=true (thumbnail). "+
			"5-min cache per (jid, preview) and an hourly limit on calls to WhatsApp (rate_limited with retry_after_s). Chats on the exclusion list → chat_denied.",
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
				if ks.State == "halt" { // read_only only blocks writes; halt cuts any traffic to WhatsApp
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
