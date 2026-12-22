// Package webhook (Etapa 2c): entrega os eventos da webhook_outbox por POST JSON assinado.
//
//	X-WA-MCP-Timestamp: <unix segundos>
//	X-WA-MCP-Signature: sha256=<hex HMAC-SHA256(segredo, "<timestamp>.<corpo>")>
//	X-Hub-Signature-256: sha256=<hex HMAC-SHA256(segredo, corpo cru)>  (padrão GitHub, sem timestamp)
//	X-WA-MCP-Delivery:  <delivery_id> (estável entre tentativas → idempotência no recetor)
//	X-Webhook-Signature: t=<unix seconds>,v1=<hex HMAC-SHA256(secret, "<t>.<raw body>")>  (only with StripeSignature)
//
// Retry com backoff exponencial até MaxAttempts; depois 'failed' (fica na tabela para auditoria).
// Sem URL configurado o worker não arranca e nada é enfileirado (Etapa 2c desligada).
// Erros guardados nunca incluem conteúdo de mensagens (só estado HTTP / erro de rede).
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
	"wa-mcp/internal/allowlist"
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
	Allow       *allowlist.Engine // chat allowlist, checked again right before every delivery

	// StripeSignature adds the X-Webhook-Signature header ([webhook] stripe_signature). Off: headers are unchanged.
	StripeSignature bool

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

// Sign devolve o valor do cabeçalho X-WA-MCP-Signature (HMAC sobre "<timestamp>.<corpo>").
func Sign(secret []byte, ts string, body []byte) string {
	return "sha256=" + timestampedMAC(secret, ts, body)
}

// SignStripe returns the X-Webhook-Signature value, in the format of Stripe's signature header: t=<ts>,v1=<hex>.
func SignStripe(secret []byte, ts string, body []byte) string {
	return "t=" + ts + ",v1=" + timestampedMAC(secret, ts, body)
}

// timestampedMAC is the lowercase hex HMAC-SHA256 of "<ts>.<body>".
func timestampedMAC(secret []byte, ts string, body []byte) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(ts))
	m.Write([]byte("."))
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

// SignHub devolve o valor de X-Hub-Signature-256 (HMAC sobre o corpo cru, padrão GitHub).
func SignHub(secret, body []byte) string {
	m := hmac.New(sha256.New, secret)
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

// Verify — para recetores/testes: compara em tempo constante e rejeita timestamps com mais de `skew`.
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

// RunOne entrega um evento pronto. Devolve false se não havia nenhum.
func (w *Worker) RunOne(ctx context.Context) (bool, error) {
	w.init()
	now := w.Now()
	var id int64
	var attempts int
	var body, chatJID string
	err := w.DB.QueryRowContext(ctx, `SELECT id, attempts, payload_json, chat_jid FROM webhook_outbox WHERE state='pending' AND next_attempt_ts <= ? ORDER BY next_attempt_ts, id LIMIT 1`,
		now.UnixMilli()).Scan(&id, &attempts, &body, &chatJID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if w.Allow.On() {
		var send bool
		if body, send, err = w.authorize(ctx, id, chatJID, body, now); err != nil || !send {
			return err == nil, err
		}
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
		msg = "rede: " + errClass(derr)
	}
	w.mu.Lock()
	w.last = msg
	w.mu.Unlock()
	// 4xx (exceto 408/429) não melhora com retry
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

// authorize applies the current allowlist level to a queued event. Not listed any more → 'dropped' (final). When the
// list cannot be read the event is not sent, but stays queued. The body follows the current level.
func (w *Worker) authorize(ctx context.Context, id int64, chatJID, body string, now time.Time) (string, bool, error) {
	drop := func(reason string) (string, bool, error) {
		_, err := w.DB.ExecContext(ctx, `UPDATE webhook_outbox SET state='dropped', last_error=? WHERE id=?`, reason, id)
		return "", false, err
	}
	d := w.Allow.Check(ctx, nil, chatJID)
	if d.Err != nil {
		w.Log.Error("allowlist unreadable: webhook held (fail-closed)", "err", d.Err)
		_, err := w.DB.ExecContext(ctx, `UPDATE webhook_outbox SET last_error='allowlist_unavailable', next_attempt_ts=? WHERE id=?`, now.Add(time.Minute).UnixMilli(), id)
		return "", false, err
	}
	if d.Level == allowlist.None {
		return drop("chat_not_authorized")
	}
	next, err := contract.WithAllowlistLevel(body, string(d.Level))
	if err != nil {
		return drop("invalid_payload")
	}
	if next != body {
		if _, err := w.DB.ExecContext(ctx, `UPDATE webhook_outbox SET payload_json=? WHERE id=?`, next, id); err != nil {
			return "", false, err
		}
	}
	return next, true, nil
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
		return "cancelado"
	}
	var ne interface{ Timeout() bool }
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	return "falha de ligação"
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
	if w.StripeSignature {
		req.Header.Set("X-Webhook-Signature", SignStripe(w.Secret, ts, body))
	}
	resp, err := w.HTTP.Do(req)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	return resp.StatusCode, nil
}

// deliveryID extrai "delivery_id" do corpo sem o reinterpretar (campo de metadados confiável).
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

// TestPayload é um evento sintético (event=test), sem dados reais de conversa.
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
			Text: "evento de teste wa-mcp; sem dados reais de conversa",
		},
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return []byte(`{"schema_version":1,"event":"test"}`)
	}
	return b
}

// SendTest entrega um evento de teste pelo mesmo caminho (cabeçalhos e HMAC) do worker.
// Não escreve na outbox (o esquema só admite message_new e audio_transcribed).
func (w *Worker) SendTest(ctx context.Context) (int, error) {
	w.init()
	if w.URL == "" || len(w.Secret) == 0 {
		return 0, fmt.Errorf("webhook sem URL ou segredo")
	}
	return w.deliver(ctx, TestPayload(w.Now()))
}
