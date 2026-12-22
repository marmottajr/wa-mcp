package process

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"wa-mcp/internal/allowlist"
)

func allowEnv(t *testing.T) *env {
	e := newEnv(t, Options{WebhookEnabled: true, WebhookTypes: []string{"text"}})
	e.p.Opt.Allow = &allowlist.Engine{DB: e.db, Enabled: true, Own: func() (string, string) { return me, meLID }}
	return e
}

func (e *env) allow(jid string, l allowlist.Level) {
	e.t.Helper()
	if _, err := allowlist.Add(context.Background(), e.db, jid, l, ""); err != nil {
		e.t.Fatal(err)
	}
}

const queued = `SELECT COALESCE(group_concat(wa_message_id||'='||COALESCE(json_extract(payload_json,'$.allowlist_level'),'-')),'') FROM (SELECT * FROM webhook_outbox ORDER BY id)`

func TestAllowlistFiltersWebhooksNotTheArchive(t *testing.T) {
	const grp, bob = "120363000000000001@g.us", "1555922222222@s.whatsapp.net"
	e := allowEnv(t)
	e.raw("message", msg(ana, ana, "E1", "archived anyway", t0, false)) // empty list: fail-closed
	e.run()
	if v := e.one(queued); v != "" {
		t.Fatalf("empty list: %s", v)
	}
	if v := e.one(`SELECT text FROM messages WHERE wa_message_id='E1'`); v != "archived anyway" {
		t.Fatal("message of an unauthorized chat not archived")
	}
	if v := e.one(`SELECT COUNT(*) FROM events_feed WHERE kind='message_new'`); v != "1" {
		t.Fatalf("events_feed is pull-only and must not be filtered: %s", v)
	}
	// authorizing later is not retroactive
	e.allow(ana, allowlist.Read)
	e.allow(grp, allowlist.Auto)
	e.run()
	if v := e.one(queued); v != "" {
		t.Fatalf("retroactive: %s", v)
	}
	at := func(i int) time.Time { return t0.Add(time.Duration(i) * time.Minute) }
	e.raw("message", msg(ana, ana, "R1", "x", at(1), false))
	e.raw("message", msg(grp, bob, "G1", "any member of the group", at(2), false))
	e.raw("message", msg(bob, bob, "B1", "but not their DM", at(3), false))
	e.run()
	if v := e.one(queued); v != "R1=read,G1=auto" {
		t.Fatalf("queued: %s", v)
	}
	// a person does not authorize a group
	const grp2 = "120363000000000002@g.us"
	e.raw("message", msg(grp2, ana, "G2", "x", at(4), false))
	e.run()
	if v := e.one(`SELECT COUNT(*) FROM webhook_outbox WHERE wa_message_id='G2'`); v != "0" {
		t.Fatal("group authorized by one of its members")
	}
	// unreadable list: archived, not notified
	if _, err := e.db.Exec(`DROP TABLE chat_allowlist`); err != nil {
		t.Fatal(err)
	}
	e.raw("message", msg(ana, ana, "R2", "x", at(5), false))
	e.run()
	if e.one(`SELECT COUNT(*) FROM messages WHERE wa_message_id='R2'`) != "1" || e.one(`SELECT COUNT(*) FROM webhook_outbox WHERE wa_message_id='R2'`) != "0" {
		t.Fatal("unreadable list")
	}
}

func TestAllowlistInboundLID(t *testing.T) {
	e := allowEnv(t)
	e.allow(ana, allowlist.Auto)
	e.raw("message", msg(anaLID, anaLID, "L1", "x", t0, false)) // number unknown
	e.run()
	if v := e.one(queued); v != "" {
		t.Fatalf("unresolved LID notified: %s", v)
	}
	if _, err := e.db.Exec(`INSERT INTO lid_pn_map(lid_jid,pn_jid,source,observed_ts) VALUES(?,?,'message',0)`, anaLID, ana); err != nil {
		t.Fatal(err)
	}
	e.raw("message", msg(anaLID, anaLID, "L2", "x", t0.Add(time.Minute), false))
	e.run()
	if v := e.one(queued); v != "L2=auto" {
		t.Fatalf("resolved LID: %s", v)
	}
}

// Apart from allowlist_level the payload is byte for byte the usual one; disabled, there is no trace of it.
func TestAllowlistPayloadShape(t *testing.T) {
	bodyOf := func(e *env) string {
		e.raw("message", msg(ana, ana, "P1", "a <b> & \"c\" é", t0, false))
		e.run()
		return e.one(`SELECT payload_json FROM webhook_outbox`)
	}
	on := allowEnv(t)
	on.allow(ana, allowlist.Read)
	off := newEnv(t, Options{WebhookEnabled: true, WebhookTypes: []string{"text"}})
	off.p.Opt.Allow = &allowlist.Engine{DB: off.db}
	bare := newEnv(t, Options{WebhookEnabled: true, WebhookTypes: []string{"text"}})
	a, b, c := bodyOf(on), bodyOf(off), bodyOf(bare)
	if b != c || strings.Contains(b, "allowlist") {
		t.Fatalf("disabled payload changed: %s", b)
	}
	if a != strings.TrimSuffix(b, "}")+`,"allowlist_level":"read"}` {
		t.Fatalf("enabled payload:\n%s\n%s", a, b)
	}
	if !json.Valid([]byte(a)) {
		t.Fatal("invalid JSON")
	}
}
