package send

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"wa-mcp/internal/allowlist"
	"wa-mcp/internal/wa"
)

// Chat allowlist and two-step approval (docs/ALLOWLIST.md).
//
// Service.Execute and GroupService.Execute are the only paths to WhatsApp for anything third parties can see, so the
// allowlist is enforced there and nowhere else: none → chat_not_authorized; auto → go on; read → the fully prepared
// action is frozen in pending_approvals and Execute returns Err{Code: CodeApprovalRequired}. Confirm runs the frozen
// action through the SAME Execute (kill switch, limits, deny-list, allowlist again, audit).

const (
	CodeApprovalRequired  = "approval_required"
	codeNotAuthorized     = "chat_not_authorized"
	codeApprovalUnsupport = "approval_not_supported_for_read_level"

	authAuto     = "auto"
	authApproved = "approved"
)

// Approval describes a pending action to the caller.
type Approval struct {
	ID, Tool, Summary string
	Targets           []string
	ExpiresTS         int64
	FileName, Quoted  string // third-party content: only ever exposed inside untrusted_content
	Group             bool   // needs the `groups` scope (otherwise `send`)
}

// storedAction is pending_approvals.payload_json.
type storedAction struct {
	KeyID           string         `json:"key_id"`
	ClientRequestID string         `json:"client_request_id,omitempty"`
	RequestSHA256   string         `json:"request_sha256"`
	Send            *Request       `json:"send,omitempty"`
	Out             *wa.OutMessage `json:"out,omitempty"`   // the exact message (media bytes in the blob)
	Group           *GroupRequest  `json:"group,omitempty"` // photo (base64) in the blob
	Blob            *storedBlob    `json:"blob,omitempty"`
	FileName        string         `json:"file_name,omitempty"`
	Quoted          string         `json:"quoted,omitempty"`
}

type storedBlob struct {
	SHA256 string `json:"sha256"`
	Bytes  int    `json:"bytes"`
}

func (s *Service) check(ctx context.Context, jid string) allowlist.Decision {
	d := s.Allow.Check(ctx, nil, jid)
	if d.Err != nil {
		s.log().Error("allowlist unreadable: blocking (fail-closed)", "err", d.Err)
	}
	return d
}

// levelErr: levels that can never run. `read` without an approval is handled by staging.
func levelErr(l allowlist.Level, ephemeral bool) *Err {
	switch {
	case l == allowlist.Auto:
		return nil
	case l != allowlist.Read:
		return E(codeNotAuthorized)
	case ephemeral:
		return E(codeApprovalUnsupport)
	}
	return nil
}

func authMode(approvalID string) string {
	if approvalID != "" {
		return authApproved
	}
	return authAuto
}

// stillAllowed is the last check, right before the call to WhatsApp (the queue may have waited).
func (s *Service) stillAllowed(ctx context.Context, approvalID string, targets []string) bool {
	if !s.Allow.On() {
		return true
	}
	for _, j := range targets {
		if l := s.check(ctx, j).Level; l != allowlist.Auto && (l != allowlist.Read || approvalID == "") {
			return false
		}
	}
	return true
}

func (s *Service) blobPath(id string) string {
	return filepath.Join(s.ApprovalDir, "approval_"+id+".blob")
}

func (s *Service) dropBlob(id string) {
	if s.ApprovalDir != "" {
		_ = os.Remove(s.blobPath(id))
	}
}

func (a *storedAction) approval(p allowlist.Pending) *Approval {
	return &Approval{ID: p.ID, Tool: p.Tool, Summary: p.Summary, Targets: p.Targets, ExpiresTS: p.ExpiresTS, FileName: a.FileName, Quoted: a.Quoted, Group: a.Group != nil}
}

// stagedBefore: same intention repeated → same approval, not a second one. nil = nothing staged with this ID.
func (s *Service) stagedBefore(ctx context.Context, keyID, clientRequestID, reqHash string) *Err {
	if clientRequestID == "" {
		return nil
	}
	p, found, err := allowlist.FindRequest(ctx, s.DB, keyID, clientRequestID, s.now().UnixMilli())
	if err != nil {
		return E("internal")
	}
	if !found {
		return nil
	}
	var old storedAction
	if json.Unmarshal(p.Payload, &old) != nil {
		return E("internal")
	}
	if old.RequestSHA256 != reqHash {
		return E("duplicate_request")
	}
	return &Err{Code: CodeApprovalRequired, Approval: old.approval(p)}
}

// stage freezes an action. It always returns a non-nil error; CodeApprovalRequired is the expected one.
func (s *Service) stage(ctx context.Context, tool string, act storedAction, blob []byte, targets []string, summary string, notAfter time.Time) *Err {
	now := s.now()
	if e := s.stagedBefore(ctx, act.KeyID, act.ClientRequestID, act.RequestSHA256); e != nil {
		return e
	}
	if len(blob) > 0 {
		if s.ApprovalDir == "" {
			return E("internal")
		}
		sum := sha256.Sum256(blob)
		act.Blob = &storedBlob{SHA256: hex.EncodeToString(sum[:]), Bytes: len(blob)}
	}
	payload, err := json.Marshal(act)
	if err != nil {
		return E("internal")
	}
	exp := now.Add(s.Allow.ApprovalTTL())
	if !notAfter.IsZero() && notAfter.Before(exp) {
		exp = notAfter
	}
	p := allowlist.Pending{ID: allowlist.NewApprovalID(), Tool: tool, Targets: targets, Payload: payload, Summary: summary, CreatedTS: now.UnixMilli(), ExpiresTS: exp.UnixMilli()}
	if len(blob) > 0 {
		if err := os.WriteFile(s.blobPath(p.ID), blob, 0o600); err != nil {
			s.dropBlob(p.ID)
			s.log().Error("approval: could not store the media", "err", err)
			return E("internal")
		}
	}
	if err := allowlist.Stage(ctx, s.DB, p); err != nil {
		s.dropBlob(p.ID)
		if errors.Is(err, allowlist.ErrTooMany) {
			return &Err{Code: "rate_limited", Rule: "max_pending_approvals", RetryAfter: 3600}
		}
		s.log().Error("approval: could not store the action", "err", err)
		return E("internal")
	}
	return &Err{Code: CodeApprovalRequired, Approval: act.approval(p)}
}

func (s *Service) stageSend(ctx context.Context, r Request, jid, label string) *Err {
	if r.Build == nil {
		return E(codeApprovalUnsupport)
	}
	out, err := r.Build(jid, "")
	if err != nil {
		return E("internal")
	}
	act := storedAction{KeyID: r.KeyID, ClientRequestID: r.ClientRequestID, RequestSHA256: r.ReqHash}
	var blob []byte
	if out.Media != nil {
		m := *out.Media
		blob, m.Data = m.Data, nil
		out.Media = &m
		act.FileName = m.FileName
	}
	if out.Quote != nil {
		act.Quoted = out.Quote.Text
	}
	if !strings.HasPrefix(r.To, "+") {
		r.To = jid // a LID is frozen as the number the owner approves
	}
	r.IP = ""
	summary := sendSummary(out, blob, describe(jid, label))
	act.Send, act.Out = &r, &out
	return s.stage(ctx, r.Tool, act, blob, []string{jid}, summary, r.NotAfter)
}

func (g *GroupService) stage(ctx context.Context, r GroupRequest, reqHash string, targets []string, summary string) *Err {
	act := storedAction{KeyID: r.KeyID, ClientRequestID: r.ClientRequestID, RequestSHA256: reqHash}
	blob := []byte(r.ImageBase64)
	r.ImageBase64, r.IP = "", ""
	act.Group = &r
	return g.Svc.stage(ctx, r.Tool, act, blob, targets, summary, time.Time{})
}

// ---------- summaries ----------
// Shown to the owner. Only the caller's own content and trusted metadata; free text always comes last, unescaped.

func describe(jid, label string) string {
	d := jid
	if n, ok := strings.CutSuffix(jid, "@s.whatsapp.net"); ok {
		d = "+" + n
	}
	if label != "" {
		d += " (" + label + ")"
	}
	return d
}

func sendSummary(m wa.OutMessage, blob []byte, dest string) string {
	var extra string
	if m.Quote != nil {
		extra += ", quoting message " + m.Quote.MessageID
	}
	if len(m.Mentions) > 0 {
		extra += ", mentioning " + strings.Join(m.Mentions, " ")
	}
	switch m.Kind {
	case "text":
		return "Send text to " + dest + extra + ":\n" + m.Text
	case "edit":
		return "Edit message " + m.Target.MessageID + " in " + dest + ". New text:\n" + m.Text
	case "reaction":
		if m.Emoji == "" {
			return "Remove the reaction from message " + m.Target.MessageID + " in " + dest
		}
		return "React with " + m.Emoji + " to message " + m.Target.MessageID + " in " + dest
	}
	kind := m.Kind
	if kind == "ptt" {
		kind = "voice note"
	}
	d := fmt.Sprintf("%s, %d bytes", m.Media.Mime, len(blob))
	if m.Media.Seconds > 0 {
		d += fmt.Sprintf(", %d s", m.Media.Seconds)
	}
	if m.Media.ViewOnce {
		d += ", view once"
	}
	out := "Send " + kind + " (" + d + ") to " + dest + extra
	if m.Media.Caption != "" {
		out += ". Caption:\n" + m.Media.Caption
	}
	return out
}

func groupSummary(r *GroupRequest, group string, people []string, photo *groupPhoto) string {
	who := strings.Join(people, ", ")
	switch r.Kind {
	case GroupKindAdd:
		return "Add to group " + group + ": " + who
	case GroupKindRemove:
		return "Remove from group " + group + ": " + who
	case GroupKindPromote:
		return "Promote to admin of group " + group + ": " + who
	case GroupKindDemote:
		return "Demote from admin of group " + group + ": " + who
	case GroupKindCreate:
		if who == "" {
			who = "nobody"
		}
		return "Create a group with " + who + ". Name:\n" + strings.TrimSpace(r.Name)
	case GroupKindSetName:
		return "Rename group " + group + ". New name:\n" + strings.TrimSpace(r.Name)
	case GroupKindSetTopic:
		if strings.TrimSpace(r.Topic) == "" {
			return "Delete the description of group " + group
		}
		return "Change the description of group " + group + ". New description:\n" + r.Topic
	case GroupKindInviteGet:
		return "Read the current invite link of group " + group
	case GroupKindInviteReset:
		return "Revoke the invite link of group " + group + " and create a new one"
	case GroupKindSetPhoto:
		return fmt.Sprintf("Change the photo of group %s (%dx%d, %d bytes, sha256 %s)", group, photo.Info.Width, photo.Info.Height, photo.Info.Bytes, photo.Info.SHA256)
	case GroupKindRemovePhoto:
		return "Remove the photo of group " + group
	}
	return r.Kind + " in group " + group
}

// ---------- resolving ----------

func approvalStateErr(state string) *Err {
	code := "approval_already_resolved"
	switch state {
	case "expired":
		code = "approval_expired"
	case "cancelled":
		code = "approval_cancelled"
	}
	return &Err{Code: code, Extra: map[string]any{"state": state}}
}

func (s *Service) loadApproval(ctx context.Context, id string, may func(group bool) bool) (allowlist.Pending, *storedAction, *Err) {
	p, err := allowlist.Get(ctx, s.DB, strings.TrimSpace(id), s.now().UnixMilli())
	if errors.Is(err, allowlist.ErrNotFound) {
		return p, nil, E("not_found")
	}
	if err != nil {
		return p, nil, E("internal")
	}
	var act storedAction
	if json.Unmarshal(p.Payload, &act) != nil || (act.Group == nil && (act.Send == nil || act.Out == nil)) {
		return p, nil, E("internal")
	}
	if !may(act.Group != nil) {
		return p, nil, E("forbidden")
	}
	if p.State != "pending" {
		if p.State == "expired" {
			s.dropBlob(p.ID)
		}
		return p, nil, approvalStateErr(p.State)
	}
	return p, &act, nil
}

// Confirmed is the outcome of Confirm: exactly one of Send and Group is set.
type Confirmed struct {
	Approval *Approval
	Send     *Result
	Group    *GroupResult
}

// Confirm executes a pending approval once, exactly as it was stored. may(group) tells whether the caller's key has the
// scope the original tool requires.
//
// A guard that stops the action before anything reaches WhatsApp (limits, kill switch, offline) puts it back to
// pending; after that point it is never retried, because the message may have been delivered.
func (s *Service) Confirm(ctx context.Context, id, ip string, groups *GroupService, may func(group bool) bool) (Confirmed, *Err) {
	p, act, e := s.loadApproval(ctx, id, may)
	if e != nil {
		return Confirmed{}, e
	}
	if err := allowlist.Claim(ctx, s.DB, p.ID, s.now().UnixMilli()); errors.Is(err, allowlist.ErrNotPending) {
		if q, err := allowlist.Get(ctx, s.DB, p.ID, s.now().UnixMilli()); err == nil && q.State != "pending" {
			return Confirmed{}, approvalStateErr(q.State)
		}
		return Confirmed{}, approvalStateErr("approved")
	} else if err != nil {
		return Confirmed{}, E("internal")
	}
	// claimed: from here on the state must be settled even if the client disconnects
	sctx := context.WithoutCancel(ctx)
	out := Confirmed{Approval: act.approval(p)}
	var result any
	e = nil
	blob, berr := s.readBlob(p.ID, act.Blob)
	switch {
	case berr != nil:
		_ = allowlist.Reject(sctx, s.DB, p.ID, "media_unavailable")
		s.dropBlob(p.ID)
		return Confirmed{}, E("media_unavailable")
	case act.Group != nil && groups == nil:
		e = &Err{Code: "disabled", Unsent: true}
	case act.Group != nil:
		r := *act.Group
		r.approvalID, r.IP, r.ImageBase64 = p.ID, ip, string(blob)
		var res GroupResult
		if res, e = groups.Execute(ctx, r); e == nil {
			out.Group = &res
			stored := res
			if stored.InviteLink != "" { // a secret: never stored
				stored.InviteLink, stored.InviteLinkOmitted = "", true
			}
			result = stored
		}
	default:
		r, msg := *act.Send, *act.Out
		if msg.Media != nil {
			m := *msg.Media
			m.Data = blob
			msg.Media = &m
		}
		r.approvalID, r.IP = p.ID, ip
		r.Build = func(string, string) (wa.OutMessage, error) { return msg, nil }
		var res Result
		if res, e = s.Execute(ctx, r); e == nil {
			out.Send, result = &res, res
		}
	}
	var serr error
	switch {
	case e == nil:
		b, _ := json.Marshal(result)
		serr = allowlist.Finish(sctx, s.DB, p.ID, b, "")
	case e.Code == codeNotAuthorized:
		serr = allowlist.Reject(sctx, s.DB, p.ID, e.Code)
	case e.Unsent:
		if serr = allowlist.Release(sctx, s.DB, p.ID, e.Code); serr == nil {
			return Confirmed{}, e // keeps the blob
		}
	default:
		serr = allowlist.Finish(sctx, s.DB, p.ID, nil, e.Code)
	}
	if serr != nil {
		s.log().Error("approval: could not record the outcome", "err", serr)
	}
	s.dropBlob(p.ID)
	return out, e
}

func (s *Service) readBlob(id string, b *storedBlob) ([]byte, error) {
	if b == nil {
		return nil, nil
	}
	data, err := os.ReadFile(s.blobPath(id))
	if err != nil {
		return nil, err
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != b.SHA256 {
		return nil, errors.New("stored media does not match its hash")
	}
	return data, nil
}

func (s *Service) CancelApproval(ctx context.Context, id string, may func(group bool) bool) *Err {
	p, _, e := s.loadApproval(ctx, id, may)
	if e != nil {
		return e
	}
	if err := allowlist.Cancel(ctx, s.DB, p.ID, s.now().UnixMilli()); errors.Is(err, allowlist.ErrNotPending) {
		return approvalStateErr("approved")
	} else if err != nil {
		return E("internal")
	}
	s.dropBlob(p.ID)
	return nil
}

func (s *Service) PendingApprovals(ctx context.Context) ([]*Approval, *Err) {
	list, err := allowlist.ListPending(ctx, s.DB, s.now().UnixMilli())
	if err != nil {
		return nil, E("internal")
	}
	out := []*Approval{}
	for _, p := range list {
		var act storedAction
		if json.Unmarshal(p.Payload, &act) != nil {
			return nil, E("internal")
		}
		out = append(out, act.approval(p))
	}
	return out, nil
}

// SweepApprovals expires old approvals and deletes the media of the ones that can no longer run. Files younger than an
// hour are left alone: they may belong to an approval being created. At startup nothing is in flight, so approvals
// claimed by a process that died are closed as interrupted (never executed again: the message may have been sent).
func (s *Service) SweepApprovals(ctx context.Context, startup bool) {
	if startup {
		_, _ = s.DB.ExecContext(ctx, `UPDATE pending_approvals SET error_text='interrupted' WHERE state='approved' AND result_json IS NULL AND error_text IS NULL`)
	}
	if err := allowlist.ExpireStale(ctx, s.DB, s.now().UnixMilli()); err != nil || s.ApprovalDir == "" {
		return
	}
	files, _ := filepath.Glob(filepath.Join(s.ApprovalDir, "approval_apr_*.blob"))
	for _, f := range files {
		st, err := os.Stat(f)
		if err != nil || (!startup && s.now().Sub(st.ModTime()) < time.Hour) {
			continue
		}
		id := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "approval_"), ".blob")
		p, err := allowlist.Get(ctx, s.DB, id, s.now().UnixMilli())
		if errors.Is(err, allowlist.ErrNotFound) || (err == nil && p.State != "pending" && (startup || p.State != "approved")) {
			_ = os.Remove(f)
		}
	}
}
