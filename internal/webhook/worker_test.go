package webhook

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/marmottajr/whatsapp-mcp/internal/store/sqlite"
)

func TestSignVerify(t *testing.T) {
	sec := []byte("0123456789abcdef0123456789abcdef")
	body := []byte(`{"a":1}`)
	now := time.Unix(1_800_000_000, 0)
	sig := Sign(sec, "1800000000", body)
	if !Verify(sec, "1800000000", sig, body, now, 5*time.Minute) {
		t.Fatal("verify")
	}
	if Verify(sec, "1800000000", sig, []byte(`{"a":2}`), now, 5*time.Minute) {
		t.Fatal("corpo alterado aceite")
	}
	if Verify(sec, "1800000000", sig, body, now.Add(time.Hour), 5*time.Minute) {
		t.Fatal("replay aceite")
	}
}

func db(t *testing.T) *sql.DB {
	d, err := sqlite.OpenArchive(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	if _, err := sqlite.Migrate(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestDeliveryRetryAndSignature(t *testing.T) {
	d := db(t)
	sec := []byte("0123456789abcdef0123456789abcdef")
	body := `{"schema_version":1,"event":"message_new","delivery_id":"whk_abc","untrusted_content":{"text":"oi"}}`
	_, _ = d.Exec(`INSERT INTO webhook_outbox (event_type, chat_jid, wa_message_id, payload_json, next_attempt_ts, created_ts) VALUES ('message_new','c','m1',?,0,0)`, body)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		b, _ := io.ReadAll(r.Body)
		if !Verify(sec, r.Header.Get("X-WA-MCP-Timestamp"), r.Header.Get("X-WA-MCP-Signature"), b, time.Now(), 3*time.Hour) || string(b) != body {
			w.WriteHeader(401)
			return
		}
		if r.Header.Get("X-WA-MCP-Delivery") != "whk_abc" {
			w.WriteHeader(400)
			return
		}
		if calls == 1 {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(204)
	}))
	defer srv.Close()
	now := time.Now()
	w := &Worker{DB: d, URL: srv.URL, Secret: sec, Now: func() time.Time { return now }}
	w.RunOne(context.Background())
	var st string
	var att int
	_ = d.QueryRow(`SELECT state, attempts FROM webhook_outbox`).Scan(&st, &att)
	if st != "pending" || att != 1 {
		t.Fatalf("após 503: %s %d", st, att)
	}
	if ok, _ := w.RunOne(context.Background()); ok {
		t.Fatal("backoff ignorado")
	}
	now = now.Add(time.Hour)
	w.RunOne(context.Background())
	_ = d.QueryRow(`SELECT state FROM webhook_outbox`).Scan(&st)
	if st != "delivered" || calls != 2 {
		t.Fatalf("estado=%s calls=%d", st, calls)
	}
}

func TestPermanentFailure(t *testing.T) {
	d := db(t)
	_, _ = d.Exec(`INSERT INTO webhook_outbox (event_type, chat_jid, wa_message_id, payload_json, next_attempt_ts, created_ts) VALUES ('message_new','c','m1','{}',0,0)`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(410) }))
	defer srv.Close()
	w := &Worker{DB: d, URL: srv.URL, Secret: []byte("0123456789abcdef0123456789abcdef")}
	w.RunOne(context.Background())
	var st, le string
	_ = d.QueryRow(`SELECT state, last_error FROM webhook_outbox`).Scan(&st, &le)
	if st != "failed" || le != "http 410" {
		t.Fatalf("%s %s", st, le)
	}
}
