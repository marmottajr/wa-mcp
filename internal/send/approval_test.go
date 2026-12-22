package send

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"wa-mcp/internal/allowlist"
	"wa-mcp/internal/wa"
)

func anyScope(bool) bool { return true }

func allowSetup(t *testing.T, level allowlist.Level, jids ...string) *tenv {
	t.Helper()
	e := setup(t)
	e.svc.Allow = &allowlist.Engine{DB: e.db, Enabled: true, TTL: time.Hour, Own: e.fc.OwnJIDs}
	e.svc.ApprovalDir = e.dir
	for _, j := range jids {
		if _, err := allowlist.Add(context.Background(), e.db, j, level, ""); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

func (e *tenv) approvalState(t *testing.T, id string) string {
	t.Helper()
	var s string
	if err := e.db.QueryRow(`SELECT state||':'||COALESCE(error_text,'') FROM pending_approvals WHERE id=?`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// The send queue can wait for seconds: a chat removed meanwhile gets nothing.
func TestAllowlistRecheckedAfterTheQueue(t *testing.T) {
	ctx := context.Background()
	for _, level := range []allowlist.Level{allowlist.Auto, allowlist.Read} {
		e := allowSetup(t, level, known(0))
		var id string
		if level == allowlist.Read {
			_, err := e.svc.Execute(ctx, textReq(known(0), "x", ""))
			if code(err) != CodeApprovalRequired {
				t.Fatal(err)
			}
			id = err.Approval.ID
		}
		if _, err := e.svc.Execute(ctx, textReq(ownPN, "opens the gap", "")); err != nil {
			t.Fatal(err)
		}
		e.svc.Sleep = func(context.Context, time.Duration) error {
			_, err := allowlist.Remove(ctx, e.db, known(0))
			return err
		}
		var err *Err
		if id == "" {
			_, err = e.svc.Execute(ctx, textReq(known(0), "x", ""))
		} else {
			_, err = e.svc.Confirm(ctx, id, "", nil, anyScope)
		}
		if code(err) != "chat_not_authorized" || e.fc.count() != 1 {
			t.Fatalf("%s: %v sent=%d", level, err, e.fc.count())
		}
		if id != "" && e.approvalState(t, id) != "rejected:chat_not_authorized" {
			t.Fatal(e.approvalState(t, id))
		}
	}
}

// phoneClient answers a lookup with another JID.
type phoneClient struct {
	*fakeClient
	jid string
}

func (p phoneClient) ResolvePhone(context.Context, string) (string, bool, error) {
	return p.jid, true, nil
}

func TestAllowlistChecksTheResolvedNumber(t *testing.T) {
	ctx := context.Background()
	const typed = "+5511960000001"
	e := allowSetup(t, allowlist.Auto, typed)
	e.svc.Client = phoneClient{e.fc, "551160000001@s.whatsapp.net"} // same person without the ninth digit
	if r, err := e.svc.Execute(ctx, textReq(typed, "x", "")); err != nil || r.ChatJID != "551160000001@s.whatsapp.net" {
		t.Fatalf("%v %v", r, err)
	}
	e = allowSetup(t, allowlist.Auto, typed)
	e.svc.Client = phoneClient{e.fc, "15550000099@s.whatsapp.net"} // somebody else
	if _, err := e.svc.Execute(ctx, textReq(typed, "x", "")); code(err) != "chat_not_authorized" || e.fc.count() != 0 {
		t.Fatalf("%v sent=%d", err, e.fc.count())
	}
	// the number actually used has level read: staged for that number, not sent
	if _, err := allowlist.Add(ctx, e.db, "+15550000099", allowlist.Read, ""); err != nil {
		t.Fatal(err)
	}
	_, err := e.svc.Execute(ctx, textReq(typed, "x", ""))
	if code(err) != CodeApprovalRequired || e.fc.count() != 0 {
		t.Fatalf("%v sent=%d", err, e.fc.count())
	}
	var targets string
	if e.db.QueryRow(`SELECT target_jids FROM pending_approvals WHERE id=?`, err.Approval.ID).Scan(&targets); targets != `["15550000099@s.whatsapp.net"]` {
		t.Fatalf("staged for %s", targets)
	}
}

// Guards that stop the action before WhatsApp keep the approval; a failed send consumes it (it may have been delivered).
func TestConfirmFailures(t *testing.T) {
	ctx := context.Background()
	e := allowSetup(t, allowlist.Read, known(0))
	stage := func(text string) string {
		t.Helper()
		_, err := e.svc.Execute(ctx, textReq(known(0), text, ""))
		if code(err) != CodeApprovalRequired {
			t.Fatal(err)
		}
		return err.Approval.ID
	}
	id := stage("a")
	e.fc.connected = false
	if _, err := e.svc.Confirm(ctx, id, "", nil, anyScope); code(err) != "not_connected" || e.approvalState(t, id) != "pending:not_connected" {
		t.Fatalf("%v %s", err, e.approvalState(t, id))
	}
	e.fc.connected = true
	e.fc.fail = context.DeadlineExceeded
	if _, err := e.svc.Confirm(ctx, id, "", nil, anyScope); code(err) != "internal" || e.approvalState(t, id) != "approved:internal" {
		t.Fatalf("%v %s", err, e.approvalState(t, id))
	}
	e.fc.fail = nil
	if _, err := e.svc.Confirm(ctx, id, "", nil, anyScope); code(err) != "approval_already_resolved" || e.fc.count() != 0 {
		t.Fatalf("retried after a possible delivery: %v", err)
	}
	// limits still apply to approved actions
	e.svc.Cfg.Limits.PerChatPerMin = 1
	a, b := stage("b"), stage("c")
	if _, err := e.svc.Confirm(ctx, a, "", nil, anyScope); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Confirm(ctx, b, "", nil, anyScope); code(err) != "rate_limited" || e.approvalState(t, b) != "pending:rate_limited" {
		t.Fatalf("%v", err)
	}
	e.advance(2 * time.Minute)
	if _, err := e.svc.Confirm(ctx, b, "", nil, anyScope); err != nil || e.fc.count() != 2 {
		t.Fatalf("%v sent=%d", err, e.fc.count())
	}
	// deadline
	id = stage("d")
	e.advance(time.Hour)
	if _, err := e.svc.Confirm(ctx, id, "", nil, anyScope); code(err) != "approval_expired" {
		t.Fatal(err)
	}
}

func TestSweepApprovals(t *testing.T) {
	ctx := context.Background()
	e := allowSetup(t, allowlist.Read, known(0))
	e.svc.Now = nil // file times are real
	media := func() string {
		t.Helper()
		r := Request{Tool: "send_media", KeyID: "k", To: known(0), Kind: "document"}
		r.Build = func(string, string) (wa.OutMessage, error) {
			return wa.OutMessage{Kind: "document", Media: &wa.OutMedia{Data: []byte("data"), Mime: "application/pdf"}}, nil
		}
		_, err := e.svc.Execute(ctx, r)
		if code(err) != CodeApprovalRequired {
			t.Fatal(err)
		}
		return err.Approval.ID
	}
	exists := func(id string) bool { _, err := os.Stat(e.svc.blobPath(id)); return err == nil }
	live, expired, crashed := media(), media(), media()
	other := filepath.Join(e.dir, "up_unrelated")
	_ = os.WriteFile(other, []byte("x"), 0o600)
	past := time.Now().Add(-2 * time.Hour)
	for _, id := range []string{live, expired, crashed} {
		_ = os.Chtimes(e.svc.blobPath(id), past, past)
	}
	if _, err := e.db.Exec(`UPDATE pending_approvals SET expires_ts=1 WHERE id=?`, expired); err != nil {
		t.Fatal(err)
	}
	if err := allowlist.Claim(ctx, e.db, crashed, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	e.svc.SweepApprovals(ctx, false)
	if !exists(live) || exists(expired) || !exists(crashed) {
		t.Fatal("periodic sweep")
	}
	e.svc.SweepApprovals(ctx, true)
	if _, err := os.Stat(other); err != nil || !exists(live) || exists(crashed) || e.approvalState(t, crashed) != "approved:interrupted" {
		t.Fatal("startup sweep")
	}
	if _, err := e.svc.Confirm(ctx, crashed, "", nil, anyScope); code(err) != "approval_already_resolved" {
		t.Fatal(err)
	}
}
