package send

// Group management (MCP scope `groups`). Reuses the sending infrastructure (Service):
// the same mutex/serialised queue (minimum interval + jitter), the same kill switch (any state ≠ off
// blocks, including read_only and halt), the same audit (send_audit, content_kind group_*), the same
// outbox (idempotency by key_id + client_request_id) and the same automatic kill switch.
//
// Pipeline (in order; failure → typed error + 'blocked' row in send_audit, except in dry_run):
//
//	kill switch → send.enabled + groups.enabled → validation (known @g.us group, not excluded, type group;
//	participants JID/E.164, dedup, maximum per call, never the own number; photo: size/mime/magic
//	bytes/dimensions and processing to a 640×640 JPEG — group_photo.go) → exclusion list of the
//	participants → idempotency → own limits (sliding windows) → [dry_run: admin check
//	against the archive and stop] → connection → LIVE group state (owner participant/admin) → 'pending' audit
//	+ outbox → minimum interval → kill switch again → WhatsApp call → per-participant result.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"time"
	"unicode"

	"wa-mcp/internal/contract"
	"wa-mcp/internal/wa"
)

// Operation kinds (send_audit.content_kind).
const (
	GroupKindAdd         = "group_add"
	GroupKindRemove      = "group_remove"
	GroupKindPromote     = "group_promote"
	GroupKindDemote      = "group_demote"
	GroupKindCreate      = "group_create"
	GroupKindSetName     = "group_set_name"
	GroupKindSetTopic    = "group_set_topic"
	GroupKindInviteGet   = "group_invite_get"
	GroupKindInviteReset = "group_invite_reset"
	GroupKindSetPhoto    = "group_set_photo"
	GroupKindRemovePhoto = "group_remove_photo"
)

var groupParticipantAction = map[string]string{
	GroupKindAdd: wa.GroupActionAdd, GroupKindRemove: wa.GroupActionRemove,
	GroupKindPromote: wa.GroupActionPromote, GroupKindDemote: wa.GroupActionDemote,
}

var groupKnownKinds = map[string]bool{GroupKindAdd: true, GroupKindRemove: true, GroupKindPromote: true, GroupKindDemote: true,
	GroupKindCreate: true, GroupKindSetName: true, GroupKindSetTopic: true, GroupKindInviteGet: true, GroupKindInviteReset: true,
	GroupKindSetPhoto: true, GroupKindRemovePhoto: true}

// Text limits (name: WhatsApp currently accepts up to 100 characters; description up to 2048).
const (
	MaxGroupNameRunes  = 100
	MaxGroupTopicRunes = 2048
)

type GroupLimits struct {
	MaxPerCall            int `json:"max_participants_per_call"`
	OpsPerHour            int `json:"ops_per_hour"`
	OpsPerDay             int `json:"ops_per_day"`
	ParticipantsPerHour   int `json:"participants_per_hour"`
	ParticipantsPerDay    int `json:"participants_per_day"`
	NewParticipantsPerDay int `json:"new_participants_per_day"`
	InvitePerHour         int `json:"invite_link_per_hour"`
	CreatePerDay          int `json:"create_per_day"`
	PhotoPerHour          int `json:"photo_per_hour"` // group_set_photo + group_remove_photo
	PhotoPerDay           int `json:"photo_per_day"`
}

// DefaultGroupLimits — conservative: adding unknown people to groups is a classic spam signal for WhatsApp.
func DefaultGroupLimits() GroupLimits {
	return GroupLimits{MaxPerCall: 20, OpsPerHour: 20, OpsPerDay: 60, ParticipantsPerHour: 30, ParticipantsPerDay: 100,
		NewParticipantsPerDay: 10, InvitePerHour: 10, CreatePerDay: 3, PhotoPerHour: 5, PhotoPerDay: 20}
}

type GroupConfig struct {
	Enabled bool
	Limits  GroupLimits
	// MaxImageBytes: limit on the image bytes of group_set_photo (the same as for inline sends,
	// mcp.inline_max_upload_bytes); 0 = GroupPhotoDefaultMax (2 MiB).
	MaxImageBytes int64
}

type GroupService struct {
	Svc    *Service // DB, kill switch, queue, audit, clock, automatic kill switch
	Client wa.GroupAdminClient
	Cfg    GroupConfig
}

// GroupRequest — one group management operation.
type GroupRequest struct {
	Tool, KeyID, IP, ClientRequestID string
	DryRun                           bool
	Kind                             string   // GroupKind*
	GroupJID                         string   // all except group_create
	Participants                     []string // add/remove/promote/demote/create: JID (@s.whatsapp.net/@lid) or E.164
	Name                             string   // group_create, group_set_name
	Topic                            string   // group_set_topic (empty = clear the description)
	ImageBase64                      string   // group_set_photo: base64 image (never logged or stored)
	ImageMime                        string   // group_set_photo: image/jpeg | image/png
}

// ParticipantUntrusted — participant name according to the archive (filled in by the MCP layer).
type ParticipantUntrusted struct {
	Name string `json:"name,omitempty"`
}

// ParticipantOutcome — per-participant result. Full JID (the MCP client needs it); it never appears in the LOGS.
type ParticipantOutcome struct {
	Input           string               `json:"input" jsonschema:"the requested value (normalized)"`
	JID             string               `json:"jid" jsonschema:"JID used in the request to WhatsApp"`
	Status          string               `json:"status" jsonschema:"ok|error|skipped|would_apply|unknown"`
	Code            string               `json:"code,omitempty" jsonschema:"e.g. privacy_restricted, not_found, already_participant, not_participant, already_admin, not_admin"`
	WACode          int                  `json:"wa_code,omitempty" jsonschema:"numeric code returned by WhatsApp (403, 404, 409…)"`
	Message         string               `json:"message,omitempty" jsonschema:"fixed server text (never third-party content)"`
	InvitePossible  bool                 `json:"invite_possible,omitempty" jsonschema:"privacy prevents adding, but WhatsApp allows INVITING this person; the server never sends the invite on its own"`
	InviteExpiresAt *contract.Timestamp  `json:"invite_expires_at,omitempty"`
	Untrusted       ParticipantUntrusted `json:"untrusted_content"`
}

type GroupSummary struct {
	Requested int `json:"requested"`
	OK        int `json:"ok"`
	Failed    int `json:"failed"`
	Skipped   int `json:"skipped"`
}

type GroupQuota struct {
	OpsHourRemaining            int `json:"ops_hour_remaining"`
	OpsDayRemaining             int `json:"ops_day_remaining"`
	ParticipantsHourRemaining   int `json:"participants_hour_remaining"`
	ParticipantsDayRemaining    int `json:"participants_day_remaining"`
	NewParticipantsDayRemaining int `json:"new_participants_day_remaining"`
	InviteHourRemaining         int `json:"invite_link_hour_remaining"`
	PhotoHourRemaining          int `json:"photo_hour_remaining"`
	PhotoDayRemaining           int `json:"photo_day_remaining"`
}

// GroupResult — response of the group management tools. ok=true means the request was processed
// (the WhatsApp call did not fail as a whole); each participant's result comes in participants.
type GroupResult struct {
	OK                  bool                 `json:"ok"`
	DryRun              bool                 `json:"dry_run,omitempty"`
	Action              string               `json:"action"`
	Status              string               `json:"status" jsonschema:"done|partial|failed|nothing_to_do|would_apply|pending"`
	GroupJID            string               `json:"group_jid,omitempty"`
	AuditID             int64                `json:"audit_id,omitempty"`
	Duplicate           bool                 `json:"duplicate"`
	AdminCheck          string               `json:"admin_check,omitempty" jsonschema:"live (checked on WhatsApp) | archive (archive only, dry_run) | archive_unknown"`
	Participants        []ParticipantOutcome `json:"participants,omitempty"`
	Summary             *GroupSummary        `json:"summary,omitempty"`
	InviteLink          string               `json:"invite_link,omitempty" jsonschema:"SECRET: anyone with the link can join the group; do not share it unless the owner asks"`
	InviteLinkOmitted   bool                 `json:"invite_link_omitted,omitempty" jsonschema:"idempotent repeat: the link is never stored; use group_get_invite_link"`
	PreviousLinkRevoked bool                 `json:"previous_link_revoked,omitempty"`
	PictureID           string               `json:"picture_id,omitempty" jsonschema:"group_set_photo: id of the new photo returned by WhatsApp; group_remove_photo: remove"`
	Image               *GroupImageInfo      `json:"image,omitempty" jsonschema:"group_set_photo: the processed image (square JPEG) that was/would be sent"`
	Quota               GroupQuota           `json:"quota"`
	// Free-form (untrusted) content for the MCP layer to put in untrusted_content; never serialised here.
	GroupName string `json:"-"`
}

// ---------- utilities ----------

func (g *GroupService) limits() GroupLimits {
	L := g.Cfg.Limits
	if L.MaxPerCall <= 0 {
		L.MaxPerCall = DefaultGroupLimits().MaxPerCall
	}
	return L
}

func errRule(code, rule string, extra map[string]any) *Err {
	return &Err{Code: code, Rule: rule, Extra: extra}
}

func validGroupName(n string) bool {
	if strings.TrimSpace(n) == "" || len([]rune(n)) > MaxGroupNameRunes {
		return false
	}
	for _, c := range n {
		if unicode.IsControl(c) {
			return false
		}
	}
	return true
}

func validGroupTopic(t string) bool {
	if len([]rune(t)) > MaxGroupTopicRunes {
		return false
	}
	for _, c := range t {
		if unicode.IsControl(c) && c != '\n' && c != '\r' && c != '\t' {
			return false
		}
	}
	return true
}

// gpart — normalised participant.
type gpart struct {
	Input  string
	JID    string // canonical: PN when known (LID converted via lid_pn_map), otherwise the given JID
	Alt    string // the other form (LID ↔ PN), if known
	ChatID int64
}

func (g *GroupService) ownJIDs(ctx context.Context) (string, string) {
	pn, lid := "", ""
	if g.Client != nil {
		pn, lid = g.Client.OwnJIDs()
	}
	if pn == "" {
		_ = g.Svc.DB.QueryRowContext(ctx, `SELECT value FROM sync_state WHERE key='own_pn'`).Scan(&pn)
	}
	return pn, lid
}

func isOwn(j, pn, lid string) bool {
	return j != "" && (j == pn || (lid != "" && j == lid))
}

// normParticipants validates, normalises (E.164 → PN; LID → PN if the map knows it), rejects the own number and deduplicates.
func (g *GroupService) normParticipants(ctx context.Context, in []string, ownPN, ownLID string) ([]gpart, *Err) {
	db := g.Svc.DB
	seen := map[string]bool{}
	var out []gpart
	for i, raw := range in {
		s := strings.TrimSpace(raw)
		p := gpart{Input: s}
		switch {
		case e164Re.MatchString(s):
			p.JID = strings.TrimPrefix(s, "+") + "@s.whatsapp.net"
		case pnRe.MatchString(s):
			p.JID = s
		case lidRe.MatchString(s):
			p.JID = s
			var pn string
			if db.QueryRowContext(ctx, `SELECT pn_jid FROM lid_pn_map WHERE lid_jid=? ORDER BY observed_ts DESC LIMIT 1`, s).Scan(&pn) == nil && pn != "" {
				p.JID, p.Alt = pn, s
			}
		default: // names, groups, JIDs with device, broadcast/newsletter, unknown formats
			return nil, errRule("invalid_argument", "participant_invalid", map[string]any{"index": i})
		}
		if p.Alt == "" && strings.HasSuffix(p.JID, "@s.whatsapp.net") {
			var lid string
			if db.QueryRowContext(ctx, `SELECT lid_jid FROM lid_pn_map WHERE pn_jid=? ORDER BY observed_ts DESC LIMIT 1`, p.JID).Scan(&lid) == nil {
				p.Alt = lid
			}
		}
		if isOwn(p.JID, ownPN, ownLID) || isOwn(p.Alt, ownPN, ownLID) {
			return nil, errRule("invalid_argument", "own_number", map[string]any{"index": i})
		}
		if seen[p.JID] || (p.Alt != "" && seen[p.Alt]) {
			continue // duplicate (same person by PN, LID or E.164)
		}
		seen[p.JID] = true
		if p.Alt != "" {
			seen[p.Alt] = true
		}
		out = append(out, p)
	}
	return out, nil
}

// checkParticipantsDenied: the exclusion list (mcp_denied) blocks any operation on the person;
// send_blocked blocks adding them (add/create).
func (g *GroupService) checkParticipantsDenied(ctx context.Context, ps []gpart, adding bool) *Err {
	for i := range ps {
		p := &ps[i]
		for _, j := range []string{p.JID, p.Alt} {
			if j == "" {
				continue
			}
			var id int64
			var denied, blocked int
			if g.Svc.DB.QueryRowContext(ctx, `SELECT id, mcp_denied, send_blocked FROM chats WHERE jid=?`, j).Scan(&id, &denied, &blocked) != nil {
				continue
			}
			if p.ChatID == 0 {
				p.ChatID = id
			}
			if denied == 1 {
				return errRule("chat_denied", "participant_denied", map[string]any{"index": i})
			}
			if blocked == 1 && adding {
				return errRule("recipient_not_allowed", "participant_blocked", map[string]any{"index": i})
			}
		}
	}
	return nil
}

// checkGroup: the group must exist in the archive (the owner is/was in it), not be excluded, and be of type group.
func (g *GroupService) checkGroup(ctx context.Context, jid string) (int64, *Err) {
	if !groupRe.MatchString(jid) {
		return 0, errRule("invalid_argument", "group_jid", nil)
	}
	var id int64
	var typ string
	var denied, blocked int
	err := g.Svc.DB.QueryRowContext(ctx, `SELECT id, type, mcp_denied, send_blocked FROM chats WHERE jid=?`, jid).Scan(&id, &typ, &denied, &blocked)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return 0, E("not_found")
	case err != nil:
		return 0, E("internal")
	case denied == 1:
		return id, E("chat_denied")
	case typ != "group":
		return id, errRule("recipient_not_allowed", "group_type", nil) // communities/announcements: out of scope
	case blocked == 1:
		return id, errRule("recipient_not_allowed", "send_blocked", nil)
	}
	return id, nil
}

// archiveRole: the owner's role according to the archive (dry_run; may be outdated). admin|member|absent|unknown.
func (g *GroupService) archiveRole(ctx context.Context, chatID int64, pn, lid string) string {
	var n int
	_ = g.Svc.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM chat_participants WHERE chat_id=? AND left_ts IS NULL`, chatID).Scan(&n)
	if n == 0 {
		return "unknown"
	}
	var role string
	err := g.Svc.DB.QueryRowContext(ctx, `SELECT role FROM chat_participants WHERE chat_id=? AND left_ts IS NULL AND jid IN (?,?) ORDER BY role='member' LIMIT 1`, chatID, pn, lid).Scan(&role)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "absent"
	case err != nil:
		return "unknown"
	case role == "admin" || role == "superadmin":
		return "admin"
	}
	return "member"
}

func findMember(st *wa.GroupState, ids ...string) *wa.GroupMember {
	if st == nil {
		return nil
	}
	for i := range st.Participants {
		m := &st.Participants[i]
		for _, id := range ids {
			if id != "" && (m.JID == id || m.PhoneJID == id || m.LIDJID == id) {
				return m
			}
		}
	}
	return nil
}

// ---------- errors ----------

// groupErrCode: code stored in the audit/outbox for a failed WhatsApp call.
func groupErrCode(err error) string {
	switch {
	case errors.Is(err, wa.ErrGroupNotFound):
		return "not_found"
	case errors.Is(err, wa.ErrGroupNotMember):
		return "not_in_group"
	case errors.Is(err, wa.ErrGroupForbidden):
		return "group_forbidden"
	case errors.Is(err, wa.ErrGroupRejected):
		return "group_rejected"
	case errors.Is(err, wa.ErrGroupInvalidImage):
		return "invalid_image"
	}
	return classify(err) // timeout | not_connected | server_error
}

// groupToolErr: audit code → tool error.
func groupToolErr(code string) *Err {
	switch code {
	case "not_found", "not_in_group", "not_group_admin", "group_forbidden", "not_connected", "kill_switch_active", "duplicate_request", "invalid_argument":
		return E(code)
	case "group_rejected":
		return errRule("invalid_argument", "rejected_by_whatsapp", nil)
	case "invalid_image":
		return errRule("invalid_argument", "invalid_image", nil) // WhatsApp rejected the image
	}
	return E("internal")
}

var participantMsgs = map[string]string{
	"already_participant": "Already a participant of the group; nothing to do.",
	"not_participant":     "Not a participant of the group; nothing to do.",
	"already_admin":       "Already an admin of the group; nothing to do.",
	"not_admin":           "Not an admin of the group; nothing to do.",
	"privacy_restricted":  "This person's privacy settings do not allow the owner to add them directly.",
	"privacy_invite":      "This person's privacy settings do not allow adding them directly; WhatsApp allows sending them an INVITE (not sent).",
	"not_found":           "Number does not exist on WhatsApp or was not found.",
	"conflict":            "The participant is already in the requested state.",
	"not_authorized":      "WhatsApp rejected the change for this participant (not authorized).",
	"bad_request":         "WhatsApp rejected the request for this participant.",
	"not_acceptable":      "WhatsApp did not accept this participant.",
	"server_error":        "WhatsApp server error for this participant.",
	"error":               "WhatsApp returned an error for this participant.",
	"no_result":           "WhatsApp returned no result for this participant; check with get_group_info.",
	"would_apply":         "Dry-run: would be requested from WhatsApp.",
}

// waParticipantCode translates WhatsApp's numeric code (per participant).
func waParticipantCode(n int, kind string) string {
	adding := kind == GroupKindAdd || kind == GroupKindCreate
	switch {
	case n == 400:
		return "bad_request"
	case n == 401:
		return "not_authorized"
	case n == 403 && adding:
		return "privacy_restricted"
	case n == 403:
		return "not_authorized"
	case n == 404:
		return "not_found"
	case n == 406:
		return "not_acceptable"
	case n == 409 && adding:
		return "already_participant"
	case n == 409:
		return "conflict"
	case n >= 500:
		return "server_error"
	}
	return "error"
}

// ---------- limits ----------

const groupCond = `substr(content_kind,1,6) = 'group_'`

const photoCond = `content_kind IN ('group_set_photo','group_remove_photo')`

type grule struct {
	name   string
	window time.Duration
	max    int
	expr   string // COUNT(*) or SUM(column)
	cond   string
	add    int
}

func (g *GroupService) used(ctx context.Context, since time.Time, expr, cond string) (int, int64) {
	var n int
	var minTS int64
	_ = g.Svc.DB.QueryRowContext(ctx, `SELECT COALESCE(`+expr+`,0), COALESCE(MIN(ts),0) FROM send_audit WHERE outcome='sent' AND ts > ? AND `+cond,
		since.UnixMilli()).Scan(&n, &minTS)
	return n, minTS
}

func (g *GroupService) rules(kind string, n, nNew int) []grule {
	L := g.limits()
	opsCond := groupCond + ` AND content_kind != 'group_invite_get'`
	partCond := `content_kind IN ('group_add','group_remove','group_promote','group_demote','group_create')`
	var rs []grule
	if kind != GroupKindInviteGet {
		rs = append(rs, grule{"group_ops_per_hour", time.Hour, L.OpsPerHour, "COUNT(*)", opsCond, 1},
			grule{"group_ops_per_day", 24 * time.Hour, L.OpsPerDay, "COUNT(*)", opsCond, 1})
	}
	if kind == GroupKindInviteGet || kind == GroupKindInviteReset {
		rs = append(rs, grule{"group_invite_link_per_hour", time.Hour, L.InvitePerHour, "COUNT(*)", `content_kind IN ('group_invite_get','group_invite_reset')`, 1})
	}
	if kind == GroupKindCreate {
		rs = append(rs, grule{"group_create_per_day", 24 * time.Hour, L.CreatePerDay, "COUNT(*)", `content_kind='group_create'`, 1})
	}
	if kind == GroupKindSetPhoto || kind == GroupKindRemovePhoto {
		rs = append(rs, grule{"group_photo_per_hour", time.Hour, L.PhotoPerHour, "COUNT(*)", photoCond, 1},
			grule{"group_photo_per_day", 24 * time.Hour, L.PhotoPerDay, "COUNT(*)", photoCond, 1})
	}
	if n > 0 {
		rs = append(rs, grule{"group_participants_per_hour", time.Hour, L.ParticipantsPerHour, "SUM(participants)", partCond, n},
			grule{"group_participants_per_day", 24 * time.Hour, L.ParticipantsPerDay, "SUM(participants)", partCond, n})
	}
	if nNew > 0 {
		rs = append(rs, grule{"group_new_participants_per_day", 24 * time.Hour, L.NewParticipantsPerDay, "SUM(participants_new)", partCond, nNew})
	}
	return rs
}

func (g *GroupService) checkLimits(ctx context.Context, kind string, n, nNew int) *Err {
	now := g.Svc.now()
	for _, r := range g.rules(kind, n, nNew) {
		if r.max <= 0 {
			continue
		}
		used, minTS := g.used(ctx, now.Add(-r.window), r.expr, r.cond)
		if used+r.add > r.max {
			ra := int(r.window.Seconds())
			if minTS > 0 {
				ra = int(time.UnixMilli(minTS).Add(r.window).Sub(now).Seconds())
			}
			if ra < 1 {
				ra = 1
			}
			return &Err{Code: "rate_limited", RetryAfter: ra, Rule: r.name}
		}
	}
	return nil
}

func (g *GroupService) quota(ctx context.Context) GroupQuota {
	now := g.Svc.now()
	L := g.limits()
	opsCond := groupCond + ` AND content_kind != 'group_invite_get'`
	partCond := `content_kind IN ('group_add','group_remove','group_promote','group_demote','group_create')`
	rem := func(max int, window time.Duration, expr, cond string) int {
		u, _ := g.used(ctx, now.Add(-window), expr, cond)
		if v := max - u; v > 0 {
			return v
		}
		return 0
	}
	return GroupQuota{
		OpsHourRemaining:            rem(L.OpsPerHour, time.Hour, "COUNT(*)", opsCond),
		OpsDayRemaining:             rem(L.OpsPerDay, 24*time.Hour, "COUNT(*)", opsCond),
		ParticipantsHourRemaining:   rem(L.ParticipantsPerHour, time.Hour, "SUM(participants)", partCond),
		ParticipantsDayRemaining:    rem(L.ParticipantsPerDay, 24*time.Hour, "SUM(participants)", partCond),
		NewParticipantsDayRemaining: rem(L.NewParticipantsPerDay, 24*time.Hour, "SUM(participants_new)", partCond),
		InviteHourRemaining:         rem(L.InvitePerHour, time.Hour, "COUNT(*)", `content_kind IN ('group_invite_get','group_invite_reset')`),
		PhotoHourRemaining:          rem(L.PhotoPerHour, time.Hour, "COUNT(*)", photoCond),
		PhotoDayRemaining:           rem(L.PhotoPerDay, 24*time.Hour, "COUNT(*)", photoCond),
	}
}

// GroupQuotaReport — part of get_send_quota.
type GroupQuotaReport struct {
	Enabled bool        `json:"enabled"`
	Limits  GroupLimits `json:"limits"`
	Remain  GroupQuota  `json:"remaining"`
}

func (g *GroupService) Report(ctx context.Context) *GroupQuotaReport {
	return &GroupQuotaReport{Enabled: g.Cfg.Enabled && g.Svc.Cfg.Enabled, Limits: g.limits(), Remain: g.quota(ctx)}
}

// ---------- audit ----------

type gaudit struct {
	to, preview, sha string
	n, nNew          int
	targets          string
	bytes            int // group_set_photo: size of the final JPEG (the bytes are never stored)
}

func (g *GroupService) insertAudit(ctx context.Context, r *GroupRequest, a gaudit, outcome, reason string, latency int64) int64 {
	if a.to == "" {
		a.to = "invalid"
	}
	var n, nNew any
	if a.n > 0 {
		n = a.n
	}
	if a.nNew > 0 {
		nNew = a.nNew
	}
	res, err := g.Svc.DB.ExecContext(ctx, `INSERT INTO send_audit(ts,key_id,remote_ip,tool,to_jid,recipient_kind,content_kind,content_preview,content_sha256,bytes,outcome,block_reason,client_request_id,latency_ms,participants,participants_new,targets)
		VALUES(?,?,?,?,?,'group',?,?,?,?,?,?,?,?,?,?,?)`, g.Svc.now().UnixMilli(), r.KeyID, nz(r.IP), r.Tool, truncate(a.to, 64), r.Kind, nz(a.preview), nz(a.sha),
		a.bytes, outcome, nz(reason), nz(r.ClientRequestID), latency, n, nNew, nz(truncate(a.targets, 4000)))
	if err != nil {
		g.Svc.log().Error("send_audit (group)", "err", err)
		return 0
	}
	id, _ := res.LastInsertId()
	return id
}

func groupPreview(r *GroupRequest, n int) string {
	switch r.Kind {
	case GroupKindCreate, GroupKindSetName:
		return Preview(r.Name)
	case GroupKindSetTopic:
		if strings.TrimSpace(r.Topic) == "" {
			return "[delete description]"
		}
		return Preview(r.Topic)
	case GroupKindInviteGet:
		return "[invite link: get]"
	case GroupKindInviteReset:
		return "[invite link: revoke and generate new]"
	case GroupKindSetPhoto:
		return "[group photo: new]"
	case GroupKindRemovePhoto:
		return "[group photo: remove]"
	}
	return fmt.Sprintf("[%s %d participant(s)]", groupParticipantAction[r.Kind], n)
}

// ---------- idempotency ----------

func (g *GroupService) previous(ctx context.Context, r *GroupRequest, reqHash string) (GroupResult, *Err, bool) {
	var sha, state, toJID string
	var errCode, rj sql.NullString
	err := g.Svc.DB.QueryRowContext(ctx, `SELECT request_sha256, state, to_jid, error_code, result_json FROM outbox WHERE key_id=? AND client_request_id=?`,
		r.KeyID, r.ClientRequestID).Scan(&sha, &state, &toJID, &errCode, &rj)
	if err != nil {
		return GroupResult{}, nil, false
	}
	if sha != reqHash {
		return GroupResult{}, E("duplicate_request"), true
	}
	switch state {
	case "sent":
		var res GroupResult
		if rj.Valid {
			_ = json.Unmarshal([]byte(rj.String), &res)
		}
		res.OK, res.Duplicate = true, true
		if res.Action == "" {
			res.Action = r.Kind
		}
		if res.Status == "" {
			res.Status = "done"
		}
		if res.GroupJID == "" && strings.HasSuffix(toJID, "@g.us") {
			res.GroupJID = toJID
		}
		res.Quota = g.quota(ctx)
		return res, nil, true
	case "pending", "sending":
		gj := ""
		if strings.HasSuffix(toJID, "@g.us") {
			gj = toJID
		}
		return GroupResult{OK: true, Duplicate: true, Action: r.Kind, Status: "pending", GroupJID: gj, Quota: g.quota(ctx)}, nil, true
	}
	// failed/blocked earlier: returns the same failure (does not repeat the operation with the same id)
	return GroupResult{}, groupToolErr(errCode.String), true
}

// ---------- pipeline ----------

// Execute applies the guards and runs the operation. Serialised with sends (same Service mutex).
func (g *GroupService) Execute(ctx context.Context, r GroupRequest) (GroupResult, *Err) {
	s := g.Svc
	s.mu.Lock()
	defer s.mu.Unlock()
	start := s.now()
	if !groupKnownKinds[r.Kind] {
		return GroupResult{}, E("invalid_argument")
	}
	isCreate := r.Kind == GroupKindCreate
	action, isPartOp := groupParticipantAction[r.Kind]
	usesParticipants := isPartOp || isCreate
	adding := r.Kind == GroupKindAdd || isCreate
	a := gaudit{to: strings.TrimSpace(r.GroupJID)}
	if isCreate {
		a.to = "group:new"
	}
	block := func(e *Err) (GroupResult, *Err) {
		if !r.DryRun {
			reason := e.Code
			if e.Rule != "" {
				reason += ":" + e.Rule
			}
			g.insertAudit(ctx, &r, a, "blocked", reason, s.now().Sub(start).Milliseconds())
			s.autoGuards(ctx, e.Code)
		}
		return GroupResult{}, e
	}

	// 1. kill switch (any state ≠ off: read_only, halt, KILL sentinel)
	if s.KS != nil {
		ks, err := s.KS.Get(ctx)
		if err != nil {
			return block(E("internal"))
		}
		if ks.State != "off" {
			return block(&Err{Code: "kill_switch_active", Extra: map[string]any{"state": ks.State}})
		}
	}
	// 2. configuration
	if !s.Cfg.Enabled {
		return block(errRule("disabled", "send_disabled", nil))
	}
	if !g.Cfg.Enabled {
		return block(errRule("disabled", "groups_disabled", nil))
	}
	// 3. validation
	ownPN, ownLID := g.ownJIDs(ctx)
	var chatID int64
	if !isCreate {
		id, e := g.checkGroup(ctx, a.to)
		if e != nil {
			return block(e)
		}
		chatID = id
	}
	name := strings.TrimSpace(r.Name)
	switch r.Kind {
	case GroupKindCreate, GroupKindSetName:
		if !validGroupName(name) {
			return block(errRule("invalid_argument", "name", map[string]any{"max_chars": MaxGroupNameRunes}))
		}
	case GroupKindSetTopic:
		if !validGroupTopic(r.Topic) {
			return block(errRule("invalid_argument", "description", map[string]any{"max_chars": MaxGroupTopicRunes}))
		}
	}
	isPhoto := r.Kind == GroupKindSetPhoto || r.Kind == GroupKindRemovePhoto
	if r.Kind != GroupKindSetPhoto && (r.ImageBase64 != "" || r.ImageMime != "") {
		return block(errRule("invalid_argument", "image_not_allowed", nil))
	}
	a.preview = groupPreview(&r, len(r.Participants))
	if r.Kind == GroupKindCreate || r.Kind == GroupKindSetName {
		a.sha = Hash(name)
	} else if r.Kind == GroupKindSetTopic {
		a.sha = Hash(r.Topic)
	}
	// photo: validate/process the image right here (also in dry_run); only the sha256 and size reach the audit
	var photo *groupPhoto
	if r.Kind == GroupKindSetPhoto {
		var e *Err
		if photo, e = processGroupPhoto(r.ImageBase64, r.ImageMime, g.Cfg.MaxImageBytes); e != nil {
			return block(e)
		}
		a.sha, a.bytes = photo.Info.SHA256, photo.Info.Bytes
		a.preview = fmt.Sprintf("[group photo: %dx%d, %d KB]", photo.Info.Width, photo.Info.Height, (photo.Info.Bytes+1023)/1024)
	}
	var ps []gpart
	if usesParticipants {
		var e *Err
		ps, e = g.normParticipants(ctx, r.Participants, ownPN, ownLID)
		if e != nil {
			return block(e)
		}
		L := g.limits()
		if len(ps) == 0 && !isCreate {
			return block(errRule("invalid_argument", "participants_required", nil))
		}
		if len(ps) > L.MaxPerCall {
			return block(errRule("invalid_argument", "max_participants_per_call", map[string]any{"max": L.MaxPerCall}))
		}
		jids := make([]string, len(ps))
		for i, p := range ps {
			jids[i] = p.JID
		}
		a.n, a.targets = len(ps), strings.Join(jids, ",")
		a.preview = groupPreview(&r, len(ps))
		if e := g.checkParticipantsDenied(ctx, ps, adding); e != nil {
			return block(e)
		}
		if adding {
			for i := range ps {
				p := &ps[i]
				known := s.isKnown(ctx, &target{JID: p.JID, ChatID: p.ChatID})
				if !known && p.Alt != "" {
					known = s.isKnown(ctx, &target{JID: p.Alt})
				}
				if !known {
					a.nNew++ // unknown to the archive: counts towards new_participants_per_day
				}
			}
		}
	} else if len(r.Participants) > 0 {
		return block(errRule("invalid_argument", "participants_not_allowed", nil))
	}
	sorted := strings.Split(a.targets, ",")
	sort.Strings(sorted)
	reqHash := Hash(r.Tool, r.Kind, a.to, strings.Join(sorted, ","), name, r.Topic)
	if photo != nil {
		// the image enters via the sha256 of the INPUT (never the bytes): same id with a different image → duplicate_request
		reqHash = Hash(reqHash, "image", photo.InputSHA)
	}
	// 4. idempotency (querying the link is a read: does not use client_request_id)
	if r.ClientRequestID != "" && r.Kind != GroupKindInviteGet {
		if res, e, found := g.previous(ctx, &r, reqHash); found {
			if e != nil {
				return block(e)
			}
			return res, nil
		}
	}
	// 5. own limits (group operations do not consume the message quota, nor are they exempt)
	if e := g.checkLimits(ctx, r.Kind, a.n, a.nNew); e != nil {
		return block(e)
	}
	needsAdmin := isPartOp || r.Kind == GroupKindInviteGet || r.Kind == GroupKindInviteReset
	res := GroupResult{OK: true, Action: r.Kind}
	if photo != nil {
		info := photo.Info
		res.Image = &info
	}
	if !isCreate {
		res.GroupJID = a.to
	} else {
		res.GroupName = name
	}
	// 6. dry_run: nothing is requested from WhatsApp; the owner's role is checked against the archive (may be outdated)
	if r.DryRun {
		res.DryRun, res.Status = true, "would_apply"
		if !isCreate {
			switch g.archiveRole(ctx, chatID, ownPN, ownLID) {
			case "absent":
				return GroupResult{}, errRule("not_in_group", "archive", nil)
			case "member":
				if needsAdmin {
					return GroupResult{}, errRule("not_group_admin", "archive", nil)
				}
				res.AdminCheck = "archive"
			case "admin":
				res.AdminCheck = "archive"
			default:
				res.AdminCheck = "archive_unknown"
			}
		}
		for _, p := range ps {
			res.Participants = append(res.Participants, ParticipantOutcome{Input: p.Input, JID: p.JID, Status: "would_apply", Message: participantMsgs["would_apply"]})
		}
		if usesParticipants {
			res.Summary = &GroupSummary{Requested: len(ps)}
		}
		res.Quota = g.quota(ctx)
		return res, nil
	}
	if g.Client == nil || !g.Client.IsConnected() {
		return block(E("not_connected"))
	}
	// 7. live state: the owner must be in the group and be an admin when the operation requires it
	var st *wa.GroupState
	if !isCreate {
		lctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		var err error
		st, err = g.Client.GroupState(lctx, a.to)
		cancel()
		if err != nil {
			return block(groupToolErr(groupErrCode(err)))
		}
		me := findMember(st, ownPN, ownLID)
		if me == nil {
			return block(E("not_in_group"))
		}
		if needsAdmin && !me.IsAdmin {
			return block(E("not_group_admin"))
		}
		// name, description and photo are "group data": with the group locked only admins can change them
		if (r.Kind == GroupKindSetName || r.Kind == GroupKindSetTopic || isPhoto) && st.Locked && !me.IsAdmin {
			return block(errRule("not_group_admin", "group_locked", nil))
		}
		res.AdminCheck = "live"
		res.GroupName = st.Name
	}
	// 8. per-participant plan (whatever is already in the requested state is not sent to WhatsApp)
	outcomes := make([]ParticipantOutcome, len(ps))
	var apply []string
	var applyIdx []int
	for i, p := range ps {
		o := ParticipantOutcome{Input: p.Input, JID: p.JID}
		m := findMember(st, p.JID, p.Alt)
		skip := ""
		switch r.Kind {
		case GroupKindAdd:
			if m != nil {
				skip = "already_participant"
			}
		case GroupKindRemove:
			if m == nil {
				skip = "not_participant"
			}
		case GroupKindPromote:
			if m == nil {
				skip = "not_participant"
			} else if m.IsAdmin {
				skip = "already_admin"
			}
		case GroupKindDemote:
			if m == nil {
				skip = "not_participant"
			} else if !m.IsAdmin {
				skip = "not_admin"
			}
		}
		if m != nil && r.Kind != GroupKindAdd {
			o.JID = m.JID // the address the group uses (PN or LID)
		}
		if skip != "" {
			o.Status, o.Code, o.Message = "skipped", skip, participantMsgs[skip]
		} else {
			apply = append(apply, o.JID)
			applyIdx = append(applyIdx, i)
		}
		outcomes[i] = o
	}
	// 9. 'pending' audit + outbox (trail if the process dies; Recover marks it as interrupted)
	auditID := g.insertAudit(ctx, &r, a, "pending", "", 0)
	var outboxID int64
	if ob, err := s.DB.ExecContext(ctx, `INSERT INTO outbox(client_request_id,key_id,tool,to_jid,request_sha256,state,created_ts,updated_ts) VALUES(?,?,?,?,?,'sending',?,?)`,
		nz(r.ClientRequestID), r.KeyID, r.Tool, a.to, reqHash, s.now().UnixMilli(), s.now().UnixMilli()); err == nil {
		outboxID, _ = ob.LastInsertId()
		_, _ = s.DB.ExecContext(ctx, `UPDATE send_audit SET outbox_id=? WHERE id=?`, outboxID, auditID)
	}
	willCall := !(isPartOp && len(apply) == 0)
	// 10. queue: minimum interval + jitter (like sends) and kill switch again
	if willCall {
		gap := time.Duration(s.Cfg.Limits.MinGapMS) * time.Millisecond
		if s.Cfg.Limits.JitterMS > 0 {
			gap += time.Duration(rand.Intn(s.Cfg.Limits.JitterMS)) * time.Millisecond
		}
		if wait := s.last.Add(gap).Sub(s.now()); wait > 0 && !s.last.IsZero() {
			if err := s.sleep(ctx, wait); err != nil {
				s.finish(ctx, auditID, outboxID, "failed", "cancelled", nil, start)
				return GroupResult{}, E("internal")
			}
		}
		if s.KS != nil {
			if ks, _ := s.KS.Get(ctx); ks.State != "off" {
				s.finish(ctx, auditID, outboxID, "blocked", "kill_switch_active", nil, start)
				return GroupResult{}, &Err{Code: "kill_switch_active", Extra: map[string]any{"state": ks.State}}
			}
		}
	}
	// 11. WhatsApp call
	sctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	var results []wa.GroupParticipantResult
	var link, pictureID string
	var created *wa.GroupState
	var callErr error
	if willCall {
		switch r.Kind {
		case GroupKindAdd, GroupKindRemove, GroupKindPromote, GroupKindDemote:
			results, callErr = g.Client.UpdateGroupParticipants(sctx, a.to, apply, action)
		case GroupKindCreate:
			created, results, callErr = g.Client.CreateGroup(sctx, name, apply)
		case GroupKindSetName:
			callErr = g.Client.SetGroupName(sctx, a.to, name)
		case GroupKindSetTopic:
			callErr = g.Client.SetGroupTopic(sctx, a.to, r.Topic)
		case GroupKindInviteGet, GroupKindInviteReset:
			link, callErr = g.Client.GroupInviteLink(sctx, a.to, r.Kind == GroupKindInviteReset)
		case GroupKindSetPhoto:
			pictureID, callErr = g.Client.SetGroupPhoto(sctx, a.to, photo.JPEG)
		case GroupKindRemovePhoto:
			pictureID, callErr = g.Client.SetGroupPhoto(sctx, a.to, nil)
		}
		s.last = s.now()
	}
	if callErr != nil {
		code := groupErrCode(callErr)
		s.log().Warn("group operation failed", "tool", r.Tool, "code", code, "audit_id", auditID)
		s.finish(ctx, auditID, outboxID, "failed", code, nil, start)
		// only transport/server failures count towards the automatic kill switch (semantic rejections do not)
		if code == "timeout" || code == "server_error" || code == "not_connected" {
			s.consecFails++
			if s.consecFails >= 3 {
				s.engage(ctx, "read_only", "3 consecutive send failures", "auto:send_failures")
			}
		}
		return GroupResult{}, groupToolErr(code)
	}
	if willCall {
		s.consecFails = 0
	}
	// 12. per-participant result
	for k, i := range applyIdx {
		o := &outcomes[i]
		p := ps[i]
		var pr *wa.GroupParticipantResult
		for j := range results {
			x := &results[j]
			if hit(x, apply[k]) || hit(x, p.JID) || hit(x, p.Alt) {
				pr = x
				break
			}
		}
		switch {
		case pr == nil:
			o.Status, o.Code, o.Message = "unknown", "no_result", participantMsgs["no_result"]
		case pr.Error == 0:
			o.Status = "ok"
		default:
			c := waParticipantCode(pr.Error, r.Kind)
			o.Status, o.Code, o.WACode, o.Message = "error", c, pr.Error, participantMsgs[c]
			if c == "already_participant" {
				o.Status = "skipped"
			}
			if pr.AddRequest {
				o.InvitePossible, o.Message = true, participantMsgs["privacy_invite"]
				if !pr.AddRequestExpires.IsZero() {
					ts := contract.TS(pr.AddRequestExpires.UnixMilli(), s.Loc)
					o.InviteExpiresAt = &ts
				}
			}
		}
	}
	if usesParticipants {
		sum := &GroupSummary{Requested: len(ps)}
		for _, o := range outcomes {
			switch o.Status {
			case "ok":
				sum.OK++
			case "skipped":
				sum.Skipped++
			default:
				sum.Failed++
			}
		}
		res.Participants, res.Summary = outcomes, sum
		switch {
		case !willCall || (!isCreate && sum.OK == 0 && sum.Failed == 0): // creating without participants is 'done'
			res.Status = "nothing_to_do"
		case sum.Failed == 0:
			res.Status = "done"
		case sum.OK == 0:
			res.Status = "failed"
		default:
			res.Status = "partial"
		}
	} else {
		res.Status = "done"
	}
	switch r.Kind {
	case GroupKindCreate:
		if created != nil && created.JID != "" {
			res.GroupJID = created.JID
			_, _ = s.DB.ExecContext(ctx, `UPDATE send_audit SET to_jid=? WHERE id=?`, created.JID, auditID)
			_, _ = s.DB.ExecContext(ctx, `UPDATE outbox SET to_jid=? WHERE id=?`, created.JID, outboxID)
		}
	case GroupKindInviteGet, GroupKindInviteReset:
		res.InviteLink, res.PreviousLinkRevoked = link, r.Kind == GroupKindInviteReset
		// only the link hash goes into the audit (correlate without storing the secret)
		_, _ = s.DB.ExecContext(ctx, `UPDATE send_audit SET content_sha256=? WHERE id=?`, Hash(link), auditID)
	case GroupKindSetPhoto, GroupKindRemovePhoto:
		res.PictureID = pictureID
	}
	res.AuditID = auditID
	// result for idempotent repeats — NEVER with the invite link
	stored := res
	if stored.InviteLink != "" {
		stored.InviteLink, stored.InviteLinkOmitted = "", true
	}
	if b, err := json.Marshal(stored); err == nil && outboxID > 0 {
		_, _ = s.DB.ExecContext(ctx, `UPDATE outbox SET result_json=? WHERE id=?`, string(b), outboxID)
	}
	s.finish(ctx, auditID, outboxID, "sent", "", nil, start)
	s.autoGuards(ctx, "")
	res.Quota = g.quota(ctx)
	return res, nil
}

func hit(x *wa.GroupParticipantResult, j string) bool {
	return j != "" && (x.JID == j || x.PhoneJID == j || x.LIDJID == j)
}
