package transcribe

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func (e *prioEnv) feed(t *testing.T) string {
	t.Helper()
	rows, err := e.db.Query(`SELECT kind || '/' || ext_kind || '/' || message_id || '/' || chat_id || '/' || payload_json FROM events_feed ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

func TestTranscriptionReadyEvents(t *testing.T) {
	e := newPrioEnv(t)
	e.w.Webhook = false // independent of the webhook
	calls := 0
	e.w.OnFeed = func() {
		calls++
		if e.feed(t) == "" {
			t.Error("signalled before the commit")
		}
	}
	e.add(t, "A", 1000, 0)
	e.drain(t)
	if got := e.feed(t); got != `chat_update/transcription_ready/1/1/{"state":"done"}` || calls != 1 {
		t.Fatalf("%s calls=%d", got, calls)
	}
	var n int
	_ = e.db.QueryRow(`SELECT count(*) FROM webhook_outbox WHERE event_type<>'message_new'`).Scan(&n)
	if n != 0 {
		t.Fatal("webhook behaviour changed")
	}
	// over the duration limit: terminal state skipped
	e.w.MaxSeconds = 2
	e.add(t, "B", 2000, 0)
	e.drain(t)
	if got := e.feed(t); !strings.HasSuffix(got, `/2/1/{"state":"skipped"}`) || calls != 2 {
		t.Fatalf("%s calls=%d", got, calls)
	}
}

func TestTranscriptionFailedEventOnlyAfterLastAttempt(t *testing.T) {
	e := newPrioEnv(t)
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }))
	defer bad.Close()
	e.w.URL, e.w.MaxAttempts = bad.URL, 2
	e.add(t, "A", 1000, 0)
	if ok, err := e.w.RunOne(context.Background()); !ok || err == nil {
		t.Fatal(ok, err)
	}
	if got := e.feed(t); got != "" {
		t.Fatalf("event while a retry is pending: %s", got)
	}
	_, _ = e.db.Exec(`UPDATE transcription_jobs SET next_attempt_ts=0`)
	_, _ = e.w.RunOne(context.Background())
	if got := e.feed(t); got != `chat_update/transcription_ready/1/1/{"state":"failed"}` {
		t.Fatal(got)
	}
}
