package webhook

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"wa-mcp/internal/allowlist"
)

func TestAllowlistRecheckedOnEveryDelivery(t *testing.T) {
	d := db(t)
	ctx := context.Background()
	const chat = "15550000002@s.whatsapp.net"
	sec := []byte("0123456789abcdef0123456789abcdef")
	var bodies []string
	status := 503
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Header.Get("X-Hub-Signature-256") != SignHub(sec, b) {
			t.Error("signature does not match the body sent")
		}
		bodies = append(bodies, string(b))
		w.WriteHeader(status)
	}))
	defer srv.Close()
	now := time.Now()
	w := &Worker{DB: d, URL: srv.URL, Secret: sec, Now: func() time.Time { return now }, Allow: &allowlist.Engine{DB: d, Enabled: true}}
	queue := func(id string) {
		t.Helper()
		if _, err := d.Exec(`INSERT INTO webhook_outbox (event_type, chat_jid, wa_message_id, payload_json, next_attempt_ts, created_ts) VALUES ('message_new',?,?,?,0,0)`,
			chat, id, `{"schema_version":1,"event":"message_new","delivery_id":"whk_`+id+`","allowlist_level":"read"}`); err != nil {
			t.Fatal(err)
		}
	}
	run := func() {
		t.Helper()
		if _, err := w.RunOne(ctx); err != nil {
			t.Fatal(err)
		}
	}
	row := func(id string) (state, lastErr string) {
		t.Helper()
		if err := d.QueryRow(`SELECT state, COALESCE(last_error,'') FROM webhook_outbox WHERE wa_message_id=?`, id).Scan(&state, &lastErr); err != nil {
			t.Fatal(err)
		}
		return
	}
	if _, err := allowlist.Add(ctx, d, chat, allowlist.Read, ""); err != nil {
		t.Fatal(err)
	}
	// 503, then the level changes, then it is removed while the retry waits
	queue("m1")
	run()
	if st, _ := row("m1"); st != "pending" || len(bodies) != 1 || !strings.Contains(bodies[0], `"allowlist_level":"read"`) {
		t.Fatalf("%s %v", st, bodies)
	}
	if _, err := allowlist.Set(ctx, d, chat, allowlist.Auto, nil); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	run()
	if len(bodies) != 2 || !strings.Contains(bodies[1], `"allowlist_level":"auto"`) || strings.Count(bodies[1], "allowlist_level") != 1 {
		t.Fatalf("level not refreshed: %v", bodies)
	}
	if _, err := allowlist.Remove(ctx, d, chat); err != nil {
		t.Fatal(err)
	}
	now = now.Add(24 * time.Hour)
	run()
	if st, le := row("m1"); st != "dropped" || le != "chat_not_authorized" || len(bodies) != 2 {
		t.Fatalf("%s %s posts=%d", st, le, len(bodies))
	}
	// authorizing again does not bring it back
	if _, err := allowlist.Add(ctx, d, chat, allowlist.Auto, ""); err != nil {
		t.Fatal(err)
	}
	if ok, _ := w.RunOne(ctx); ok || len(bodies) != 2 {
		t.Fatal("dropped event delivered")
	}
	// unreadable list: held, not sent and not lost
	status = 204
	queue("m2")
	if _, err := d.Exec(`ALTER TABLE chat_allowlist RENAME TO broken`); err != nil {
		t.Fatal(err)
	}
	run()
	if st, le := row("m2"); st != "pending" || le != "allowlist_unavailable" || len(bodies) != 2 {
		t.Fatalf("%s %s posts=%d", st, le, len(bodies))
	}
	if _, err := d.Exec(`ALTER TABLE broken RENAME TO chat_allowlist`); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	run()
	if st, _ := row("m2"); st != "delivered" || len(bodies) != 3 {
		t.Fatalf("%s posts=%d", st, len(bodies))
	}
}
