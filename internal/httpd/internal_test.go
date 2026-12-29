package httpd

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"wa-mcp/internal/auth"
	"wa-mcp/internal/signedurl"
)

func TestInternalListenerRoutesAndAuth(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.pub.RequireProxy, e.pub.AllowedHosts = true, []string{"public.example.com"}
	tok, k, _ := e.keys.Create(ctx, "companion", []string{"read", "media"}, 0)
	in := httptest.NewServer(e.pub.Internal(nil, auth.NewFailLimiter(10)).Handler())
	defer in.Close()
	do := func(base, method, path, host string, hdr map[string]string) int {
		t.Helper()
		req, _ := http.NewRequest(method, base+path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if host != "" {
			req.Host = host
		}
		for a, b := range hdr {
			req.Header.Set(a, b)
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		return r.StatusCode
	}
	bearer := map[string]string{"Authorization": "Bearer " + tok}
	// without a proxy header: refused on the public listener, served on the internal one, always with the key
	pub := httptest.NewServer(e.pub.Handler())
	defer pub.Close()
	if c := do(pub.URL, "POST", "/mcp", "", bearer); c != 404 {
		t.Fatalf("the public rules must not change: %d", c)
	}
	if c := do(in.URL, "POST", "/mcp", "", bearer); c != 200 {
		t.Fatalf("internal /mcp: %d", c)
	}
	if c := do(in.URL, "POST", "/mcp", "", nil); c != 401 {
		t.Fatalf("internal /mcp without a key: %d", c)
	}
	if c := do(in.URL, "POST", "/mcp", "", map[string]string{"Authorization": "Bearer " + tok, "Origin": "http://x.example"}); c != 403 {
		t.Fatalf("browser Origin: %d", c)
	}
	// nothing else: neither upload nor admin routes
	for _, p := range []string{"/", "/u/up_1?t=x", "/status", "/pair", "/healthz", "/pair/qr.png", "/metrics"} {
		for _, m := range []string{"GET", "PUT", "POST"} {
			if c := do(in.URL, m, p, "", bearer); c != 404 {
				t.Errorf("%s %s: %d", m, p, c)
			}
		}
	}
	// signed media works with the same token on this listener
	content := []byte(strings.Repeat("0123456789", 10))
	sha := writeCAS(t, e.pub.MediaDir, content)
	mt, _, _ := e.signer.Sign(signedurl.Claims{Kind: "m", KeyID: k.KeyID, Ref: sha}, time.Minute)
	r, err := http.Get(in.URL + "/m/" + mt)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if r.StatusCode != 200 || string(b) != string(content) {
		t.Fatalf("signed media: %d", r.StatusCode)
	}
	if c := do(in.URL, "GET", "/m/garbage", "", bearer); c != 403 {
		t.Fatalf("invalid media token: %d", c)
	}
	// revocation applies here too
	_ = e.keys.Revoke(ctx, k.KeyID, "test")
	if c := do(in.URL, "POST", "/mcp", "", bearer); c != 401 {
		t.Fatalf("revoked key: %d", c)
	}
}

func TestInternalListenerAllowedHosts(t *testing.T) {
	e := setup(t)
	h := e.pub.Internal([]string{"wa-mcp-internal"}, auth.NewFailLimiter(10)).Handler()
	for host, want := range map[string]int{"wa-mcp-internal:8082": 401, "WA-MCP-INTERNAL": 401, "public.example.com": 404, "127.0.0.1:8082": 404} {
		req := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{}`))
		req.Host = host
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want {
			t.Errorf("Host %s: %d, expected %d", host, w.Code, want)
		}
	}
}

// Proxy headers are not trusted: a peer cannot rotate a forged IP to escape the lockout, and its lockout does not
// affect the public listener.
func TestInternalListenerIgnoresProxyHeader(t *testing.T) {
	e := setup(t)
	h := e.pub.Internal(nil, auth.NewFailLimiter(10)).Handler()
	code := 0
	for i := 0; i < 12; i++ {
		req := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{}`))
		req.Header.Set("CF-Connecting-IP", "203.0.113."+itoa(int64(i)))
		req.Header.Set("Authorization", "Bearer garbage")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		code = w.Code
	}
	if code != 429 {
		t.Fatalf("expected lockout, %d", code)
	}
	if e.pub.Fails.Blocked("192.0.2.1") { // RemoteAddr of httptest.NewRequest
		t.Fatal("internal lockout leaked to the public listener")
	}
}
