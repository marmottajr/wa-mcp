package httpd

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	"image/jpeg"
	"mime/multipart"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"wa-mcp/internal/mcpserver"
	"wa-mcp/internal/send"
	"wa-mcp/internal/wa"
)

const ownPN = "1555000000001@s.whatsapp.net"

type fakeWA struct {
	mu         sync.Mutex
	sent       []wa.OutMessage
	reads      int
	n          int
	groupCalls []string // gestão de grupos (group_tools_test.go)
	notOnWA    string   // E.164 que não está no WhatsApp
}

func (f *fakeWA) NewMessageID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	return fmt.Sprintf("3EB0F%07d", f.n)
}
func (f *fakeWA) Send(ctx context.Context, m wa.OutMessage) (wa.SentMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, m)
	return wa.SentMessage{ID: m.ID, TS: time.Now(), ChatJID: m.ChatJID}, nil
}
func (f *fakeWA) MarkRead(ctx context.Context, c, s string, ids []string, ts time.Time) error {
	f.mu.Lock()
	f.reads += len(ids)
	f.mu.Unlock()
	return nil
}
func (f *fakeWA) ResolvePhone(ctx context.Context, p string) (string, bool, error) {
	return p[1:] + "@s.whatsapp.net", p != f.notOnWA, nil
}
func (f *fakeWA) IsConnected() bool         { return true }
func (f *fakeWA) OwnJIDs() (string, string) { return ownPN, "" }
func (f *fakeWA) last() wa.OutMessage       { f.mu.Lock(); defer f.mu.Unlock(); return f.sent[len(f.sent)-1] }
func (f *fakeWA) count() int                { f.mu.Lock(); defer f.mu.Unlock(); return len(f.sent) }

func setupSend(t *testing.T) (*env, *fakeWA) {
	e := setup(t)
	seed(t, e)
	fw := &fakeWA{}
	svc := &send.Service{DB: e.pub.DB, KS: e.deps.KS, Client: fw, Cfg: send.Config{Enabled: true, Limits: send.DefaultLimits(), ExemptSelf: true, AllowMarkRead: true},
		Sleep: func(ctx context.Context, d time.Duration) error { return nil }}
	e.deps.Send = &mcpserver.SendDeps{Svc: svc, Conv: &send.Converter{}, Fetch: &send.Fetcher{MaxBytes: 25 << 20, Timeout: 5 * time.Second}, Signer: e.signer,
		PublicBaseURL: e.ts.URL, UploadsDir: e.pub.UploadsDir, MaxUpload: 64 << 20, InlineMaxUpload: 2 << 20, OwnJIDs: fw.OwnJIDs,
		CASPath: func(sha string) string { return CASPath(e.pub.MediaDir, sha) },
		Groups:  &send.GroupService{Svc: svc, Client: fw, Cfg: send.GroupConfig{Enabled: true, Limits: send.DefaultGroupLimits()}}}
	e.deps.SendEnabled = true
	e.pic = &fakePic{}
	e.deps.ProfilePic = newTestProfilePic(t, e.pic)
	e.pub.MCP = mcpserver.New(e.deps)
	return e, fw
}

func TestSendToolsStage4(t *testing.T) {
	e, fw := setupSend(t)
	ctx := context.Background()
	tok, _, _ := e.keys.Create(ctx, "agent", []string{"read media send admin_read"}, 0)
	s, err := connect(t, e, tok)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	expect := func(name string, args map[string]any, want string) map[string]any {
		t.Helper()
		out, code := call(t, s, name, args)
		if code != want {
			t.Fatalf("%s %v: esperado %q, veio %q (%v)", name, args, want, code, out)
		}
		return out
	}

	// texto: 4096 passa (self-chat, isento), 4097 → invalid_argument; nome → invalid_argument
	out := expect("send_text", map[string]any{"to": ownPN, "text": strings.Repeat("a", 4096), "client_request_id": "c1"}, "")
	if out["status"] != "sent" || out["limit_exempt"] != "self_chat" || out["message_id"] == "" {
		t.Fatalf("send_text: %v", out)
	}
	expect("send_text", map[string]any{"to": ownPN, "text": strings.Repeat("a", 4097)}, "invalid_argument")
	expect("send_text", map[string]any{"to": "Contacto Exemplo", "text": "olá"}, "invalid_argument")
	expect("send_text", map[string]any{"to": "status@broadcast", "text": "olá"}, "recipient_not_allowed")
	expect("send_text", map[string]any{"to": "1555888880000@s.whatsapp.net", "text": "olá"}, "chat_denied")
	// idempotência pela ferramenta
	// só dígitos, sem "+": recusado
	expect("send_text", map[string]any{"to": "15550001111", "text": "olá"}, "invalid_argument")
	// número fora do WhatsApp, em JID ou com "+": erro próprio, com o motivo, e nada é enviado
	fw.notOnWA = "+15550001111"
	sentBefore := fw.count()
	for _, to := range []string{"15550001111@s.whatsapp.net", "+15550001111"} {
		un := expect("send_text", map[string]any{"to": to, "text": "olá"}, "destinatario_indisponivel")
		if det, _ := un["details"].(map[string]any); det["rule"] != "not_on_whatsapp" || !strings.Contains(fmt.Sprint(un["message"]), "só com este destinatário") {
			t.Fatalf("destinatario_indisponivel: %v", un)
		}
	}
	if fw.count() != sentBefore {
		t.Fatal("nada devia ter sido enviado")
	}
	d := expect("send_text", map[string]any{"to": ownPN, "text": strings.Repeat("a", 4096), "client_request_id": "c1"}, "")
	if d["duplicate"] != true || fw.count() != 1 {
		t.Fatalf("duplicado: %v (%d enviadas)", d, fw.count())
	}
	// dry_run: nada sai
	dr := expect("send_text", map[string]any{"to": "1555999990010@s.whatsapp.net", "text": "olá", "dry_run": true}, "")
	if dr["status"] != "would_send" || dr["recipient_kind"] != "known" || fw.count() != 1 {
		t.Fatalf("dry_run: %v", dr)
	}
	// 7 por minuto ao mesmo chat (com dry_run não conta; usa o adaptador falso)
	for i := 0; i < 6; i++ {
		expect("send_text", map[string]any{"to": "1555999990010@s.whatsapp.net", "text": fmt.Sprintf("m%d", i)}, "")
	}
	rl := expect("send_text", map[string]any{"to": "1555999990010@s.whatsapp.net", "text": "m7"}, "rate_limited")
	if rl["retry_after_s"] == nil || rl["details"] == nil {
		t.Fatalf("rate_limited sem retry_after/details: %v", rl)
	}
	// menções só em grupo e com @número no texto
	expect("send_text", map[string]any{"to": "120363000000000001@g.us", "text": "olá @1557777770000", "mentions": []string{"1557777770000@s.whatsapp.net"}}, "")
	expect("send_text", map[string]any{"to": "120363000000000001@g.us", "text": "olá", "mentions": []string{"1557777770000@s.whatsapp.net"}}, "invalid_argument")

	// resposta citada (self-chat não tem mensagens no seed → cita a msg 1 no chat 1, a quota do chat está cheia → rate_limited)
	expect("reply_to_message", map[string]any{"quoted": map[string]any{"ref": "m_1"}, "text": "ok"}, "rate_limited")
	expect("reply_to_message", map[string]any{"quoted": map[string]any{"ref": "m_6"}, "text": "combinado"}, "")
	if q := fw.last().Quote; q == nil || q.MessageID != "G1" {
		t.Fatalf("citação: %+v", q)
	}
	expect("reply_to_message", map[string]any{"quoted": map[string]any{"ref": "m_7"}, "text": "x"}, "chat_denied")

	// reação e edição
	expect("react_to_message", map[string]any{"ref": "m_6", "emoji": "👍"}, "")
	expect("react_to_message", map[string]any{"ref": "m_6", "emoji": "ok"}, "invalid_argument")
	expect("edit_message", map[string]any{"ref": "m_1", "text": "x"}, "invalid_argument") // não é from_me
	expect("edit_message", map[string]any{"ref": "m_2", "text": "Sim, às 11h"}, "")       // edições não contam no limite por chat (só global/edições)
	e.pub.DB.Exec(`UPDATE messages SET ts=? WHERE id=2`, time.Now().Add(-20*time.Minute).UnixMilli())
	ed := expect("edit_message", map[string]any{"ref": "m_2", "text": "x"}, "invalid_argument")
	if !strings.Contains(fmt.Sprint(ed["details"]), "edit_window") {
		t.Fatalf("edição fora da janela: %v", ed)
	}

	// mark_as_read em dry_run (não envia recibos)
	mr := expect("mark_as_read", map[string]any{"chat_jid": "120363000000000001@g.us", "dry_run": true}, "")
	if mr["marked"] != float64(1) || fw.reads != 0 {
		t.Fatalf("mark_as_read dry_run: %v reads=%d", mr, fw.reads)
	}

	// quota e auditoria
	q := expect("get_send_quota", map[string]any{}, "")
	if q["limits"].(map[string]any)["global_per_hour"] != float64(40) {
		t.Fatalf("quota: %v", q)
	}
	al := expect("get_audit_log", map[string]any{"outcome": "blocked", "limit": 100}, "")
	if len(al["entries"].([]any)) == 0 {
		t.Fatal("auditoria sem bloqueios")
	}
	for _, en := range al["entries"].([]any) {
		m := en.(map[string]any)
		if m["chat_jid"] == "1555888880000@s.whatsapp.net" {
			t.Fatal("auditoria mostra chat da lista de exclusão")
		}
	}
	se := expect("get_audit_log", map[string]any{"chat_jid": ownPN, "outcome": "sent"}, "")
	if len(se["entries"].([]any)) != 1 || se["entries"].([]any)[0].(map[string]any)["limit_exempt"] != "self_chat" {
		t.Fatalf("auditoria self-chat: %v", se)
	}

	// kill switch pela ferramenta: bloqueia logo; não há ferramenta para desligar
	k := expect("engage_kill_switch", map[string]any{"reason": "teste"}, "")
	if k["state"] != "read_only" {
		t.Fatal(k)
	}
	expect("send_text", map[string]any{"to": ownPN, "text": "x"}, "kill_switch_active")
	expect("engage_kill_switch", map[string]any{"mode": "off", "reason": "x"}, "invalid_argument")
	e.deps.KS.Off(ctx)

	// escopo: chave só de leitura não envia
	rtok, _, _ := e.keys.Create(ctx, "ro", []string{"read"}, 0)
	rs, _ := connect(t, e, rtok)
	defer rs.Close()
	if _, code := call(t, rs, "send_text", map[string]any{"to": ownPN, "text": "x"}); code != "forbidden" {
		t.Fatalf("escopo read: %s", code)
	}
}

func TestUploadAndMediaTools(t *testing.T) {
	e, fw := setupSend(t)
	ctx := context.Background()
	tok, _, _ := e.keys.Create(ctx, "agent", []string{"read media send admin_read"}, 0)
	s, _ := connect(t, e, tok)
	defer s.Close()
	img := image.NewRGBA(image.Rect(0, 0, 64, 48))
	var jb bytes.Buffer
	jpeg.Encode(&jb, img, nil)
	jpg := jb.Bytes()

	// PUT
	out, code := call(t, s, "create_upload", map[string]any{"file_name": "../../foto.jpg", "mime": "image/jpeg", "size_bytes": len(jpg)})
	if code != "" || out["method"] != "PUT" {
		t.Fatalf("create_upload: %v %s", out, code)
	}
	req, _ := http.NewRequest("PUT", out["upload_url"].(string), bytes.NewReader(jpg))
	req.Header.Set("Content-Type", "image/jpeg")
	r, _ := http.DefaultClient.Do(req)
	if r.StatusCode != 204 {
		t.Fatalf("PUT %d", r.StatusCode)
	}
	so, code := call(t, s, "send_media", map[string]any{"to": ownPN, "kind": "image", "source": map[string]any{"upload_id": out["upload_id"]}, "caption": "[teste wa-mcp] imagem"})
	if code != "" || so["status"] != "sent" {
		t.Fatalf("send_media: %v %s", so, code)
	}
	if m := fw.last(); m.Kind != "image" || m.Media == nil || m.Media.Width != 64 || len(m.Media.Thumb) == 0 {
		t.Fatalf("média enviada: %+v", m.Media)
	}
	// upload já usado → não pode ser reutilizado
	if _, code := call(t, s, "send_media", map[string]any{"to": ownPN, "kind": "image", "source": map[string]any{"upload_id": out["upload_id"]}}); code != "media_unavailable" {
		t.Fatalf("reutilizar upload: %s", code)
	}

	// falsificação de mimetype: PDF declarado como JPEG → 415
	pdf := []byte("%PDF-1.4\n%fake pdf for test\n")
	out2, _ := call(t, s, "create_upload", map[string]any{"file_name": "x.jpg", "mime": "image/jpeg", "size_bytes": len(pdf)})
	req, _ = http.NewRequest("PUT", out2["upload_url"].(string), bytes.NewReader(pdf))
	req.Header.Set("Content-Type", "image/jpeg")
	if r, _ := http.DefaultClient.Do(req); r.StatusCode != 415 {
		t.Fatalf("mimetype falso: %d", r.StatusCode)
	}
	// acima do limite
	if _, code := call(t, s, "create_upload", map[string]any{"file_name": "x.bin", "mime": "application/pdf", "size_bytes": 65 << 20}); code != "media_too_large" {
		t.Fatalf("limite: %s", code)
	}

	// multipart + nota de voz
	if _, err := exec.LookPath("ffmpeg"); err == nil {
		mp3, _ := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "sine=frequency=330:duration=2", "-f", "mp3", "pipe:1").Output()
		up, _ := call(t, s, "create_upload", map[string]any{"file_name": "voz.mp3", "mime": "audio/mpeg", "size_bytes": len(mp3), "method": "multipart"})
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fwr, _ := mw.CreateFormFile("file", "voz.mp3")
		fwr.Write(mp3)
		mw.Close()
		req, _ = http.NewRequest("POST", up["upload_url"].(string), &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		if r, _ := http.DefaultClient.Do(req); r.StatusCode != 204 {
			t.Fatalf("multipart %d", r.StatusCode)
		}
		vo, code := call(t, s, "send_voice_note_audio", map[string]any{"to": ownPN, "source": map[string]any{"upload_id": up["upload_id"]}})
		if code != "" || vo["duration_s"] != float64(2) {
			t.Fatalf("voz: %v %s", vo, code)
		}
		if m := fw.last(); m.Kind != "ptt" || m.Media.Mime != "audio/ogg; codecs=opus" || len(m.Media.Waveform) != 64 {
			t.Fatalf("ptt: %+v", m.Media.Mime)
		}
	}

	// base64 inline: documento PDF com nome saneado
	do, code := call(t, s, "send_media", map[string]any{"to": ownPN, "kind": "document", "file_name": "../../relatório.pdf",
		"source": map[string]any{"base64": base64.StdEncoding.EncodeToString(pdf), "mime": "application/pdf"}})
	if code != "" || fw.last().Media.FileName != "relat_rio.pdf" || do["media"].(map[string]any)["mime"] != "application/pdf" {
		t.Fatalf("documento: %v %s %q", do, code, fw.last().Media.FileName)
	}
	// reenviar média arquivada (message_ref) + url com IP privado recusada
	if _, code := call(t, s, "send_media", map[string]any{"to": ownPN, "kind": "image", "source": map[string]any{"url": "https://169.254.169.254/x.jpg"}}); code != "invalid_argument" {
		t.Fatalf("ssrf: %s", code)
	}
	if _, code := call(t, s, "send_media", map[string]any{"to": ownPN, "kind": "image", "source": map[string]any{"url": "https://x", "base64": "AA=="}}); code != "invalid_argument" {
		t.Fatalf("duas origens: %s", code)
	}
}
