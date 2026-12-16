package mcpserver

import (
	"context"
	"database/sql"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"wa-mcp/internal/contract"
	"wa-mcp/internal/send"
)

// Group management (scope `groups`, see docs/DECISIONS.md). All operations go through
// send.GroupService.Execute: kill switch, exclusion list, validation, idempotency, own limits,
// audit (send_audit, content_kind group_*) and a serialised queue shared with the sends.
// Names and descriptions (of the group and of the participants) ALWAYS come back in untrusted_content.

type GroupCommon struct {
	ClientRequestID string `json:"client_request_id,omitempty" jsonschema:"idempotency (≤ 64): generate one UUID per intent; repeating returns the previous result (duplicate:true); the same id with different parameters → duplicate_request"`
	DryRun          bool   `json:"dry_run,omitempty" jsonschema:"validates and applies the guards without calling WhatsApp (the admin role is checked against the archive only)"`
}

type GroupParticipantsIn struct {
	GroupJID     string   `json:"group_jid" jsonschema:"group JID (…@g.us), obtained from list_groups; never a name"`
	Participants []string `json:"participants" jsonschema:"1 to max_participants_per_call (default 20): @s.whatsapp.net or @lid JIDs, or E.164 phone numbers (+<cc><number>); never names; duplicates are ignored; the owner's own number is rejected"`
	GroupCommon
}

type GroupInviteGetIn struct {
	GroupJID string `json:"group_jid" jsonschema:"group JID (…@g.us)"`
	DryRun   bool   `json:"dry_run,omitempty" jsonschema:"validates and applies the guards without requesting the link from WhatsApp"`
}

type GroupInviteResetIn struct {
	GroupJID string `json:"group_jid" jsonschema:"group JID (…@g.us)"`
	GroupCommon
}

type GroupCreateIn struct {
	Name         string   `json:"name" jsonschema:"group name (1–100 characters, no line breaks)"`
	Participants []string `json:"participants,omitempty" jsonschema:"0 to max_participants_per_call: @s.whatsapp.net/@lid JIDs or E.164; the owner joins automatically (do not include them)"`
	GroupCommon
}

type GroupSetNameIn struct {
	GroupJID string `json:"group_jid" jsonschema:"group JID (…@g.us)"`
	Name     string `json:"name" jsonschema:"new name (1–100 characters, no line breaks)"`
	GroupCommon
}

type GroupSetDescriptionIn struct {
	GroupJID    string `json:"group_jid" jsonschema:"group JID (…@g.us)"`
	Description string `json:"description" jsonschema:"new description (≤ 2048 characters); empty DELETES the description"`
	GroupCommon
}

type GroupSetPhotoIn struct {
	GroupJID    string `json:"group_jid,omitempty" jsonschema:"group JID (…@g.us), obtained from list_groups; required (or chat_jid)"`
	ChatJID     string `json:"chat_jid,omitempty" jsonschema:"alias of group_jid; if both are given they must be equal"`
	ImageBase64 string `json:"image_base64" jsonschema:"JPEG or PNG image in base64 (≤ mcp.inline_max_upload_bytes, default 2 MiB decoded); 64–8000 px per side, ≤ 40 MP; it is center-cropped to a square and downscaled to a 640×640 JPEG (transparency becomes white; metadata removed)"`
	Mime        string `json:"mime" jsonschema:"image/jpeg or image/png; must match the content"`
	GroupCommon
}

type GroupRemovePhotoIn struct {
	GroupJID string `json:"group_jid,omitempty" jsonschema:"group JID (…@g.us); required (or chat_jid)"`
	ChatJID  string `json:"chat_jid,omitempty" jsonschema:"alias of group_jid; if both are given they must be equal"`
	GroupCommon
}

// groupJIDAlias: group_jid or the alias chat_jid; both with different values → invalid_argument.
func groupJIDAlias(ctx context.Context, groupJID, chatJID string) (string, string) {
	g, c := strings.TrimSpace(groupJID), strings.TrimSpace(chatJID)
	switch {
	case g != "" && c != "" && g != c:
		return "", errOut(ctx, &send.Err{Code: "invalid_argument", Rule: "group_jid_conflict"})
	case g == "":
		return c, ""
	}
	return g, ""
}

type GroupOut struct {
	Notice string `json:"notice"`
	send.GroupResult
	Untrusted struct {
		GroupName string `json:"group_name,omitempty"`
	} `json:"untrusted_content"`
}

func groupReq(ctx context.Context, tool, kind string, c GroupCommon) send.GroupRequest {
	return send.GroupRequest{Tool: tool, KeyID: keyIDFrom(ctx), IP: ipFrom(ctx), ClientRequestID: c.ClientRequestID, DryRun: c.DryRun, Kind: kind}
}

// groupExec executes and appends the (untrusted) names from the archive in untrusted_content.
func (d *Deps) groupExec(ctx context.Context, r send.GroupRequest) (GroupOut, string) {
	out := GroupOut{Notice: contract.UntrustedNotice}
	if len(r.ClientRequestID) > 64 || len(r.Participants) > 200 {
		return out, "invalid_argument"
	}
	res, e := d.Send.Groups.Execute(ctx, r)
	if e != nil {
		return out, errOut(ctx, e)
	}
	out.GroupResult = res
	for i := range out.Participants {
		var n sql.NullString
		_ = d.DB.QueryRowContext(ctx, `SELECT `+nameOf("x.j")+` FROM (SELECT ? AS j) x`, out.Participants[i].JID).Scan(&n)
		out.Participants[i].Untrusted.Name = n.String
	}
	name := res.GroupName
	if name == "" && res.GroupJID != "" {
		var n sql.NullString
		_ = d.DB.QueryRowContext(ctx, `SELECT name FROM chats WHERE jid=? AND mcp_denied=0`, res.GroupJID).Scan(&n)
		name = n.String
	}
	out.Untrusted.GroupName = name
	return out, ""
}

func registerGroupAdmin(s *mcp.Server, d *Deps) {
	partTool := func(name, kind, desc string) {
		addTool(s, d, name, desc, "groups", func(ctx context.Context, in GroupParticipantsIn) (GroupOut, string) {
			r := groupReq(ctx, name, kind, in.GroupCommon)
			r.GroupJID, r.Participants = in.GroupJID, in.Participants
			return d.groupExec(ctx, r)
		})
	}

	partTool("group_add_participants", send.GroupKindAdd,
		"Adds people to a group where the owner is ADMIN. Only when the owner asked. Per-participant result (ok/error/skipped, code, wa_code): "+
			"privacy_restricted (403) = the person's privacy settings do not allow adding them; if invite_possible=true WhatsApp allows inviting them, but the server NEVER sends the invite on its own. "+
			"Subject to the kill switch, exclusion list, group limits (including a quota of participants unknown to the archive) and audit.")
	partTool("group_remove_participants", send.GroupKindRemove,
		"Removes people from a group where the owner is ADMIN. Only when the owner asked. People no longer in the group come back as skipped/not_participant. Same guards.")
	partTool("group_promote_admins", send.GroupKindPromote,
		"Promotes participants to ADMIN of a group where the owner is admin. Those already admin come back as skipped/already_admin. Same guards.")
	partTool("group_demote_admins", send.GroupKindDemote,
		"Removes the admin role from participants of a group where the owner is admin (they stay in the group). Those who are not admin come back as skipped/not_admin. Same guards.")

	addTool(s, d, "group_get_invite_link",
		"Gets the CURRENT invite link of a group where the owner is admin. The link is a SECRET (anyone who has it can join the group): do not share it unless the owner asks. "+
			"Scope groups, audited (link hash only), subject to the kill switch and an hourly limit.",
		"groups", func(ctx context.Context, in GroupInviteGetIn) (GroupOut, string) {
			r := groupReq(ctx, "group_get_invite_link", send.GroupKindInviteGet, GroupCommon{DryRun: in.DryRun})
			r.GroupJID = in.GroupJID
			return d.groupExec(ctx, r)
		})

	addTool(s, d, "group_reset_invite_link",
		"REVOKES the current invite link of a group where the owner is admin and generates a new one (in WhatsApp revoking = generating another: there is no \"disabled\" link). "+
			"The old link stops working immediately. Returns the new link (secret). On an idempotent repeat the link is not returned: use group_get_invite_link.",
		"groups", func(ctx context.Context, in GroupInviteResetIn) (GroupOut, string) {
			r := groupReq(ctx, "group_reset_invite_link", send.GroupKindInviteReset, in.GroupCommon)
			r.GroupJID = in.GroupJID
			return d.groupExec(ctx, r)
		})

	addTool(s, d, "group_create",
		"Creates a new group (the owner becomes creator/admin) with optional initial participants. Only when the owner asked. Per-participant result as in group_add_participants. "+
			"Own daily creation limit.",
		"groups", func(ctx context.Context, in GroupCreateIn) (GroupOut, string) {
			r := groupReq(ctx, "group_create", send.GroupKindCreate, in.GroupCommon)
			r.Name, r.Participants = in.Name, in.Participants
			return d.groupExec(ctx, r)
		})

	addTool(s, d, "group_set_name",
		"Changes a group's name (requires admin if the group only lets admins edit). Only when the owner asked. Same guards.",
		"groups", func(ctx context.Context, in GroupSetNameIn) (GroupOut, string) {
			r := groupReq(ctx, "group_set_name", send.GroupKindSetName, in.GroupCommon)
			r.GroupJID, r.Name = in.GroupJID, in.Name
			return d.groupExec(ctx, r)
		})

	addTool(s, d, "group_set_description",
		"Changes (or deletes, if empty) a group's description (requires admin if the group only lets admins edit). Only when the owner asked. Same guards.",
		"groups", func(ctx context.Context, in GroupSetDescriptionIn) (GroupOut, string) {
			r := groupReq(ctx, "group_set_description", send.GroupKindSetTopic, in.GroupCommon)
			r.GroupJID, r.Topic = in.GroupJID, in.Description
			return d.groupExec(ctx, r)
		})

	addTool(s, d, "group_set_photo",
		"Changes a group's PHOTO (requires admin if the group only lets admins edit the group info). Only when the owner asked. "+
			"Accepts JPEG/PNG in base64; the server center-crops, downscales to 640×640 and sends a metadata-free JPEG (returns width/height/bytes/sha256 and picture_id). "+
			"Same guards (kill switch, exclusion list, idempotency, dry_run, audit with the hash only) and its own photo_per_hour/photo_per_day limit.",
		"groups", func(ctx context.Context, in GroupSetPhotoIn) (GroupOut, string) {
			jid, code := groupJIDAlias(ctx, in.GroupJID, in.ChatJID)
			if code != "" {
				return GroupOut{Notice: contract.UntrustedNotice}, code
			}
			r := groupReq(ctx, "group_set_photo", send.GroupKindSetPhoto, in.GroupCommon)
			r.GroupJID, r.ImageBase64, r.ImageMime = jid, in.ImageBase64, strings.ToLower(strings.TrimSpace(in.Mime))
			return d.groupExec(ctx, r)
		})

	addTool(s, d, "group_remove_photo",
		"REMOVES a group's photo (leaves it without a photo; requires admin if the group only lets admins edit the group info). Only when the owner asked. "+
			"Same guards and the same photo_per_hour/photo_per_day limit as group_set_photo.",
		"groups", func(ctx context.Context, in GroupRemovePhotoIn) (GroupOut, string) {
			jid, code := groupJIDAlias(ctx, in.GroupJID, in.ChatJID)
			if code != "" {
				return GroupOut{Notice: contract.UntrustedNotice}, code
			}
			r := groupReq(ctx, "group_remove_photo", send.GroupKindRemovePhoto, in.GroupCommon)
			r.GroupJID = jid
			return d.groupExec(ctx, r)
		})
}
