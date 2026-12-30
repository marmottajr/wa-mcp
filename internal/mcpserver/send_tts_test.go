package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"wa-mcp/internal/allowlist"
	"wa-mcp/internal/tts"
)

const (
	ttsKey  = "example-tts-key-0123456789abcdef0123"
	ttsText = "Olá, segredo falado."
)

// fakeTTS answers with different bytes on every call, like the real service may.
type fakeTTS struct {
	mu     sync.Mutex
	auth   []string
	bodies []map[string]string
	status int
	ctype  string
	delay  time.Duration
}

func (f *fakeTTS) calls() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.bodies) }

func (f *fakeTTS) set(status int, ctype string, delay time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status, f.ctype, f.delay = status, ctype, delay
}

func (f *fakeTTS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var b map[string]string
	_ = json.NewDecoder(r.Body).Decode(&b)
	f.mu.Lock()
	f.auth = append(f.auth, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
	f.bodies = append(f.bodies, b)
	n, status, ctype, delay := len(f.bodies), f.status, f.ctype, f.delay
	f.mu.Unlock()
	if delay > 0 {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(delay):
		}
	}
	if status != 0 {
		w.Header().Set("Location", "/v1/tts")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"error":"echo: `+b["texto"]+`"}`)
		return
	}
	if ctype == "" {
		ctype = "audio/ogg"
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("X-Generation-Seconds", "31.5")
	w.Header().Set("X-Model-Was-Cold", "true")
	_, _ = w.Write([]byte("OggS-generated-" + strings.Repeat("x", n)))
}

// withTTS points the environment at a fake service.
func withTTS(e *alEnv) *fakeTTS {
	e.t.Helper()
	f := &fakeTTS{}
	srv := httptest.NewServer(f)
	e.t.Cleanup(srv.Close)
	key := filepath.Join(e.t.TempDir(), "tts_key")
	if err := os.WriteFile(key, []byte(ttsKey+"\n"), 0o600); err != nil {
		e.t.Fatal(err)
	}
	e.d.Send.TTS = &tts.Client{URL: srv.URL + "/v1/tts", TokenFile: key, Timeout: 5 * time.Second}
	return f
}

func ttsArgs(kv ...any) map[string]any {
	m := map[string]any{"to": alFriend, "texto": ttsText}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i].(string)] = kv[i+1]
	}
	return m
}

func TestVoiceTTSSends(t *testing.T) {
	e := newAlEnv(t, false)
	f := withTTS(e)
	var logs bytes.Buffer
	e.d.Log = slog.New(slog.NewTextHandler(&logs, nil))
	out := e.ok("send_voice_note_tts", ttsArgs("quoted", map[string]any{"ref": "m_1"}))
	if f.auth[0] != "POST /v1/tts Bearer "+ttsKey || f.bodies[0]["texto"] != ttsText || f.bodies[0]["formato"] != "ogg" {
		t.Fatalf("request: %q %v", f.auth[0], f.bodies[0])
	}
	m := e.fw.lastMsg()
	if m.Kind != "ptt" || m.ChatJID != alFriend || string(m.Media.Data) != "OggS-generated-x" || m.Media.Mime != "audio/ogg; codecs=opus" || len(m.Media.Waveform) != 64 || m.Quote == nil || m.Quote.MessageID != "IN1" {
		t.Fatalf("sent: %+v %+v", m, m.Media)
	}
	if out["status"] != "sent" || out["duration_s"] != 2.0 || out["tts_generation_s"] != 31.5 || out["tts_cold"] != true || out["media"] == nil {
		t.Fatalf("result: %v", out)
	}
	if e.str(`SELECT tool||'|'||content_kind||'|'||content_preview FROM send_audit WHERE outcome='sent'`) != "send_voice_note_tts|ptt|[nota de voz 2s]" {
		t.Fatal("audit")
	}
	f.set(500, "", 0)
	e.fails("tts_error", "send_voice_note_tts", ttsArgs())
	// neither the text nor the key is recorded
	rec := logs.String() + e.str(`SELECT group_concat(args_redacted) FROM tool_calls`) + e.str(`SELECT group_concat(content_preview) FROM send_audit`)
	if strings.Contains(rec, "segredo") || strings.Contains(rec, ttsKey) || !strings.Contains(logs.String(), "tts_error") {
		t.Fatalf("recorded: %s", rec)
	}
}

func TestVoiceTTSDryRun(t *testing.T) {
	e := newAlEnv(t, false)
	f := withTTS(e)
	if out := e.ok("send_voice_note_tts", ttsArgs("dry_run", true)); out["status"] != "would_send" || out["dry_run"] != true {
		t.Fatalf("dry run: %v", out)
	}
	e.fails("invalid_argument", "send_voice_note_tts", ttsArgs("dry_run", true, "to", "Example Friend"))
	if f.calls() != 0 || e.fw.count() != 0 || e.str(`SELECT COUNT(*) FROM send_audit`) != "0" {
		t.Fatal("a dry run had an effect")
	}
}

func TestVoiceTTSInvalidArguments(t *testing.T) {
	e := newAlEnv(t, false)
	f := withTTS(e)
	for _, a := range []map[string]any{
		ttsArgs("texto", ""), ttsArgs("texto", " \n\t"), ttsArgs("texto", strings.Repeat("é", 4097)), ttsArgs("client_request_id", strings.Repeat("a", 65)),
	} {
		e.fails("invalid_argument", "send_voice_note_tts", a)
	}
	if _, code := e.call("send_voice_note_tts", ttsArgs("source", map[string]any{"url": "https://example.com/a.ogg"})); !strings.HasPrefix(code, "sdk_error") {
		t.Fatalf("source accepted: %q", code)
	}
	if f.calls() != 0 || e.fw.count() != 0 {
		t.Fatal("invalid arguments had an effect")
	}
	e.ok("send_voice_note_tts", ttsArgs("texto", strings.Repeat("é", 4096)))
}

func TestVoiceTTSServiceErrors(t *testing.T) {
	e := newAlEnv(t, false)
	f := withTTS(e)
	for _, c := range []struct {
		status int
		ctype  string
		delay  time.Duration
		want   string
		rule   any
	}{
		{status: 400, want: "invalid_argument", rule: "tts_rejected_text"},
		{status: 401, want: "tts_error", rule: "tts_auth"},
		{status: 413, want: "tts_text_too_long"},
		{status: 500, want: "tts_error"},
		{status: 307, want: "tts_error"}, // never follows a redirect
		{status: 503, want: "tts_unavailable", rule: "queue_full"},
		{ctype: "application/json", want: "tts_error", rule: "invalid_audio"},
		{delay: 30 * time.Second, want: "tts_unavailable", rule: "timeout"},
	} {
		f.set(c.status, c.ctype, c.delay)
		if e.d.Send.TTS.Timeout = 5 * time.Second; c.delay > 0 {
			e.d.Send.TTS.Timeout = 100 * time.Millisecond
		}
		n := f.calls()
		m, code := e.call("send_voice_note_tts", ttsArgs())
		det, _ := m["details"].(map[string]any)
		if code != c.want || det["rule"] != c.rule || f.calls() != n+1 {
			t.Errorf("%+v: got %q %v, %d calls", c, code, m, f.calls()-n)
		}
		if b, _ := json.Marshal(m); strings.Contains(string(b), "segredo") {
			t.Errorf("the service's error body leaked: %s", b)
		}
	}
	// audio that cannot be converted
	f.set(0, "", 0)
	ffmpeg := e.d.Send.Conv.FFmpeg
	e.d.Send.Conv.FFmpeg = "/bin/false"
	e.fails("tts_error", "send_voice_note_tts", ttsArgs())
	e.d.Send.Conv.FFmpeg = ffmpeg
	// service down
	down := httptest.NewServer(f)
	e.d.Send.TTS.URL = down.URL
	down.Close()
	e.fails("tts_unavailable", "send_voice_note_tts", ttsArgs())
	if e.fw.count() != 0 || e.str(`SELECT COUNT(*) FROM outbox`) != "0" {
		t.Fatalf("sent something: %v", e.fw.effects)
	}
}

func TestVoiceTTSNotConfigured(t *testing.T) {
	e := newAlEnv(t, false)
	f := withTTS(e)
	good := *e.d.Send.TTS
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]*tts.Client{
		"nil": nil, "no url": {TokenFile: good.TokenFile}, "bad url": {URL: "not a url", TokenFile: good.TokenFile},
		"no file": {URL: good.URL}, "missing file": {URL: good.URL, TokenFile: empty + "-missing"}, "empty file": {URL: good.URL, TokenFile: empty},
	} {
		e.d.Send.TTS = c
		if _, code := e.call("send_voice_note_tts", ttsArgs()); code != "tts_not_configured" {
			t.Errorf("%s: %q", name, code)
		}
	}
	if f.calls() != 0 || e.fw.count() != 0 {
		t.Fatal("not configured but had an effect")
	}
	e.ok("send_voice_note_audio", guardArgs()["send_voice_note_audio"]) // the other tools do not depend on it
}

func TestVoiceTTSIdempotent(t *testing.T) {
	e := newAlEnv(t, true)
	f := withTTS(e)
	e.allow(allowlist.Auto, alFriend)
	a := ttsArgs("client_request_id", "tts-1")
	first := e.ok("send_voice_note_tts", a)
	again := e.ok("send_voice_note_tts", a)
	if again["duplicate"] != true || again["message_id"] != first["message_id"] || f.calls() != 1 || e.fw.count() != 1 {
		t.Fatalf("repeat: %v (%d generated, %d sent)", again, f.calls(), e.fw.count())
	}
	e.fails("duplicate_request", "send_voice_note_tts", ttsArgs("client_request_id", "tts-1", "texto", "outro texto"))
	// same request twice at once: both may generate (different bytes), one is sent
	f.set(0, "", 200*time.Millisecond)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, code := e.call("send_voice_note_tts", ttsArgs("client_request_id", "tts-2")); code != "" {
				t.Errorf("concurrent: %s", code)
			}
		}()
	}
	wg.Wait()
	if e.fw.count() != 2 {
		t.Fatalf("concurrent repeats sent %d", e.fw.count()-1)
	}
	// level read: the repeat returns the same approval without generating again
	f.set(0, "", 0)
	if _, err := allowlist.Set(context.Background(), e.d.DB, alFriend, allowlist.Read, nil); err != nil {
		t.Fatal(err)
	}
	b, n := ttsArgs("client_request_id", "tts-3"), f.calls()
	id := e.staged("send_voice_note_tts", b)
	if e.staged("send_voice_note_tts", b) != id || f.calls() != n+1 {
		t.Fatal("a repeated request created or generated another approval")
	}
	// what was generated for the approval is what is sent
	e.ok("confirm_pending_action", map[string]any{"approval_id": id})
	if m := e.fw.lastMsg(); m.Kind != "ptt" || string(m.Media.Data) != "OggS-generated-"+strings.Repeat("x", n+1) {
		t.Fatalf("confirmed: %+v", m.Media)
	}
}

// The same guards as send_voice_note_audio, with the same codes and audit, and no audio generated for a blocked send.
func TestVoiceTTSGuardsMatchAudioTool(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name, to, want string
		allowlist      bool
		setup          func(e *alEnv)
	}{
		{name: "name", to: "Example Friend", want: "invalid_argument"},
		{name: "broadcast", to: "status@broadcast", want: "recipient_not_allowed"},
		{name: "unknown group", to: "120363000000000077@g.us", want: "not_found"},
		{name: "denied", to: alFriend, want: "chat_denied", setup: func(e *alEnv) { _, _ = e.d.DB.Exec(`UPDATE chats SET mcp_denied=1 WHERE id=1`) }},
		{name: "kill switch", to: alFriend, want: "kill_switch_active", setup: func(e *alEnv) { _, _ = e.d.KS.Engage(ctx, "read_only", "test", "cli") }},
		{name: "send disabled", to: alFriend, want: "disabled", setup: func(e *alEnv) { e.d.Send.Svc.Cfg.Enabled = false }},
		{name: "new recipient quota", to: alNew, want: "new_recipient_blocked", setup: func(e *alEnv) { e.d.Send.Svc.Cfg.Limits.NewPerDay = 0 }},
		{name: "allowlist", to: alFriend, want: "chat_not_authorized", allowlist: true},
		// the hourly voice limit is shared: one note from the other tool uses it up
		{name: "voice per hour", to: alFriend, want: "rate_limited", setup: func(e *alEnv) {
			e.d.Send.Svc.Cfg.Limits.VoicePerHour = 1
			e.ok("send_voice_note_audio", guardArgs()["send_voice_note_audio"])
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var audits []string
			for _, tool := range []string{"send_voice_note_audio", "send_voice_note_tts"} {
				e := newAlEnv(t, c.allowlist)
				f := withTTS(e)
				if c.setup != nil {
					c.setup(e)
				}
				before := e.fw.count()
				a := guardArgs()[tool]
				a["to"] = c.to
				e.fails(c.want, tool, a)
				if f.calls() != 0 || e.fw.count() != before {
					t.Fatalf("%s: %d generated, %d sent", tool, f.calls(), e.fw.count()-before)
				}
				audits = append(audits, e.str(`SELECT group_concat(to_jid||recipient_kind||content_kind||block_reason) FROM send_audit WHERE outcome='blocked'`))
			}
			if audits[0] != audits[1] || !strings.Contains(audits[0], c.want) {
				t.Fatalf("audit differs: %q", audits)
			}
		})
	}
}

// What changes while the audio is being generated is caught before sending.
func TestVoiceTTSChecksGuardsAgainAfterGenerating(t *testing.T) {
	e := newAlEnv(t, false)
	f := withTTS(e)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = e.d.KS.Engage(context.Background(), "read_only", "test", "cli")
		f.ServeHTTP(w, r)
	}))
	defer srv.Close()
	e.d.Send.TTS.URL = srv.URL
	e.fails("kill_switch_active", "send_voice_note_tts", ttsArgs())
	if f.calls() != 1 || e.fw.count() != 0 {
		t.Fatal("sent with the kill switch on")
	}
}
