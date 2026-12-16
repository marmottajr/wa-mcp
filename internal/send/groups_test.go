package send

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"wa-mcp/internal/wa"
)

// fakeGroups — fake GroupAdminClient: records the calls, never touches WhatsApp.
type fakeGroups struct {
	mu         sync.Mutex
	connected  bool
	state      *wa.GroupState
	stateErr   error
	callErr    error
	results    map[string]int  // jid → WhatsApp error code
	addRequest map[string]bool // jid → the server returned add_request (invite possible)
	calls      []string
	stateCalls int
	link       string
	photos     [][]byte // SetGroupPhoto arguments (nil = remove)
}

func (f *fakeGroups) IsConnected() bool         { return f.connected }
func (f *fakeGroups) OwnJIDs() (string, string) { return ownPN, ownLID }
func (f *fakeGroups) record(c string) {
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.mu.Unlock()
}
func (f *fakeGroups) n() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.calls) }
func (f *fakeGroups) GroupState(ctx context.Context, jid string) (*wa.GroupState, error) {
	f.mu.Lock()
	f.stateCalls++
	f.mu.Unlock()
	return f.state, f.stateErr
}
func (f *fakeGroups) res(ps []string) []wa.GroupParticipantResult {
	var out []wa.GroupParticipantResult
	for _, p := range ps {
		r := wa.GroupParticipantResult{JID: p, Error: f.results[p]}
		if f.addRequest[p] {
			r.AddRequest, r.AddRequestExpires = true, time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
		}
		out = append(out, r)
	}
	return out
}
func (f *fakeGroups) UpdateGroupParticipants(ctx context.Context, jid string, ps []string, action string) ([]wa.GroupParticipantResult, error) {
	f.record(action + ":" + strings.Join(ps, ","))
	if f.callErr != nil {
		return nil, f.callErr
	}
	return f.res(ps), nil
}
func (f *fakeGroups) GroupInviteLink(ctx context.Context, jid string, reset bool) (string, error) {
	f.record(fmt.Sprintf("invite:%v", reset))
	if f.callErr != nil {
		return "", f.callErr
	}
	return f.link, nil
}
func (f *fakeGroups) CreateGroup(ctx context.Context, name string, ps []string) (*wa.GroupState, []wa.GroupParticipantResult, error) {
	f.record("create:" + strings.Join(ps, ","))
	if f.callErr != nil {
		return nil, nil, f.callErr
	}
	return &wa.GroupState{JID: "120363999999999999@g.us", Name: name}, f.res(ps), nil
}
func (f *fakeGroups) SetGroupName(ctx context.Context, jid, name string) error {
	f.record("name")
	return f.callErr
}
func (f *fakeGroups) SetGroupTopic(ctx context.Context, jid, topic string) error {
	f.record("topic:" + topic)
	return f.callErr
}
func (f *fakeGroups) SetGroupPhoto(ctx context.Context, jid string, jpeg []byte) (string, error) {
	f.mu.Lock()
	f.photos = append(f.photos, jpeg)
	f.mu.Unlock()
	if jpeg == nil {
		f.record("photo:remove")
	} else {
		f.record(fmt.Sprintf("photo:%d", len(jpeg)))
	}
	if f.callErr != nil {
		return "", f.callErr
	}
	if jpeg == nil {
		return "remove", nil
	}
	return "1700000000", nil
}

type genv struct {
	*tenv
	fg *fakeGroups
	gs *GroupService
}

func setupGroups(t *testing.T) *genv {
	e := setup(t)
	fg := &fakeGroups{connected: true, link: "https://chat.whatsapp.com/AbCdEfGhIjKlMnOpQrStUv",
		results: map[string]int{}, addRequest: map[string]bool{},
		state: &wa.GroupState{JID: group, Name: "Grupo de teste", Participants: []wa.GroupMember{
			{JID: ownPN, IsAdmin: true}, {JID: known(1)}, {JID: known(2), IsAdmin: true}}}}
	gs := &GroupService{Svc: e.svc, Client: fg, Cfg: GroupConfig{Enabled: true, Limits: DefaultGroupLimits()}}
	return &genv{tenv: e, fg: fg, gs: gs}
}

func greq(kind string, ps ...string) GroupRequest {
	return GroupRequest{Tool: "t_" + kind, KeyID: "k_test", Kind: kind, GroupJID: group, Participants: ps}
}

func e164(jid string) string { return "+" + strings.SplitN(jid, "@", 2)[0] }

func auditRows(t *testing.T, e *genv, cond string) int {
	t.Helper()
	var n int
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM send_audit WHERE ` + cond).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestGroupDryRunNeverCallsWhatsApp(t *testing.T) {
	e := setupGroups(t)
	ctx := context.Background()
	r := greq(GroupKindAdd, known(3), "+15550001112")
	r.DryRun = true
	res, err := e.gs.Execute(ctx, r)
	if err != nil || !res.DryRun || res.Status != "would_apply" || len(res.Participants) != 2 || res.AdminCheck != "archive_unknown" {
		t.Fatalf("dry_run: %+v %v", res, err)
	}
	if e.fg.n() != 0 || e.fg.stateCalls != 0 {
		t.Fatalf("dry_run called WhatsApp: calls=%v state=%d", e.fg.calls, e.fg.stateCalls)
	}
	if n := auditRows(t, e, "1=1"); n != 0 {
		t.Fatalf("dry_run wrote %d audit rows", n)
	}
	// the archive says the owner is only a member → not_group_admin, still without calling WhatsApp
	if _, err := e.db.Exec(`INSERT INTO chat_participants(chat_id,jid,role) VALUES((SELECT id FROM chats WHERE jid=?),?,'member')`, group, ownPN); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{GroupKindAdd, GroupKindInviteReset} {
		r := greq(k)
		if k == GroupKindAdd {
			r.Participants = []string{known(3)}
		}
		r.DryRun = true
		if _, err := e.gs.Execute(ctx, r); code(err) != "not_group_admin" || err.Rule != "archive" {
			t.Fatalf("%s dry_run with member owner: %+v", k, err)
		}
	}
	// set_name in a group where they are a member: dry_run does not know whether the group is locked → passes
	r = greq(GroupKindSetName)
	r.Name, r.DryRun = "Novo nome", true
	if res, err := e.gs.Execute(ctx, r); err != nil || res.AdminCheck != "archive" {
		t.Fatalf("set_name dry_run: %+v %v", res, err)
	}
	if e.fg.n() != 0 || e.fg.stateCalls != 0 {
		t.Fatalf("dry_run called WhatsApp: %v", e.fg.calls)
	}
}

func TestGroupKillSwitchBlocks(t *testing.T) {
	e := setupGroups(t)
	ctx := context.Background()
	for _, mode := range []string{"read_only", "halt"} {
		if _, err := e.ks.Engage(ctx, mode, "teste", "cli"); err != nil {
			t.Fatal(err)
		}
		for _, r := range []GroupRequest{greq(GroupKindAdd, known(3)), greq(GroupKindInviteGet), greq(GroupKindRemove, known(1))} {
			_, err := e.gs.Execute(ctx, r)
			if code(err) != "kill_switch_active" || err.Extra["state"] != mode {
				t.Fatalf("%s/%s: %+v", mode, r.Kind, err)
			}
			r.DryRun = true // dry_run also respects the kill switch
			if _, err := e.gs.Execute(ctx, r); code(err) != "kill_switch_active" {
				t.Fatalf("%s dry_run: %+v", mode, err)
			}
		}
	}
	if e.fg.n() != 0 || e.fg.stateCalls != 0 {
		t.Fatalf("kill switch did not block: %v", e.fg.calls)
	}
	if n := auditRows(t, e, `outcome='blocked' AND block_reason='kill_switch_active' AND content_kind LIKE 'group_%'`); n != 6 {
		t.Fatalf("blocked audit = %d, expected 6", n)
	}
	// KILL sentinel (no state in the DB) also blocks
	e2 := setupGroups(t)
	if err := os.WriteFile(filepath.Join(e2.dir, "KILL"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e2.gs.Execute(ctx, greq(GroupKindAdd, known(3))); code(err) != "kill_switch_active" {
		t.Fatalf("sentinel: %+v", err)
	}
}

func TestGroupValidation(t *testing.T) {
	e := setupGroups(t)
	ctx := context.Background()
	check := func(r GroupRequest, wantCode, wantRule string) *Err {
		t.Helper()
		_, err := e.gs.Execute(ctx, r)
		if code(err) != wantCode || (wantRule != "" && err.Rule != wantRule) {
			t.Fatalf("%+v: expected %s/%s, got %+v", r, wantCode, wantRule, err)
		}
		return err
	}
	r := greq(GroupKindAdd, known(3))
	r.GroupJID = known(1) // DM, not @g.us
	check(r, "invalid_argument", "group_jid")
	r.GroupJID = "120363000000000099@g.us" // not in the archive
	check(r, "not_found", "")
	r.GroupJID = "Família"
	check(r, "invalid_argument", "group_jid")
	err := check(greq(GroupKindAdd, known(3), "Maria Silva"), "invalid_argument", "participant_invalid")
	if err.Extra["index"] != 1 {
		t.Fatalf("index: %+v", err.Extra)
	}
	check(greq(GroupKindAdd, "120363000000000001@g.us"), "invalid_argument", "participant_invalid")
	check(greq(GroupKindAdd, "1555911000003:12@s.whatsapp.net"), "invalid_argument", "participant_invalid") // JID with device
	check(greq(GroupKindAdd, "status@broadcast"), "invalid_argument", "participant_invalid")
	for _, own := range []string{ownPN, ownLID, e164(ownPN)} {
		check(greq(GroupKindAdd, own), "invalid_argument", "own_number")
		check(greq(GroupKindDemote, own), "invalid_argument", "own_number")
	}
	check(greq(GroupKindAdd), "invalid_argument", "participants_required")
	var many []string
	for i := 0; i < 21; i++ {
		many = append(many, fmt.Sprintf("+1555000%05d", i))
	}
	err = check(greq(GroupKindAdd, many...), "invalid_argument", "max_participants_per_call")
	if err.Extra["max"] != 20 {
		t.Fatalf("max: %+v", err.Extra)
	}
	// configurable
	e.gs.Cfg.Limits.MaxPerCall = 2
	check(greq(GroupKindAdd, known(3), known(4), known(5)), "invalid_argument", "max_participants_per_call")
	e.gs.Cfg.Limits.MaxPerCall = 20
	// participants are not accepted where they make no sense
	check(greq(GroupKindSetName, known(3)), "invalid_argument", "")
	// name / description
	r = greq(GroupKindSetName)
	r.Name = "linha1\nlinha2"
	check(r, "invalid_argument", "name")
	r.Name = strings.Repeat("a", MaxGroupNameRunes+1)
	check(r, "invalid_argument", "name")
	r = greq(GroupKindSetTopic)
	r.Topic = strings.Repeat("d", MaxGroupTopicRunes+1)
	check(r, "invalid_argument", "description")
	// chat type: community out of scope
	if _, err := e.db.Exec(`UPDATE chats SET type='community' WHERE jid=?`, group); err != nil {
		t.Fatal(err)
	}
	check(greq(GroupKindAdd, known(3)), "recipient_not_allowed", "group_type")
	if e.fg.n() != 0 {
		t.Fatalf("validation called WhatsApp: %v", e.fg.calls)
	}
}

func TestGroupDedupAndNormalization(t *testing.T) {
	e := setupGroups(t)
	ctx := context.Background()
	// the same number via JID, E.164 and (mapped) LID counts once
	if _, err := e.db.Exec(`INSERT INTO lid_pn_map(lid_jid,pn_jid,source,observed_ts) VALUES('77700000003@lid',?,'message',1)`, known(3)); err != nil {
		t.Fatal(err)
	}
	res, err := e.gs.Execute(ctx, greq(GroupKindAdd, known(3), e164(known(3)), " "+known(3)+" ", "77700000003@lid"))
	if err != nil || len(res.Participants) != 1 || res.Summary.Requested != 1 {
		t.Fatalf("dedup: %+v %v", res, err)
	}
	if len(e.fg.calls) != 1 || e.fg.calls[0] != "add:"+known(3) {
		t.Fatalf("calls: %v", e.fg.calls)
	}
}

func TestGroupDeniedChatsAndParticipants(t *testing.T) {
	e := setupGroups(t)
	ctx := context.Background()
	if _, err := e.db.Exec(`UPDATE chats SET mcp_denied=1 WHERE jid=?`, group); err != nil {
		t.Fatal(err)
	}
	for _, r := range []GroupRequest{greq(GroupKindAdd, known(3)), greq(GroupKindInviteGet), greq(GroupKindSetTopic)} {
		if _, err := e.gs.Execute(ctx, r); code(err) != "chat_denied" {
			t.Fatalf("excluded group %s: %+v", r.Kind, err)
		}
	}
	if _, err := e.db.Exec(`UPDATE chats SET mcp_denied=0 WHERE jid=?`, group); err != nil {
		t.Fatal(err)
	}
	// participant on the exclusion list: no operation on them (not even via LID)
	if _, err := e.db.Exec(`UPDATE chats SET mcp_denied=1 WHERE jid=?`, known(4)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(`INSERT INTO lid_pn_map(lid_jid,pn_jid,source,observed_ts) VALUES('77700000004@lid',?,'message',1)`, known(4)); err != nil {
		t.Fatal(err)
	}
	for _, r := range []GroupRequest{greq(GroupKindAdd, known(3), known(4)), greq(GroupKindRemove, "77700000004@lid"), greq(GroupKindPromote, e164(known(4)))} {
		_, err := e.gs.Execute(ctx, r)
		if code(err) != "chat_denied" || err.Rule != "participant_denied" {
			t.Fatalf("excluded participant %s: %+v", r.Kind, err)
		}
	}
	// send_blocked: cannot be added
	if _, err := e.gs.Execute(ctx, greq(GroupKindAdd, "1555922222222@s.whatsapp.net")); code(err) != "recipient_not_allowed" {
		t.Fatalf("send_blocked: %+v", err)
	}
	if e.fg.n() != 0 || e.fg.stateCalls != 0 {
		t.Fatalf("exclusion called WhatsApp: %v", e.fg.calls)
	}
}

func TestGroupOwnerMustBeAdminLive(t *testing.T) {
	e := setupGroups(t)
	ctx := context.Background()
	e.fg.state.Participants[0].IsAdmin = false
	for _, r := range []GroupRequest{greq(GroupKindAdd, known(3)), greq(GroupKindRemove, known(1)), greq(GroupKindPromote, known(1)),
		greq(GroupKindDemote, known(2)), greq(GroupKindInviteGet), greq(GroupKindInviteReset)} {
		if _, err := e.gs.Execute(ctx, r); code(err) != "not_group_admin" {
			t.Fatalf("%s without admin: %+v", r.Kind, err)
		}
	}
	// name: a regular member may, if the group is not locked
	r := greq(GroupKindSetName)
	r.Name = "Novo"
	if _, err := e.gs.Execute(ctx, r); err != nil {
		t.Fatalf("set_name unlocked: %v", err)
	}
	e.fg.state.Locked = true
	if _, err := e.gs.Execute(ctx, r); code(err) != "not_group_admin" || err.Rule != "group_locked" {
		t.Fatalf("set_name locked: %+v", err)
	}
	// outside the group
	e.fg.state.Participants = e.fg.state.Participants[1:]
	if _, err := e.gs.Execute(ctx, greq(GroupKindAdd, known(3))); code(err) != "not_in_group" {
		t.Fatalf("not in the group: %+v", err)
	}
	// server error while reading the group
	e.fg.stateErr = fmt.Errorf("%w: x", wa.ErrGroupNotFound)
	if _, err := e.gs.Execute(ctx, greq(GroupKindAdd, known(3))); code(err) != "not_found" {
		t.Fatalf("group missing on the server: %+v", err)
	}
	if len(e.fg.calls) != 1 || e.fg.calls[0] != "name" {
		t.Fatalf("only the unlocked set_name should have reached WhatsApp: %v", e.fg.calls)
	}
	if n := auditRows(t, e, `outcome='blocked' AND block_reason='not_group_admin'`); n != 6 {
		t.Fatalf("not_group_admin audit = %d", n)
	}
}

func TestGroupPerParticipantResults(t *testing.T) {
	e := setupGroups(t)
	ctx := context.Background()
	unknown := "15550001112@s.whatsapp.net"
	e.fg.results[known(4)] = 403
	e.fg.addRequest[known(4)] = true
	e.fg.results[unknown] = 404
	e.fg.results[known(5)] = 409
	res, err := e.gs.Execute(ctx, greq(GroupKindAdd, known(3), known(4), "+15550001112", known(1), known(5)))
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]ParticipantOutcome{}
	for _, p := range res.Participants {
		by[p.JID] = p
	}
	if p := by[known(3)]; p.Status != "ok" {
		t.Fatalf("ok: %+v", p)
	}
	if p := by[known(4)]; p.Status != "error" || p.Code != "privacy_restricted" || p.WACode != 403 || !p.InvitePossible || p.InviteExpiresAt == nil {
		t.Fatalf("403 with invite possible: %+v", p)
	}
	if p := by[unknown]; p.Status != "error" || p.Code != "not_found" || p.WACode != 404 || p.InvitePossible || p.Input != "+15550001112" {
		t.Fatalf("404: %+v", p)
	}
	if p := by[known(1)]; p.Status != "skipped" || p.Code != "already_participant" || p.WACode != 0 {
		t.Fatalf("already in the group (live state): %+v", p)
	}
	if p := by[known(5)]; p.Status != "skipped" || p.Code != "already_participant" || p.WACode != 409 {
		t.Fatalf("409: %+v", p)
	}
	if res.Status != "partial" || res.Summary.OK != 1 || res.Summary.Failed != 2 || res.Summary.Skipped != 2 || res.AdminCheck != "live" {
		t.Fatalf("summary: %+v %+v", res, res.Summary)
	}
	// only one call (the add), without the participant who was already there; no invite sent
	if len(e.fg.calls) != 1 || strings.Contains(e.fg.calls[0], known(1)) || !strings.HasPrefix(e.fg.calls[0], "add:") {
		t.Fatalf("calls: %v", e.fg.calls)
	}
	// remove/promote/demote: whoever is not in / already in the requested state does not go to WhatsApp
	res, err = e.gs.Execute(ctx, greq(GroupKindPromote, known(1), known(2), known(6)))
	if err != nil || res.Status != "done" {
		t.Fatalf("promote: %+v %v", res, err)
	}
	codes := []string{}
	for _, p := range res.Participants {
		codes = append(codes, p.Status+"/"+p.Code)
	}
	if strings.Join(codes, " ") != "ok/ skipped/already_admin skipped/not_participant" {
		t.Fatalf("promote per participant: %v", codes)
	}
	if e.fg.calls[1] != "promote:"+known(1) {
		t.Fatalf("promote sent: %v", e.fg.calls)
	}
	res, err = e.gs.Execute(ctx, greq(GroupKindDemote, known(1)))
	if err != nil || res.Status != "nothing_to_do" || len(e.fg.calls) != 2 {
		t.Fatalf("demote of a non-admin: %+v %v %v", res, err, e.fg.calls)
	}
}

func TestGroupAuditRecorded(t *testing.T) {
	e := setupGroups(t)
	ctx := context.Background()
	r := greq(GroupKindAdd, known(3), "+15550001112")
	r.IP = "203.0.113.9"
	res, err := e.gs.Execute(ctx, r)
	if err != nil || res.AuditID == 0 {
		t.Fatalf("%+v %v", res, err)
	}
	var tool, to, rk, kind, outcome, targets, preview string
	var parts, partsNew int
	if err := e.db.QueryRow(`SELECT tool,to_jid,recipient_kind,content_kind,outcome,targets,participants,participants_new,content_preview FROM send_audit WHERE id=?`, res.AuditID).
		Scan(&tool, &to, &rk, &kind, &outcome, &targets, &parts, &partsNew, &preview); err != nil {
		t.Fatal(err)
	}
	if tool != "t_group_add" || to != group || rk != "group" || kind != GroupKindAdd || outcome != "sent" || parts != 2 || partsNew != 1 ||
		targets != known(3)+",15550001112@s.whatsapp.net" || preview != "[add 2 participant(s)]" {
		t.Fatalf("audit: %s %s %s %s %s %q %d %d %q", tool, to, rk, kind, outcome, targets, parts, partsNew, preview)
	}
	// invite link: audited only with the hash; never stored
	gi, err := e.gs.Execute(ctx, greq(GroupKindInviteGet))
	if err != nil || gi.InviteLink != e.fg.link {
		t.Fatalf("invite_get: %+v %v", gi, err)
	}
	var sha string
	if err := e.db.QueryRow(`SELECT content_sha256 FROM send_audit WHERE id=?`, gi.AuditID).Scan(&sha); err != nil || sha != Hash(e.fg.link) {
		t.Fatalf("link hash: %q %v", sha, err)
	}
	if n := auditRows(t, e, `content_preview LIKE '%chat.whatsapp.com%' OR targets LIKE '%chat.whatsapp.com%'`); n != 0 {
		t.Fatal("invite link stored in the audit log")
	}
	var leaked int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM outbox WHERE result_json LIKE '%chat.whatsapp.com%'`).Scan(&leaked)
	if leaked != 0 {
		t.Fatal("invite link stored in the outbox")
	}
	// group operations do not consume the message quota
	if q := e.svc.quota(ctx); q.HourRemaining != e.svc.Cfg.Limits.GlobalPerHour || q.DayRemaining != e.svc.Cfg.Limits.GlobalPerDay {
		t.Fatalf("message quota consumed by group operations: %+v", q)
	}
}

func TestGroupIdempotency(t *testing.T) {
	e := setupGroups(t)
	ctx := context.Background()
	e.fg.results[known(4)] = 403
	r := greq(GroupKindAdd, known(3), known(4))
	r.ClientRequestID = "g-1"
	r1, err := e.gs.Execute(ctx, r)
	if err != nil || r1.Duplicate {
		t.Fatalf("1st: %+v %v", r1, err)
	}
	// repeat (same participants, different order/form) → previous result, no new call or new audit
	r2req := greq(GroupKindAdd, e164(known(4)), known(3))
	r2req.ClientRequestID = "g-1"
	r2, err := e.gs.Execute(ctx, r2req)
	if err != nil || !r2.Duplicate || r2.Status != r1.Status || len(r2.Participants) != 2 || r2.Participants[1].Code != "privacy_restricted" || r2.AuditID != r1.AuditID {
		t.Fatalf("repeated: %+v %v", r2, err)
	}
	if e.fg.n() != 1 || auditRows(t, e, "1=1") != 1 {
		t.Fatalf("repeat called WhatsApp or audited: %v", e.fg.calls)
	}
	// same id, different parameters → duplicate_request
	r3 := greq(GroupKindAdd, known(5))
	r3.ClientRequestID = "g-1"
	if _, err := e.gs.Execute(ctx, r3); code(err) != "duplicate_request" {
		t.Fatalf("conflict: %+v", err)
	}
	r4 := greq(GroupKindRemove, known(3), known(4))
	r4.ClientRequestID = "g-1"
	if _, err := e.gs.Execute(ctx, r4); code(err) != "duplicate_request" {
		t.Fatalf("conflict (different action): %+v", err)
	}
	// shares the id space with sends
	if _, err := e.svc.Execute(ctx, textReq(known(0), "olá", "g-1")); code(err) != "duplicate_request" {
		t.Fatalf("conflict with send: %+v", err)
	}
	// link reset: the repeat does not return the link (it is never stored)
	rr := greq(GroupKindInviteReset)
	rr.ClientRequestID = "g-2"
	a, err := e.gs.Execute(ctx, rr)
	if err != nil || a.InviteLink != e.fg.link || !a.PreviousLinkRevoked {
		t.Fatalf("reset: %+v %v", a, err)
	}
	b, err := e.gs.Execute(ctx, rr)
	if err != nil || !b.Duplicate || b.InviteLink != "" || !b.InviteLinkOmitted || !b.PreviousLinkRevoked {
		t.Fatalf("repeated reset: %+v %v", b, err)
	}
	if e.fg.n() != 2 {
		t.Fatalf("repeated reset revoked again: %v", e.fg.calls)
	}
	// earlier failure → the repeat returns the same failure, no new call
	e.fg.callErr = fmt.Errorf("%w: y", wa.ErrGroupForbidden)
	rf := greq(GroupKindSetName)
	rf.Name, rf.ClientRequestID = "X", "g-3"
	if _, err := e.gs.Execute(ctx, rf); code(err) != "group_forbidden" {
		t.Fatalf("failure: %+v", err)
	}
	e.fg.callErr = nil
	if _, err := e.gs.Execute(ctx, rf); code(err) != "group_forbidden" || e.fg.n() != 3 {
		t.Fatalf("repeated failure: %+v %v", err, e.fg.calls)
	}
}

func TestGroupLimits(t *testing.T) {
	ctx := context.Background()
	// operations per hour
	e := setupGroups(t)
	e.gs.Cfg.Limits.OpsPerHour = 2
	for i := 0; i < 2; i++ {
		r := greq(GroupKindSetName)
		r.Name = fmt.Sprintf("n%d", i)
		if _, err := e.gs.Execute(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	r := greq(GroupKindSetName)
	r.Name = "n3"
	_, err := e.gs.Execute(ctx, r)
	if code(err) != "rate_limited" || err.Rule != "group_ops_per_hour" || err.RetryAfter < 1 {
		t.Fatalf("ops/hour: %+v", err)
	}
	e.advance(time.Hour + time.Minute)
	if _, err := e.gs.Execute(ctx, r); err != nil {
		t.Fatalf("window reopened: %v", err)
	}
	// participants per hour (sum)
	e = setupGroups(t)
	e.gs.Cfg.Limits.ParticipantsPerHour = 3
	if _, err := e.gs.Execute(ctx, greq(GroupKindAdd, known(3), known(4))); err != nil {
		t.Fatal(err)
	}
	if _, err := e.gs.Execute(ctx, greq(GroupKindAdd, known(5), known(6))); code(err) != "rate_limited" || err.Rule != "group_participants_per_hour" {
		t.Fatalf("participants/hour: %+v", err)
	}
	if _, err := e.gs.Execute(ctx, greq(GroupKindAdd, known(5))); err != nil {
		t.Fatalf("1 more still fits: %v", err)
	}
	// unknown to the archive per day
	e = setupGroups(t)
	e.gs.Cfg.Limits.NewParticipantsPerDay = 1
	if _, err := e.gs.Execute(ctx, greq(GroupKindAdd, "+15550001111")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.gs.Execute(ctx, greq(GroupKindAdd, "+15550001112")); code(err) != "rate_limited" || err.Rule != "group_new_participants_per_day" {
		t.Fatalf("new/day: %+v", err)
	}
	if _, err := e.gs.Execute(ctx, greq(GroupKindAdd, known(7))); err != nil {
		t.Fatalf("known one still allowed: %v", err)
	}
	// invite link per hour; creations per day
	e = setupGroups(t)
	e.gs.Cfg.Limits.InvitePerHour, e.gs.Cfg.Limits.CreatePerDay = 1, 1
	if _, err := e.gs.Execute(ctx, greq(GroupKindInviteGet)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.gs.Execute(ctx, greq(GroupKindInviteReset)); code(err) != "rate_limited" || err.Rule != "group_invite_link_per_hour" {
		t.Fatalf("invite/hour: %+v", err)
	}
	c := GroupRequest{Tool: "t", KeyID: "k_test", Kind: GroupKindCreate, Name: "Novo grupo"}
	if res, err := e.gs.Execute(ctx, c); err != nil || res.Status != "done" || res.GroupJID == "" {
		t.Fatalf("create without participants: %+v %v", res, err)
	}
	if _, err := e.gs.Execute(ctx, c); code(err) != "rate_limited" || err.Rule != "group_create_per_day" {
		t.Fatalf("creations/day: %+v", err)
	}
	// limit blocks are audited
	if n := auditRows(t, e, `outcome='blocked' AND block_reason LIKE 'rate_limited:group_%'`); n != 2 {
		t.Fatalf("rate_limited audit = %d", n)
	}
	// the message quota does not block group operations either
	e = setupGroups(t)
	e.svc.Cfg.Limits.GlobalPerHour = 1
	if _, err := e.svc.Execute(ctx, textReq(known(0), "a", "")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.gs.Execute(ctx, greq(GroupKindAdd, known(3))); err != nil {
		t.Fatalf("group operation blocked by the message quota: %v", err)
	}
}

func TestGroupCreateAndSetters(t *testing.T) {
	e := setupGroups(t)
	ctx := context.Background()
	e.fg.results[known(4)] = 403
	e.fg.addRequest[known(4)] = true
	res, err := e.gs.Execute(ctx, GroupRequest{Tool: "group_create", KeyID: "k_test", Kind: GroupKindCreate, Name: "  Equipa  ", Participants: []string{known(3), known(4)}})
	if err != nil || res.GroupJID != "120363999999999999@g.us" || res.GroupName != "Equipa" || res.Status != "partial" || !res.Participants[1].InvitePossible {
		t.Fatalf("create: %+v %v", res, err)
	}
	var to string
	_ = e.db.QueryRow(`SELECT to_jid FROM send_audit WHERE id=?`, res.AuditID).Scan(&to)
	if to != "120363999999999999@g.us" || e.fg.stateCalls != 0 {
		t.Fatalf("create audit: %q (state=%d)", to, e.fg.stateCalls)
	}
	// empty description = clear
	r := greq(GroupKindSetTopic)
	if res, err := e.gs.Execute(ctx, r); err != nil || res.Status != "done" {
		t.Fatalf("clear description: %+v %v", res, err)
	}
	r.Topic = "Regras:\n1. respeito"
	if _, err := e.gs.Execute(ctx, r); err != nil {
		t.Fatal(err)
	}
	if e.fg.calls[1] != "topic:" || e.fg.calls[2] != "topic:Regras:\n1. respeito" {
		t.Fatalf("calls: %q", e.fg.calls)
	}
}

func TestGroupDisabledAndOffline(t *testing.T) {
	e := setupGroups(t)
	ctx := context.Background()
	e.gs.Cfg.Enabled = false
	if _, err := e.gs.Execute(ctx, greq(GroupKindAdd, known(3))); code(err) != "disabled" || err.Rule != "groups_disabled" {
		t.Fatalf("groups.enabled=false: %+v", err)
	}
	e.gs.Cfg.Enabled, e.svc.Cfg.Enabled = true, false
	if _, err := e.gs.Execute(ctx, greq(GroupKindAdd, known(3))); code(err) != "disabled" || err.Rule != "send_disabled" {
		t.Fatalf("send.enabled=false: %+v", err)
	}
	e.svc.Cfg.Enabled = true
	e.fg.connected = false
	if _, err := e.gs.Execute(ctx, greq(GroupKindAdd, known(3))); code(err) != "not_connected" {
		t.Fatalf("offline: %+v", err)
	}
	if e.fg.n() != 0 {
		t.Fatalf("called WhatsApp: %v", e.fg.calls)
	}
}

func TestGroupFailuresAndAutoKillSwitch(t *testing.T) {
	e := setupGroups(t)
	ctx := context.Background()
	// semantic rejections do not trigger the automatic kill switch
	e.fg.callErr = fmt.Errorf("%w: z", wa.ErrGroupForbidden)
	for i := 0; i < 3; i++ {
		if _, err := e.gs.Execute(ctx, greq(GroupKindAdd, known(3+i))); code(err) != "group_forbidden" {
			t.Fatalf("forbidden: %+v", err)
		}
	}
	if st, _ := e.ks.Get(ctx); st.State != "off" {
		t.Fatalf("kill switch triggered by rejections: %+v", st)
	}
	e.fg.callErr = fmt.Errorf("%w: w", wa.ErrGroupRejected)
	if _, err := e.gs.Execute(ctx, greq(GroupKindAdd, known(7))); code(err) != "invalid_argument" || err.Rule != "rejected_by_whatsapp" {
		t.Fatalf("406: %+v", err)
	}
	// transport failures count
	e.fg.callErr = errors.New("request timed out")
	for i := 0; i < 3; i++ {
		_, _ = e.gs.Execute(ctx, greq(GroupKindAdd, known(8+i%2)))
	}
	if st, _ := e.ks.Get(ctx); st.State != "read_only" {
		t.Fatalf("kill switch should have triggered after 3 failures: %+v", st)
	}
	if n := auditRows(t, e, `outcome='failed' AND block_reason='timeout'`); n != 3 {
		t.Fatalf("failure audit = %d", n)
	}
}
