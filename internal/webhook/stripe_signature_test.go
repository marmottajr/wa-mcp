package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"testing"
	"time"
)

const stripeTestSecret = "0123456789abcdef0123456789abcdef"

// request is what the receiver saw.
type request struct {
	header http.Header
	body   []byte
}

// receiver records every request and answers with the given statuses, in order (the last one repeats).
func receiver(t *testing.T, statuses ...int) (string, *[]request) {
	t.Helper()
	var got []request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, request{r.Header.Clone(), b})
		w.WriteHeader(statuses[min(len(got), len(statuses))-1])
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &got
}

// wantStripe computes the header without any code from the package under test.
func wantStripe(ts int64, body []byte) string {
	n := strconv.FormatInt(ts, 10)
	m := hmac.New(sha256.New, []byte(stripeTestSecret))
	m.Write(append([]byte(n+"."), body...))
	return "t=" + n + ",v1=" + hex.EncodeToString(m.Sum(nil))
}

func TestStripeSignatureFixedVector(t *testing.T) {
	// Unicode, irregular whitespace, an escape and a trailing newline: any re-encoding of the body changes the HMAC.
	body := []byte(`{"text": "olá 👋\n",  "n":1 }` + "\n")
	// printf '1800000000.<body>' | openssl dgst -sha256 -hmac <secret>
	const want = "t=1800000000,v1=3b40de225bb8340df29b7fa4114878b4bfdafdc5b5d581aeed35ce6fd3c73d26"
	if w := wantStripe(1_800_000_000, body); w != want {
		t.Fatalf("test vector: %s", w)
	}
	if got := SignStripe([]byte(stripeTestSecret), "1800000000", body); got != want {
		t.Fatalf("SignStripe = %s, want %s", got, want)
	}

	url, got := receiver(t, 204)
	w := &Worker{URL: url, Secret: []byte(stripeTestSecret), StripeSignature: true, Now: func() time.Time { return time.Unix(1_800_000_000, 0) }}
	if st, err := w.deliver(context.Background(), body); err != nil || st != 204 {
		t.Fatalf("deliver: %d %v", st, err)
	}
	r := (*got)[0]
	if !bytes.Equal(r.body, body) {
		t.Fatalf("body sent = %q", r.body)
	}
	if h := r.header.Values("X-Webhook-Signature"); !reflect.DeepEqual(h, []string{want}) {
		t.Fatalf("X-Webhook-Signature = %q, want %s", h, want)
	}
}

func TestStripeSignatureOffByDefault(t *testing.T) {
	body := []byte(`{"delivery_id":"whk_abc","text":"olá"}`)
	url, got := receiver(t, 204)
	now := func() time.Time { return time.Unix(1_800_000_000, 0) }
	for _, w := range []*Worker{
		{URL: url, Secret: []byte(stripeTestSecret), Now: now},
		{URL: url, Secret: []byte(stripeTestSecret), Now: now, StripeSignature: true},
	} {
		if st, err := w.deliver(context.Background(), body); err != nil || st != 204 {
			t.Fatalf("deliver: %d %v", st, err)
		}
	}
	hexMAC := func(msg string) string {
		m := hmac.New(sha256.New, []byte(stripeTestSecret))
		m.Write([]byte(msg))
		return hex.EncodeToString(m.Sum(nil))
	}
	// The complete header set, so that an added, removed or altered header is noticed.
	want := http.Header{
		"Accept-Encoding":     {"gzip"}, // net/http
		"Content-Length":      {strconv.Itoa(len(body))},
		"Content-Type":        {"application/json"},
		"User-Agent":          {"wa-mcp-webhook/1"},
		"X-Wa-Mcp-Timestamp":  {"1800000000"},
		"X-Wa-Mcp-Signature":  {"sha256=" + hexMAC("1800000000."+string(body))},
		"X-Hub-Signature-256": {"sha256=" + hexMAC(string(body))},
		"X-Wa-Mcp-Delivery":   {"whk_abc"},
	}
	off, on := (*got)[0].header, (*got)[1].header
	if !reflect.DeepEqual(off, want) {
		t.Fatalf("option off:\n got %v\nwant %v", off, want)
	}
	if on.Get("X-Webhook-Signature") == "" {
		t.Fatal("option on: header missing")
	}
	on.Del("X-Webhook-Signature")
	if !reflect.DeepEqual(on, want) {
		t.Fatalf("option on changed other headers:\n got %v\nwant %v", on, want)
	}
}

func TestStripeSignatureFreshOnRetry(t *testing.T) {
	d := db(t)
	body := "{\"delivery_id\":\"whk_abc\",  \"text\":\"ação\"}\n"
	if _, err := d.Exec(`INSERT INTO webhook_outbox (event_type, chat_jid, wa_message_id, payload_json, next_attempt_ts, created_ts) VALUES ('message_new','c','m1',?,0,0)`, body); err != nil {
		t.Fatal(err)
	}
	url, got := receiver(t, 503, 204)
	now := time.Unix(1_800_000_000, 0)
	w := &Worker{DB: d, URL: url, Secret: []byte(stripeTestSecret), StripeSignature: true, Now: func() time.Time { return now }}
	for range 2 {
		if ok, err := w.RunOne(context.Background()); !ok || err != nil {
			t.Fatalf("RunOne: %v %v", ok, err)
		}
		now = now.Add(time.Hour)
	}
	if len(*got) != 2 {
		t.Fatalf("%d requests", len(*got))
	}
	for i, ts := range []int64{1_800_000_000, 1_800_003_600} {
		r := (*got)[i]
		if string(r.body) != body {
			t.Fatalf("attempt %d: body %q", i+1, r.body)
		}
		if h := r.header.Get("X-Webhook-Signature"); h != wantStripe(ts, r.body) {
			t.Fatalf("attempt %d: %s, want %s", i+1, h, wantStripe(ts, r.body))
		}
	}
}
