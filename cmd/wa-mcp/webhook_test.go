package main

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"wa-mcp/internal/config"
)

// The service and `wa-mcp webhook test` build their worker here: the option must reach the request.
func TestWebhookWorkerStripeSignature(t *testing.T) {
	var h http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h = r.Header.Clone() }))
	defer srv.Close()
	cfg := config.Defaults()
	cfg.Webhook.URL = srv.URL
	for _, on := range []bool{false, true} {
		cfg.Webhook.StripeSignature = on
		w := newWebhookWorker(cfg, []byte("0123456789abcdef0123456789abcdef"), slog.Default())
		if st, err := w.SendTest(context.Background()); err != nil || st != 200 {
			t.Fatalf("SendTest: %d %v", st, err)
		}
		_, sent := h["X-Webhook-Signature"]
		if sent != on || on && !strings.HasPrefix(h.Get("X-Webhook-Signature"), "t="+h.Get("X-WA-MCP-Timestamp")+",v1=") {
			t.Fatalf("stripe_signature=%v: %q", on, h.Get("X-Webhook-Signature"))
		}
	}
}
