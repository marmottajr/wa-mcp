package tts

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testKey = "chave-de-teste-0123456789abcdef0123456789"

func keyFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "tts_token")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func serve(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return &Client{URL: ts.URL + "/v1/tts", TokenFile: keyFile(t, testKey+"\n"), Timeout: 5 * time.Second}
}

func TestCheck(t *testing.T) {
	good := keyFile(t, testKey)
	const u = "http://127.0.0.1:1/v1/tts"
	for name, c := range map[string]struct {
		c    *Client
		rule string
	}{
		"nil":               {nil, "url_missing"},
		"sem url":           {&Client{TokenFile: good}, "url_missing"},
		"url sem esquema":   {&Client{URL: "127.0.0.1/v1/tts", TokenFile: good}, "url_invalid"},
		"url não http":      {&Client{URL: "file:///etc/passwd", TokenFile: good}, "url_invalid"},
		"sem ficheiro":      {&Client{URL: u}, "token_file_missing"},
		"ficheiro ausente":  {&Client{URL: u, TokenFile: good + ".x"}, "token_file_unreadable"},
		"diretório":         {&Client{URL: u, TokenFile: filepath.Dir(good)}, "token_file_unreadable"},
		"ficheiro vazio":    {&Client{URL: u, TokenFile: keyFile(t, " \n")}, "token_invalid"},
		"chave em 2 linhas": {&Client{URL: u, TokenFile: keyFile(t, "a\nb")}, "token_invalid"},
		"ficheiro enorme":   {&Client{URL: u, TokenFile: keyFile(t, strings.Repeat("a", 5000))}, "token_invalid"},
	} {
		if e := c.c.Check(); e == nil || e.Code != "tts_not_configured" || e.Rule != c.rule {
			t.Errorf("%s: %+v", name, e)
		}
	}
	if e := (&Client{URL: u, TokenFile: good}).Check(); e != nil {
		t.Errorf("configurado: %v", e)
	}
}

func TestSpeakStatusCodes(t *testing.T) {
	for status, want := range map[int]Err{
		302: {Code: "tts_error", Rule: "http_status"},
		400: {Code: "invalid_argument", Rule: "tts_text_rejected"},
		401: {Code: "tts_error", Rule: "auth"},
		413: {Code: "tts_text_too_long", Rule: "text_or_audio_limit"},
		500: {Code: "tts_error", Rule: "http_status"},
		502: {Code: "tts_unavailable", Rule: "http_status"},
		503: {Code: "tts_unavailable", Rule: "busy", RetryAfter: busyRetryS},
	} {
		calls := 0
		c := serve(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.Header().Set("Location", "/outro") // o redirecionamento não pode ser seguido
			w.WriteHeader(status)
			io.WriteString(w, `{"error":"segredo no corpo"}`)
		})
		want.Status = status
		_, e := c.Speak(context.Background(), "olá")
		if e == nil || *e != want || calls != 1 {
			t.Errorf("%d: %+v (%d pedidos)", status, e, calls)
		}
		if e != nil && strings.Contains(e.Error(), "segredo") {
			t.Errorf("%d: corpo no erro", status)
		}
	}
}

func TestSpeakBadResponses(t *testing.T) {
	for name, c := range map[string]struct {
		h          http.HandlerFunc
		code, rule string
	}{
		"não é ogg": {func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "<html>") }, "tts_error", "invalid_audio"},
		"vazio":     {func(w http.ResponseWriter, r *http.Request) {}, "tts_error", "invalid_audio"},
		"truncado": {func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "100")
			io.WriteString(w, "OggS")
		}, "tts_unavailable", "connection"},
		"grande demais": {func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "OggS"+strings.Repeat("x", maxAudioBytes))
		}, "tts_text_too_long", "audio_too_large"},
	} {
		if a, e := serve(t, c.h).Speak(context.Background(), "olá"); a != nil || e == nil || e.Code != c.code || e.Rule != c.rule {
			t.Errorf("%s: %+v", name, e)
		}
	}
}

func TestSpeakTimeoutAndCancel(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	})
	c.Timeout = 50 * time.Millisecond
	if _, e := c.Speak(context.Background(), "olá"); e == nil || e.Code != "tts_unavailable" || e.Rule != "timeout" {
		t.Fatalf("timeout: %+v", e)
	}
	c.Timeout = 5 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	if _, e := c.Speak(ctx, "olá"); e == nil || e.Code != "tts_unavailable" || e.Rule != "cancelled" {
		t.Fatalf("cancelado: %+v", e)
	}
}

// Cabeçalhos ausentes ou absurdos não estragam a resposta (NaN/Inf não são JSON).
func TestSpeakOptionalHeaders(t *testing.T) {
	for _, v := range []string{"", "NaN", "+Inf", "-1", "x"} {
		c := serve(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Generation-Seconds", v)
			w.Header().Set("X-Model-Was-Cold", v)
			io.WriteString(w, "OggS")
		})
		a, e := c.Speak(context.Background(), "olá")
		if e != nil || a.GenerationS != nil || a.Cold != nil {
			t.Errorf("%q: %+v %v", v, a, e)
		}
	}
}
