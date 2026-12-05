package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/marmottajr/whatsapp-mcp/internal/contract"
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
		if r.Header.Get("Content-Type") != "application/json" {
			w.WriteHeader(415)
			return
		}
		if !Verify(sec, r.Header.Get("X-WA-MCP-Timestamp"), r.Header.Get("X-WA-MCP-Signature"), b, time.Now(), 3*time.Hour) || string(b) != body {
			w.WriteHeader(401)
			return
		}
		if r.Header.Get("X-Hub-Signature-256") != SignHub(sec, b) || r.Header.Get("X-Hub-Signature-256") != SignHub(sec, []byte(body)) {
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

func TestSignHubExactRawBody(t *testing.T) {
	sec := []byte("0123456789abcdef0123456789abcdef")
	// corpo cru exactamente como vai no POST (sem newline extra, bytes idênticos)
	body := []byte(`{"schema_version":1,"event":"test","delivery_id":"whk_test_1","untrusted_content":{"text":"evento de teste wa-mcp; sem dados reais de conversa"}}`)
	got := SignHub(sec, body)
	mac := hmac.New(sha256.New, sec)
	mac.Write(body)
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if got != want {
		t.Fatalf("SignHub=%s want=%s", got, want)
	}
	if SignHub(sec, append(body, 0x0a)) == got {
		t.Fatal("HMAC não distingue um byte a mais no corpo")
	}
	// o caminho de entrega envia este mesmo slice
	var captured []byte
	var hub, ctype string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured, _ = io.ReadAll(r.Body)
		hub = r.Header.Get("X-Hub-Signature-256")
		ctype = r.Header.Get("Content-Type")
		w.WriteHeader(204)
	}))
	defer srv.Close()
	wk := &Worker{URL: srv.URL, Secret: sec, Now: func() time.Time { return time.Unix(1_800_000_000, 0) }}
	st, err := wk.deliver(context.Background(), body)
	if err != nil || st != 204 {
		t.Fatalf("deliver %d %v", st, err)
	}
	if !bytes.Equal(captured, body) {
		t.Fatalf("corpo enviado != slice assinado")
	}
	if ctype != "application/json" {
		t.Fatalf("Content-Type=%s", ctype)
	}
	if hub != want || hub != SignHub(sec, captured) {
		t.Fatal("X-Hub-Signature-256 não é o HMAC do corpo cru enviado")
	}
}

func TestSendTestSynthetic(t *testing.T) {
	sec := []byte("0123456789abcdef0123456789abcdef")
	var ev contract.WebhookEvent
	var raw []byte
	var headers http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ = io.ReadAll(r.Body)
		headers = r.Header.Clone()
		if err := json.Unmarshal(raw, &ev); err != nil {
			w.WriteHeader(400)
			return
		}
		w.WriteHeader(202)
	}))
	defer srv.Close()
	wk := &Worker{URL: srv.URL, Secret: sec}
	st, err := wk.SendTest(context.Background())
	if err != nil || st != 202 {
		t.Fatalf("SendTest %d %v", st, err)
	}
	if ev.Event != "test" || ev.Message.MessageID != "test" || ev.Message.ChatJID != "test@example.invalid" {
		t.Fatalf("payload não é sintético: %+v", ev)
	}
	if ev.Untrusted.Text != "evento de teste wa-mcp; sem dados reais de conversa" {
		t.Fatal("texto de teste")
	}
	if ev.Message.Muted != nil {
		t.Fatal("muted do teste deve ser null")
	}
	if ev.Message.Archived == nil || *ev.Message.Archived {
		t.Fatal("archived do teste")
	}
	if headers.Get("X-Hub-Signature-256") != SignHub(sec, raw) {
		t.Fatal("teste não foi assinado pelo caminho normal")
	}
	if headers.Get("X-WA-MCP-Signature") == "" || headers.Get("X-WA-MCP-Delivery") != ev.DeliveryID {
		t.Fatal("cabeçalhos WA-MCP em falta")
	}
	if ev.Notice != contract.UntrustedNotice {
		t.Fatal("notice")
	}
}
