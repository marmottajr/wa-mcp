package httpd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"wa-mcp/internal/send"
	"wa-mcp/internal/tts"
)

const (
	ttsKey   = "chave-tts-de-teste-0123456789abcdef"
	ttsText  = "Oi! Já está tudo pronto & <confirmado>."
	knownDM  = "1555999990010@s.whatsapp.net"
	deniedDM = "1555888880000@s.whatsapp.net"
)

// fakeTTS — serviço tts-gpu falso: regista os pedidos e devolve sempre um Ogg.
type fakeTTS struct {
	mu     sync.Mutex
	status int // 0 = 200
	audio  []byte
	auth   []string
	bodies []map[string]string
	hook   func() // corre antes de responder
}

func (f *fakeTTS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var b map[string]string
	_ = json.NewDecoder(r.Body).Decode(&b)
	f.mu.Lock()
	f.auth, f.bodies = append(f.auth, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization")), append(f.bodies, b)
	status, audio, hook := f.status, f.audio, f.hook
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	if status != 0 {
		w.WriteHeader(status)
		io.WriteString(w, `{"error":"x"}`)
		return
	}
	w.Header().Set("Content-Type", "audio/ogg")
	w.Header().Set("X-Audio-Duration-Seconds", "2.0")
	w.Header().Set("X-Generation-Seconds", "31.5")
	w.Header().Set("X-Model-Was-Cold", "true")
	w.Write(audio)
}
func (f *fakeTTS) set(status int)   { f.mu.Lock(); f.status = status; f.mu.Unlock() }
func (f *fakeTTS) onCall(fn func()) { f.mu.Lock(); f.hook = fn; f.mu.Unlock() }
func (f *fakeTTS) calls() int       { f.mu.Lock(); defer f.mu.Unlock(); return len(f.bodies) }

// fakeFFmpeg: scripts que imitam ffmpeg/ffprobe para os testes correrem sem eles (nota de voz de 2 s).
func fakeFFmpeg(t *testing.T) *send.Converter {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	return &send.Converter{
		FFmpeg: write("ffmpeg", "for a; do last=$a; done\nif [ \"$last\" = out.ogg ]; then cp in.bin out.ogg; else head -c 32000 /dev/zero; fi\n"),
		FFprobe: write("ffprobe", `echo '{"streams":[{"codec_type":"audio","codec_name":"opus","channels":1,"sample_rate":"48000"}],"format":{"format_name":"ogg","duration":"2.0"}}'
`)}
}

func setupTTS(t *testing.T) (*env, *fakeWA, *fakeTTS, *mcp.ClientSession) {
	e, fw := setupSend(t)
	f := &fakeTTS{audio: []byte("OggS-áudio-falso")}
	ts := httptest.NewServer(f)
	t.Cleanup(ts.Close)
	tf := filepath.Join(t.TempDir(), "tts_token")
	if err := os.WriteFile(tf, []byte(ttsKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.deps.Send.TTS = &tts.Client{URL: ts.URL + "/v1/tts", TokenFile: tf}
	e.deps.Send.Conv = fakeFFmpeg(t)
	tok, _, _ := e.keys.Create(context.Background(), "agent", []string{"read media send admin_read"}, 0)
	s, err := connect(t, e, tok)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return e, fw, f, s
}

func expectTTS(t *testing.T, s *mcp.ClientSession, args map[string]any, want string) map[string]any {
	t.Helper()
	out, code := call(t, s, "send_voice_note_tts", args)
	if code != want {
		t.Fatalf("esperado %q, veio %q (%v)", want, code, out)
	}
	return out
}

func auditRows(t *testing.T, e *env, outcome string) (n int) {
	t.Helper()
	if err := e.pub.DB.QueryRow(`SELECT COUNT(*) FROM send_audit WHERE tool='send_voice_note_tts' AND outcome=?`, outcome).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestVoiceTTSSuccess(t *testing.T) {
	e, fw, f, s := setupTTS(t)
	var logs bytes.Buffer
	e.deps.Log = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	args := map[string]any{"to": knownDM, "texto": ttsText, "client_request_id": "v1", "quoted": map[string]any{"ref": "m_1"}}
	out := expectTTS(t, s, args, "")
	if out["status"] != "sent" || out["duration_s"] != float64(2) || out["tts_generation_s"] != 31.5 || out["tts_cold"] != true || out["media"] == nil {
		t.Fatalf("resposta: %v", out)
	}
	if f.calls() != 1 || f.auth[0] != "POST /v1/tts Bearer "+ttsKey || f.bodies[0]["texto"] != ttsText || f.bodies[0]["formato"] != "ogg" {
		t.Fatalf("pedido ao TTS: %v %v", f.auth, f.bodies)
	}
	m := fw.last()
	if fw.count() != 1 || m.Kind != "ptt" || m.ChatJID != knownDM || m.Media == nil || m.Media.Mime != "audio/ogg; codecs=opus" ||
		m.Media.Seconds != 2 || len(m.Media.Waveform) != 64 || m.Quote == nil || m.Quote.MessageID != "A1" {
		t.Fatalf("mensagem: %+v", m)
	}

	// idempotência: o mesmo pedido não gera nem envia outra vez, mesmo que o TTS desse outro áudio
	f.mu.Lock()
	f.audio = []byte("OggS-outro-áudio")
	f.mu.Unlock()
	d := expectTTS(t, s, args, "")
	if d["duplicate"] != true || d["message_id"] != out["message_id"] || f.calls() != 1 || fw.count() != 1 {
		t.Fatalf("duplicado: %v (%d gerações)", d, f.calls())
	}
	// mesmo ID com outro texto
	args["texto"] = "outro"
	expectTTS(t, s, args, "duplicate_request")
	if f.calls() != 1 || fw.count() != 1 {
		t.Fatal("duplicate_request gerou ou enviou")
	}

	// nem o texto nem a chave ficam em logs, auditoria ou tool_calls
	var db string
	if err := e.pub.DB.QueryRow(`SELECT (SELECT group_concat(COALESCE(content_preview,'')||COALESCE(block_reason,'')) FROM send_audit) || (SELECT group_concat(args_redacted) FROM tool_calls)`).Scan(&db); err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"tudo pronto", ttsKey, "falso"} {
		if strings.Contains(db, secret) || strings.Contains(logs.String(), secret) {
			t.Fatalf("%q registado", secret)
		}
	}
}

func TestVoiceTTSDryRun(t *testing.T) {
	e, fw, f, s := setupTTS(t)
	out := expectTTS(t, s, map[string]any{"to": knownDM, "texto": ttsText, "dry_run": true}, "")
	if out["status"] != "would_send" || out["dry_run"] != true || out["duration_s"] != nil {
		t.Fatalf("dry_run: %v", out)
	}
	expectTTS(t, s, map[string]any{"to": deniedDM, "texto": ttsText, "dry_run": true}, "chat_denied")
	if f.calls() != 0 || fw.count() != 0 || auditRows(t, e, "blocked") != 0 {
		t.Fatal("dry_run gerou áudio, enviou ou auditou")
	}
}

func TestVoiceTTSArguments(t *testing.T) {
	_, fw, f, s := setupTTS(t)
	for _, txt := range []string{"", " \n ", strings.Repeat("á", 4097)} {
		expectTTS(t, s, map[string]any{"to": knownDM, "texto": txt}, "invalid_argument")
	}
	expectTTS(t, s, map[string]any{"to": knownDM, "texto": "x", "client_request_id": strings.Repeat("c", 65)}, "invalid_argument")
	expectTTS(t, s, map[string]any{"to": knownDM, "texto": "x", "quoted": map[string]any{"ref": "m_999"}}, "not_found")
	// source não existe nesta ferramenta
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: "send_voice_note_tts",
		Arguments: map[string]any{"to": knownDM, "texto": "x", "source": map[string]any{"base64": "AA=="}}})
	if err == nil && !res.IsError {
		t.Fatal("source aceite")
	}
	if f.calls() != 0 || fw.count() != 0 {
		t.Fatal("argumentos inválidos chegaram ao TTS")
	}
	// 4096 caracteres (não bytes) passam
	expectTTS(t, s, map[string]any{"to": knownDM, "texto": strings.Repeat("á", 4096)}, "")
}

func TestVoiceTTSServiceErrors(t *testing.T) {
	e, fw, f, s := setupTTS(t)
	args := map[string]any{"to": knownDM, "texto": ttsText, "client_request_id": "err"}
	for status, want := range map[int]string{400: "invalid_argument", 401: "tts_error", 413: "tts_text_too_long", 500: "tts_error", 503: "tts_unavailable"} {
		f.set(status)
		out := expectTTS(t, s, args, want)
		if det, _ := out["details"].(map[string]any); det["http_status"] != float64(status) {
			t.Fatalf("%d: %v", status, out)
		}
		if status == 503 && out["retry_after_s"] == nil {
			t.Fatalf("503 sem retry_after_s: %v", out)
		}
	}
	good := e.deps.Send.TTS.URL
	dead := httptest.NewServer(http.NotFoundHandler())
	e.deps.Send.TTS.URL = dead.URL
	dead.Close()
	expectTTS(t, s, args, "tts_unavailable")
	if fw.count() != 0 || auditRows(t, e, "failed") != 0 {
		t.Fatal("erro do TTS enviou ou contou como falha de envio")
	}
	// a falha não gasta o client_request_id: a repetição envia
	e.deps.Send.TTS.URL = good
	f.set(0)
	if out := expectTTS(t, s, args, ""); out["duplicate"] != false || fw.count() != 1 {
		t.Fatalf("repetição: %v", out)
	}
}

func TestVoiceTTSNotConfigured(t *testing.T) {
	e, fw, f, s := setupTTS(t)
	args := map[string]any{"to": knownDM, "texto": ttsText}
	cfg := e.deps.Send.TTS
	for _, c := range []*tts.Client{nil, {}, {URL: cfg.URL}, {TokenFile: cfg.TokenFile}, {URL: cfg.URL, TokenFile: cfg.TokenFile + ".x"}} {
		e.deps.Send.TTS = c
		if out := expectTTS(t, s, args, "tts_not_configured"); out["message"] == "Erro interno." {
			t.Fatalf("sem mensagem própria: %v", out)
		}
	}
	if f.calls() != 0 || fw.count() != 0 {
		t.Fatal("não configurado gerou ou enviou")
	}
}

// As mesmas recusas de send_voice_note_audio, sem gastar GPU e com o mesmo rasto na auditoria.
func TestVoiceTTSSameGuardsAsAudio(t *testing.T) {
	e, fw, f, s := setupTTS(t)
	ctx := context.Background()
	src := map[string]any{"base64": "T2dnUw==", "mime": "audio/ogg"}
	audited := func(tool string) (n int) {
		e.pub.DB.QueryRow(`SELECT COUNT(*) FROM send_audit WHERE tool=? AND outcome='blocked' AND content_kind='ptt'`, tool).Scan(&n)
		return n
	}
	blocked := 0
	both := func(to, want string) {
		t.Helper()
		if _, code := call(t, s, "send_voice_note_audio", map[string]any{"to": to, "source": src}); code != want {
			t.Fatalf("send_voice_note_audio para %s: %q, esperado %q", to, code, want)
		}
		expectTTS(t, s, map[string]any{"to": to, "texto": ttsText}, want)
		blocked++
		if a, b := audited("send_voice_note_audio"), audited("send_voice_note_tts"); a != blocked || b != blocked {
			t.Fatalf("auditoria: audio=%d tts=%d, esperado %d", a, b, blocked)
		}
	}
	both("Contacto Exemplo", "invalid_argument")
	both("status@broadcast", "recipient_not_allowed")
	both("123456789@newsletter", "recipient_not_allowed")
	both("120363000000000099@g.us", "not_found")
	both(deniedDM, "chat_denied")
	e.deps.Send.Svc.Cfg.Limits.NewPerDay = 0
	both("+15551234567", "new_recipient_blocked")
	e.deps.KS.Engage(ctx, "read_only", "teste", "teste")
	both(knownDM, "kill_switch_active")
	e.deps.KS.Off(ctx)
	e.deps.Send.Svc.Cfg.Enabled = false
	both(knownDM, "disabled")
	e.deps.Send.Svc.Cfg.Enabled = true
	if f.calls() != 0 || fw.count() != 0 {
		t.Fatalf("bloqueados: %d gerações, %d envios", f.calls(), fw.count())
	}

	// voice_per_hour é partilhado pelas duas ferramentas
	e.deps.Send.Svc.Cfg.Limits.VoicePerHour = 2
	if _, code := call(t, s, "send_voice_note_audio", map[string]any{"to": knownDM, "source": src}); code != "" {
		t.Fatal(code)
	}
	expectTTS(t, s, map[string]any{"to": knownDM, "texto": ttsText}, "")
	both(knownDM, "rate_limited")
	if out := expectTTS(t, s, map[string]any{"to": knownDM, "texto": ttsText}, "rate_limited"); out["details"].(map[string]any)["rule"] != "voice_per_hour" {
		t.Fatalf("regra: %v", out)
	}
	if f.calls() != 1 || fw.count() != 2 {
		t.Fatalf("%d gerações, %d envios", f.calls(), fw.count())
	}

	// escopo
	rtok, _, _ := e.keys.Create(ctx, "ro", []string{"read"}, 0)
	rs, _ := connect(t, e, rtok)
	defer rs.Close()
	expectTTS(t, rs, map[string]any{"to": knownDM, "texto": "x"}, "forbidden")
}

// A geração demora: o que mudar entretanto tem de valer no envio.
func TestVoiceTTSRechecksAfterGeneration(t *testing.T) {
	e, fw, f, s := setupTTS(t)
	ctx := context.Background()
	f.onCall(func() { e.deps.KS.Engage(ctx, "read_only", "teste", "teste") })
	expectTTS(t, s, map[string]any{"to": knownDM, "texto": ttsText}, "kill_switch_active")
	if f.calls() != 1 || fw.count() != 0 {
		t.Fatal("kill switch ligado durante a geração não travou o envio")
	}
	e.deps.KS.Off(ctx)
	f.onCall(nil)

	// duas chamadas simultâneas com o mesmo client_request_id: uma só mensagem
	gate := make(chan struct{})
	var once sync.Once
	n := f.calls()
	f.onCall(func() {
		if f.calls() == n+2 {
			once.Do(func() { close(gate) })
		}
		<-gate
	})
	args := map[string]any{"to": knownDM, "texto": ttsText, "client_request_id": "par"}
	outs := make(chan *mcp.CallToolResult, 2)
	for i := 0; i < 2; i++ {
		go func() {
			r, _ := s.CallTool(ctx, &mcp.CallToolParams{Name: "send_voice_note_tts", Arguments: args})
			outs <- r
		}()
	}
	dups := 0
	for i := 0; i < 2; i++ {
		r := <-outs
		if r == nil || r.IsError {
			t.Fatalf("simultâneas: %+v", r)
		}
		if m := r.StructuredContent.(map[string]any); m["duplicate"] == true {
			dups++
			if m["duration_s"] != nil || m["media"] != nil {
				t.Fatalf("duplicado descreve um áudio que não foi enviado: %v", m)
			}
		}
	}
	if dups != 1 || fw.count() != 1 {
		t.Fatalf("%d duplicados, %d envios", dups, fw.count())
	}
}

// Com ffmpeg real, o Ogg do TTS passa pela conversão verdadeira.
func TestVoiceTTSRealFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("sem ffmpeg")
	}
	e, fw, f, s := setupTTS(t)
	e.deps.Send.Conv = &send.Converter{}
	ogg, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "sine=frequency=330:duration=3", "-ac", "1", "-ar", "48000",
		"-c:a", "libopus", "-b:a", "40k", "-f", "ogg", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	f.audio = ogg
	out := expectTTS(t, s, map[string]any{"to": ownPN, "texto": ttsText}, "")
	if m := fw.last(); out["duration_s"] != float64(3) || m.Kind != "ptt" || m.Media.Seconds != 3 || !bytes.HasPrefix(m.Media.Data, []byte("OggS")) {
		t.Fatalf("%v %+v", out, m.Kind)
	}
	f.mu.Lock()
	f.audio = []byte("OggS mas corrompido")
	f.mu.Unlock()
	expectTTS(t, s, map[string]any{"to": ownPN, "texto": ttsText}, "tts_error")
}
