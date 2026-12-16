// Package webhook (Stage 2c): delivers the webhook_outbox events via signed JSON POST.
//
//	X-WA-MCP-Timestamp: <unix seconds>
//	X-WA-MCP-Signature: sha256=<hex HMAC-SHA256(secret, "<timestamp>.<body>")>
//	X-Hub-Signature-256: sha256=<hex HMAC-SHA256(secret, raw body)>  (GitHub convention, no timestamp)
//	X-WA-MCP-Delivery:  <delivery_id> (stable across attempts → idempotency at the receiver)
//
// Retry with exponential backoff up to MaxAttempts; then 'failed' (stays in the table for auditing).
// With no URL configured the worker does not start and nothing is enqueued (Stage 2c disabled).
// Stored errors never include message content (only HTTP status / network error).
package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"

	"time"
	"wa-mcp/internal/contract"
)

type Worker struct {
	DB          *sql.DB
	URL         string
	Secret      []byte
	MaxAttempts int
	Timeout     time.Duration
	Log         *slog.Logger
	HTTP        *http.Client
	Now         func() time.Time

	wake  chan struct{}
	once  sync.Once
	mu    sync.Mutex
	stats struct{ delivered, failed, attempts int64 }
	last  string
}

func (w *Worker) init() {
	w.once.Do(func() {
		w.wake = make(chan struct{}, 1)
		if w.Timeout == 0 {
			w.Timeout = 10 * time.Second
		}
		if w.HTTP == nil {
			w.HTTP = &http.Client{Timeout: w.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		}
		if w.MaxAttempts == 0 {
			w.MaxAttempts = 12
		}
		if w.Log == nil {
			w.Log = slog.Default()
		}
		if w.Now == nil {
			w.Now = time.Now
		}
	})
}

func (w *Worker) Wake() {
	w.init()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *Worker) Stats() map[string]any {
	w.mu.Lock()
	defer w.mu.Unlock()
	return map[string]any{"delivered": w.stats.delivered, "failed": w.stats.failed, "attempts": w.stats.attempts, "last_error": w.last}
}

// Sign returns the value of the X-WA-MCP-Signature header (HMAC over "<timestamp>.<body>").
func Sign(secret []byte, ts string, body []byte) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(ts))
	m.Write([]byte("."))
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

// SignHub returns the value of X-Hub-Signature-256 (HMAC over the raw body, GitHub convention).
func SignHub(secret, body []byte) string {
	m := hmac.New(sha256.New, secret)
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

// Verify — for receivers/tests: compares in constant time and rejects timestamps older than `skew`.
func Verify(secret []byte, ts, sig string, body []byte, now time.Time, skew time.Duration) bool {
	n, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	d := now.Sub(time.Unix(n, 0))
	if d < -skew || d > skew {
		return false
	}
	return hmac.Equal([]byte(Sign(secret, ts, body)), []byte(sig))
}

func (w *Worker) Run(ctx context.Context) {
	w.init()
	_, _ = w.DB.ExecContext(ctx, `UPDATE webhook_outbox SET state='pending' WHERE state='delivering'`)
	for ctx.Err() == nil {
		ok, err := w.RunOne(ctx)
		if err != nil {
			w.Log.Warn("webhook", "err", err)
		}
		if ok {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-w.wake:
		case <-time.After(15 * time.Second):
		}
	}
}

func backoff(attempt int) time.Duration {
	d := 10 * time.Second << min(attempt, 12)
	if d > 6*time.Hour {
		d = 6 * time.Hour
	}
	return d
}

// RunOne delivers one ready event. Returns false if there was none.
func (w *Worker) RunOne(ctx context.Context) (bool, error) {
	w.init()
	now := w.Now()
	var id int64
	var attempts int
	var body string
	err := w.DB.QueryRowContext(ctx, `SELECT id, attempts, payload_json FROM webhook_outbox WHERE state='pending' AND next_attempt_ts <= ? ORDER BY next_attempt_ts, id LIMIT 1`,
		now.UnixMilli()).Scan(&id, &attempts, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := w.DB.ExecContext(ctx, `UPDATE webhook_outbox SET state='delivering', attempts=attempts+1 WHERE id=?`, id); err != nil {
		return false, err
	}
	status, derr := w.deliver(ctx, []byte(body))
	w.mu.Lock()
	w.stats.attempts++
	w.mu.Unlock()
	end := w.Now().UnixMilli()
	if derr == nil && status >= 200 && status < 300 {
		w.mu.Lock()
		w.stats.delivered++
		w.mu.Unlock()
		_, err := w.DB.ExecContext(ctx, `UPDATE webhook_outbox SET state='delivered', last_status=?, last_error=NULL, delivered_ts=? WHERE id=?`, status, end, id)
		return true, err
	}
	msg := fmt.Sprintf("http %d", status)
	if derr != nil {
		msg = "network: " + errClass(derr)
	}
	w.mu.Lock()
	w.last = msg
	w.mu.Unlock()
	// 4xx (except 408/429) does not improve with retry
	permanent := status >= 400 && status < 500 && status != 408 && status != 429
	if permanent || attempts+1 >= w.MaxAttempts {
		w.mu.Lock()
		w.stats.failed++
		w.mu.Unlock()
		_, err := w.DB.ExecContext(ctx, `UPDATE webhook_outbox SET state='failed', last_status=?, last_error=? WHERE id=?`, nullInt(status), msg, id)
		return true, err
	}
	_, err = w.DB.ExecContext(ctx, `UPDATE webhook_outbox SET state='pending', last_status=?, last_error=?, next_attempt_ts=? WHERE id=?`,
		nullInt(status), msg, end+backoff(attempts).Milliseconds(), id)
	return true, err
}

func nullInt(v int) any {
	if v == 0 {
		return nil
	}
	return v
}

func errClass(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	var ne interface{ Timeout() bool }
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	return "connection failure"
}

func (w *Worker) deliver(ctx context.Context, body []byte) (int, error) {
	w.init()
	ts := strconv.FormatInt(w.Now().Unix(), 10)
	cctx, cancel := context.WithTimeout(ctx, w.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, w.URL, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "wa-mcp-webhook/1")
	req.Header.Set("X-WA-MCP-Timestamp", ts)
	req.Header.Set("X-WA-MCP-Signature", Sign(w.Secret, ts, body))
	req.Header.Set("X-Hub-Signature-256", SignHub(w.Secret, body))
	req.Header.Set("X-WA-MCP-Delivery", deliveryID(body))
	resp, err := w.HTTP.Do(req)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	return resp.StatusCode, nil
}

// deliveryID extracts "delivery_id" from the body without reinterpreting it (trusted metadata field).
func deliveryID(body []byte) string {
	k := []byte(`"delivery_id":"`)
	i := bytes.Index(body, k)
	if i < 0 {
		return ""
	}
	rest := body[i+len(k):]
	j := bytes.IndexByte(rest, '"')
	if j < 0 || j > 64 {
		return ""
	}
	return string(rest[:j])
}

// TestPayload is a synthetic event (event=test), with no real conversation data.
func TestPayload(now time.Time) []byte {
	arch := false
	ev := contract.WebhookEvent{
		SchemaVersion: 1,
		Event:         "test",
		DeliveryID:    "whk_test_" + strconv.FormatInt(now.Unix(), 10),
		Notice:        contract.UntrustedNotice,
		Message: contract.WebhookMessage{
			MessageID: "test",
			ChatJID:   "test@example.invalid",
			SenderJID: "test@example.invalid",
			Type:      "test",
			TS:        contract.TS(now.UnixMilli(), nil),
			Muted:     nil,
			Archived:  &arch,
		},
		Untrusted: contract.WebhookUntrusted{
			Text: "wa-mcp test event; no real conversation data",
		},
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return []byte(`{"schema_version":1,"event":"test"}`)
	}
	return b
}

// SendTest delivers a test event through the same path (headers and HMAC) as the worker.
// Does not write to the outbox (the schema only allows message_new and audio_transcribed).
func (w *Worker) SendTest(ctx context.Context) (int, error) {
	w.init()
	if w.URL == "" || len(w.Secret) == 0 {
		return 0, fmt.Errorf("webhook without URL or secret")
	}
	return w.deliver(ctx, TestPayload(w.Now()))
}
