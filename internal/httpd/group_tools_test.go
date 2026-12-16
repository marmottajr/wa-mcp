package httpd

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"wa-mcp/internal/wa"
)

// fakeWA also implements wa.GroupAdminClient (never touches WhatsApp).
const testGroup = "120363000000000001@g.us"

var _ wa.GroupAdminClient = (*fakeWA)(nil)

func (f *fakeWA) gcall(c string) {
	f.mu.Lock()
	f.groupCalls = append(f.groupCalls, c)
	f.mu.Unlock()
}
func (f *fakeWA) gcount() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.groupCalls) }

func (f *fakeWA) GroupState(ctx context.Context, jid string) (*wa.GroupState, error) {
	return &wa.GroupState{JID: jid, Name: "Família Reunião", Participants: []wa.GroupMember{
		{JID: ownPN, IsAdmin: true}, {JID: "1557777770000@s.whatsapp.net"}, {JID: "1555999990010@s.whatsapp.net"}}}, nil
}
func (f *fakeWA) UpdateGroupParticipants(ctx context.Context, jid string, ps []string, action string) ([]wa.GroupParticipantResult, error) {
	f.gcall(action + ":" + strings.Join(ps, ","))
	var out []wa.GroupParticipantResult
	for _, p := range ps {
		r := wa.GroupParticipantResult{JID: p}
		if p == "1555444440000@s.whatsapp.net" {
			r.Error, r.AddRequest = 403, true
		}
		out = append(out, r)
	}
	return out, nil
}
func (f *fakeWA) GroupInviteLink(ctx context.Context, jid string, reset bool) (string, error) {
	f.gcall("invite")
	return "https://chat.whatsapp.com/FakeInviteCode0000000", nil
}
func (f *fakeWA) CreateGroup(ctx context.Context, name string, ps []string) (*wa.GroupState, []wa.GroupParticipantResult, error) {
	f.gcall("create")
	return &wa.GroupState{JID: "120363000000000777@g.us", Name: name}, nil, nil
}
func (f *fakeWA) SetGroupName(ctx context.Context, jid, name string) error {
	f.gcall("name")
	return nil
}
func (f *fakeWA) SetGroupTopic(ctx context.Context, jid, topic string) error {
	f.gcall("topic")
	return nil
}
func (f *fakeWA) SetGroupPhoto(ctx context.Context, jid string, jpeg []byte) (string, error) {
	if jpeg == nil {
		f.gcall("photo:remove")
		return "remove", nil
	}
	f.gcall("photo")
	return "1700000000", nil
}

func stringify(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestGroupToolsScopeAndContract(t *testing.T) {
	e, fw := setupSend(t)
	ctx := context.Background()
	add := map[string]any{"group_jid": testGroup, "participants": []string{"+1555444440000", "1557777770000@s.whatsapp.net"}}

	// key without the `groups` scope (the typical agent key: send included) → forbidden on ALL group tools
	tokSend, _, _ := e.keys.Create(ctx, "agent", []string{"read media send admin_read"}, 0)
	s1, err := connect(t, e, tokSend)
	if err != nil {
		t.Fatal(err)
	}
	defer s1.Close()
	for name, args := range map[string]map[string]any{
		"group_add_participants":    add,
		"group_remove_participants": add,
		"group_promote_admins":      add,
		"group_demote_admins":       add,
		"group_get_invite_link":     {"group_jid": testGroup},
		"group_reset_invite_link":   {"group_jid": testGroup},
		"group_create":              {"name": "x"},
		"group_set_name":            {"group_jid": testGroup, "name": "x"},
		"group_set_description":     {"group_jid": testGroup, "description": "x"},
	} {
		if _, code := call(t, s1, name, args); code != "forbidden" {
			t.Fatalf("%s without groups scope: %q", name, code)
		}
	}
	if fw.gcount() != 0 {
		t.Fatalf("without scope reached WhatsApp: %v", fw.groupCalls)
	}

	// with `groups`
	tok, _, _ := e.keys.Create(ctx, "agent-groups", []string{"read groups admin_read"}, 0)
	s, err := connect(t, e, tok)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	out, code := call(t, s, "group_add_participants", add)
	if code != "" {
		t.Fatalf("add: %q %v", code, out)
	}
	// one error (403) and one skipped (already in the group), none ok → status failed (ok=true: the request was processed)
	if out["status"] != "failed" || out["admin_check"] != "live" || out["group_jid"] != testGroup {
		t.Fatalf("add: %v", out)
	}
	parts, _ := out["participants"].([]any)
	if len(parts) != 2 {
		t.Fatalf("participants: %v", out)
	}
	p0, _ := parts[0].(map[string]any)
	p1, _ := parts[1].(map[string]any)
	if p0["code"] != "privacy_restricted" || p0["invite_possible"] != true || p0["wa_code"] != float64(403) || p0["jid"] != "1555444440000@s.whatsapp.net" {
		t.Fatalf("403: %v", p0)
	}
	if p1["status"] != "skipped" || p1["code"] != "already_participant" {
		t.Fatalf("already in group: %v", p1)
	}
	// free-form content only in untrusted_content (group and participant names)
	if u, _ := out["untrusted_content"].(map[string]any); u["group_name"] != "Família Reunião" {
		t.Fatalf("group name outside untrusted_content: %v", out)
	}
	if u, _ := p1["untrusted_content"].(map[string]any); u["name"] != "Ana Grupo" {
		t.Fatalf("participant name: %v", p1)
	}
	if strings.Contains(stringify(stripUntrusted(out)), "Família") || strings.Contains(stringify(stripUntrusted(out)), "Ana Grupo") {
		t.Fatalf("free-form content outside untrusted_content: %v", out)
	}
	// exclusion list: excluded participant is not added; nonexistent group → not_found
	if _, code := call(t, s, "group_add_participants", map[string]any{"group_jid": testGroup, "participants": []string{"1555888880000@s.whatsapp.net"}}); code != "chat_denied" {
		t.Fatalf("excluded participant: %q", code)
	}
	if _, code := call(t, s, "group_add_participants", map[string]any{"group_jid": "1555999990010@s.whatsapp.net", "participants": []string{"+1555444440000"}}); code != "invalid_argument" {
		t.Fatalf("non-@g.us group: %q", code)
	}
	// per-call limit with details.rule
	var many []string
	for i := 0; i < 21; i++ {
		many = append(many, fmt.Sprintf("+15554444%02d00", i))
	}
	o, code := call(t, s, "group_add_participants", map[string]any{"group_jid": testGroup, "participants": many})
	if code != "invalid_argument" {
		t.Fatalf("21 participants: %q", code)
	}
	if det, _ := o["details"].(map[string]any); det["rule"] != "max_participants_per_call" || det["max"] != float64(20) {
		t.Fatalf("details: %v", o)
	}
	// dry_run does not call WhatsApp
	before := fw.gcount()
	o, code = call(t, s, "group_remove_participants", map[string]any{"group_jid": testGroup, "participants": []string{"1557777770000@s.whatsapp.net"}, "dry_run": true})
	if code != "" || o["status"] != "would_apply" || o["admin_check"] != "archive" || fw.gcount() != before {
		t.Fatalf("dry_run: %q %v", code, o)
	}
	// invite link
	o, code = call(t, s, "group_get_invite_link", map[string]any{"group_jid": testGroup})
	if link, _ := o["invite_link"].(string); code != "" || !strings.HasPrefix(link, "https://chat.whatsapp.com/") {
		t.Fatalf("invite: %q %v", code, o)
	}
	// audit with a dedicated type, participants and without the link
	a, code := call(t, s, "get_audit_log", map[string]any{"chat_jid": testGroup})
	if code != "" {
		t.Fatal(code)
	}
	ents, _ := a["entries"].([]any)
	kinds := map[string]bool{}
	for _, x := range ents {
		m, _ := x.(map[string]any)
		k, _ := m["content_kind"].(string)
		kinds[k] = true
		if strings.Contains(stringify(m), "chat.whatsapp.com") {
			t.Fatalf("link in audit: %v", m)
		}
		if m["content_kind"] == "group_add" && m["outcome"] == "sent" && m["participants"] != float64(2) {
			t.Fatalf("participants in audit: %v", m)
		}
	}
	if !kinds["group_add"] || !kinds["group_invite_get"] {
		t.Fatalf("audit: %v", kinds)
	}
	// get_send_quota includes the groups part
	q, code := call(t, s, "get_send_quota", map[string]any{})
	if g, _ := q["groups"].(map[string]any); code != "" || g == nil || g["enabled"] != true {
		t.Fatalf("groups quota: %q %v", code, q)
	}
	// names do not go into tool_calls (arguments redacted)
	if _, code := call(t, s, "group_set_name", map[string]any{"group_jid": testGroup, "name": "Nome Secreto Do Grupo"}); code != "" {
		t.Fatalf("set_name: %q", code)
	}
	var n int
	_ = e.pub.DB.QueryRow(`SELECT COUNT(*) FROM tool_calls WHERE args_redacted LIKE '%Nome Secreto%'`).Scan(&n)
	if n != 0 {
		t.Fatal("group name written to tool_calls")
	}
}
