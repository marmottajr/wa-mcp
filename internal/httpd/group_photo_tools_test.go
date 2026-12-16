package httpd

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"
)

// testPNG: imagem gerada em código (nada de ficheiros binários no repositório).
func testPNG(t *testing.T, w, h int) string {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.NRGBA{uint8(x), uint8(y), 128, 255})
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b.Bytes())
}

func TestGroupPhotoToolsScopeAndContract(t *testing.T) {
	e, fw := setupSend(t)
	ctx := context.Background()
	img := testPNG(t, 900, 600)
	set := map[string]any{"group_jid": testGroup, "image_base64": img, "mime": "image/png"}
	rm := map[string]any{"group_jid": testGroup}

	// sem o escopo `groups` → forbidden, nada chega ao WhatsApp
	tokSend, _, _ := e.keys.Create(ctx, "agent", []string{"read media send admin_read"}, 0)
	s1, err := connect(t, e, tokSend)
	if err != nil {
		t.Fatal(err)
	}
	defer s1.Close()
	for name, args := range map[string]map[string]any{"group_set_photo": set, "group_remove_photo": rm} {
		if _, code := call(t, s1, name, args); code != "forbidden" {
			t.Fatalf("%s sem escopo groups: %q", name, code)
		}
	}
	if fw.gcount() != 0 {
		t.Fatalf("sem escopo chegou ao WhatsApp: %v", fw.groupCalls)
	}

	tok, _, _ := e.keys.Create(ctx, "agent-groups", []string{"read groups admin_read"}, 0)
	s, err := connect(t, e, tok)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// dry_run: valida e processa a imagem, não chama o WhatsApp
	dry := map[string]any{"chat_jid": testGroup, "image_base64": img, "mime": "image/png", "dry_run": true}
	o, code := call(t, s, "group_set_photo", dry)
	if code != "" || o["status"] != "would_apply" || o["admin_check"] != "archive" || o["group_jid"] != testGroup || fw.gcount() != 0 {
		t.Fatalf("dry_run: %q %v", code, o)
	}
	if im, _ := o["image"].(map[string]any); im["width"] != float64(600) || im["height"] != float64(600) {
		t.Fatalf("dry_run sem dados da imagem: %v", o)
	}

	// alias: group_jid e chat_jid diferentes → invalid_argument
	o, code = call(t, s, "group_remove_photo", map[string]any{"group_jid": testGroup, "chat_jid": "120363000000000002@g.us"})
	if det, _ := o["details"].(map[string]any); code != "invalid_argument" || det["rule"] != "group_jid_conflict" {
		t.Fatalf("alias em conflito: %q %v", code, o)
	}
	// imagem inválida: details.rule
	o, code = call(t, s, "group_set_photo", map[string]any{"group_jid": testGroup, "image_base64": img, "mime": "image/jpeg"})
	if det, _ := o["details"].(map[string]any); code != "invalid_argument" || det["rule"] != "image_mime_mismatch" {
		t.Fatalf("mime trocado: %q %v", code, o)
	}
	o, code = call(t, s, "group_set_photo", map[string]any{"group_jid": testGroup, "image_base64": "@@@", "mime": "image/png"})
	if det, _ := o["details"].(map[string]any); code != "invalid_argument" || det["rule"] != "image_base64_invalid" {
		t.Fatalf("base64 inválido: %q %v", code, o)
	}
	if fw.gcount() != 0 {
		t.Fatalf("validação chegou ao WhatsApp: %v", fw.groupCalls)
	}

	// trocar e remover a foto
	o, code = call(t, s, "group_set_photo", set)
	im, _ := o["image"].(map[string]any)
	sha, _ := im["sha256"].(string)
	if code != "" || o["status"] != "done" || o["action"] != "group_set_photo" || o["picture_id"] != "1700000000" || o["admin_check"] != "live" ||
		im["width"] != float64(600) || len(sha) != 64 {
		t.Fatalf("set_photo: %q %v", code, o)
	}
	if u, _ := o["untrusted_content"].(map[string]any); u["group_name"] != "Família Reunião" || strings.Contains(stringify(stripUntrusted(o)), "Família") {
		t.Fatalf("nome do grupo fora de untrusted_content: %v", o)
	}
	o, code = call(t, s, "group_remove_photo", rm)
	if code != "" || o["status"] != "done" || o["picture_id"] != "remove" {
		t.Fatalf("remove_photo: %q %v", code, o)
	}
	if fw.gcount() != 2 || fw.groupCalls[0] != "photo" || fw.groupCalls[1] != "photo:remove" {
		t.Fatalf("chamadas: %v", fw.groupCalls)
	}

	// auditoria com tipos próprios; base64 nunca em tool_calls nem em send_audit/outbox
	a, code := call(t, s, "get_audit_log", map[string]any{"chat_jid": testGroup})
	if code != "" {
		t.Fatal(code)
	}
	kinds := map[string]bool{}
	ents, _ := a["entries"].([]any)
	for _, x := range ents {
		m, _ := x.(map[string]any)
		k, _ := m["content_kind"].(string)
		kinds[k] = true
	}
	if !kinds["group_set_photo"] || !kinds["group_remove_photo"] {
		t.Fatalf("auditoria: %v", kinds)
	}
	probe := img[40:80]
	var n int
	_ = e.pub.DB.QueryRow(`SELECT (SELECT COUNT(*) FROM tool_calls WHERE args_redacted LIKE '%'||?||'%')
		+ (SELECT COUNT(*) FROM send_audit WHERE COALESCE(content_preview,'') LIKE '%'||?||'%')
		+ (SELECT COUNT(*) FROM outbox WHERE COALESCE(result_json,'') LIKE '%'||?||'%')`, probe, probe, probe).Scan(&n)
	if n != 0 {
		t.Fatal("base64 da imagem gravado na base de dados")
	}
	// get_send_quota.groups inclui os limites de fotos
	q, code := call(t, s, "get_send_quota", map[string]any{})
	g, _ := q["groups"].(map[string]any)
	lim, _ := g["limits"].(map[string]any)
	rem, _ := g["remaining"].(map[string]any)
	if code != "" || lim["photo_per_hour"] != float64(5) || lim["photo_per_day"] != float64(20) || rem["photo_hour_remaining"] != float64(3) {
		t.Fatalf("quota de fotos: %q %v", code, q)
	}
}
