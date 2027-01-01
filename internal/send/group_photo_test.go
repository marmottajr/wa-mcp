package send

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math/rand"
	"strings"
	"testing"
	"time"

	"wa-mcp/internal/wa"
)

// Imagens de teste geradas em código (nada de ficheiros binários no repositório).

func solid(w, h int, c color.Color) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, c)
		}
	}
	return img
}

func encJPEG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func encPNG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// pngChunk monta um bloco PNG com CRC correto.
func pngChunk(typ string, data []byte) []byte {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.BigEndian, uint32(len(data)))
	b.WriteString(typ)
	b.Write(data)
	crc := crc32.NewIEEE()
	crc.Write([]byte(typ))
	crc.Write(data)
	_ = binary.Write(&b, binary.BigEndian, crc.Sum32())
	return b.Bytes()
}

// pngHeaderOnly: assinatura + IHDR (sem dados de imagem) — só serve para DecodeConfig.
func pngHeaderOnly(w, h uint32) []byte {
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], w)
	binary.BigEndian.PutUint32(ihdr[4:], h)
	ihdr[8], ihdr[9] = 8, 6 // 8 bits, RGBA
	return append(append([]byte{}, magicPNG...), pngChunk("IHDR", ihdr)...)
}

func decodeOut(t *testing.T, b []byte) image.Image {
	t.Helper()
	if len(b) > GroupPhotoMaxJPEG {
		t.Fatalf("JPEG final com %d bytes (> %d)", len(b), GroupPhotoMaxJPEG)
	}
	img, err := jpeg.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("saída não é JPEG válido: %v", err)
	}
	return img
}

func near(c color.Color, r, g, b uint8) bool {
	cr, cg, cb, _ := c.RGBA()
	d := func(a uint32, want uint8) bool { x := int(a>>8) - int(want); return x > -30 && x < 30 }
	return d(cr, r) && d(cg, g) && d(cb, b)
}

func TestGroupPhotoProcessing(t *testing.T) {
	// não quadrada → recorte central + 640×640
	wide := image.NewNRGBA(image.Rect(0, 0, 1800, 900))
	for y := 0; y < 900; y++ {
		for x := 0; x < 1800; x++ {
			c := color.NRGBA{0, 200, 0, 255} // centro verde
			if x < 450 {
				c = color.NRGBA{0, 0, 220, 255} // faixa esquerda azul (cortada)
			} else if x >= 1350 {
				c = color.NRGBA{220, 0, 0, 255} // faixa direita vermelha (cortada)
			}
			wide.Set(x, y, c)
		}
	}
	p, err := processGroupPhoto(b64(encJPEG(t, wide)), "image/jpeg", 0)
	if err != nil {
		t.Fatalf("jpeg largo: %+v", err)
	}
	out := decodeOut(t, p.JPEG)
	if b := out.Bounds(); b.Dx() != 640 || b.Dy() != 640 || p.Info.Width != 640 || p.Info.Height != 640 {
		t.Fatalf("dimensões: %v %+v", out.Bounds(), p.Info)
	}
	for _, pt := range []image.Point{{40, 320}, {320, 320}, {600, 320}} {
		if !near(out.At(pt.X, pt.Y), 0, 200, 0) {
			t.Fatalf("recorte central: pixel %v = %v (esperado verde)", pt, out.At(pt.X, pt.Y))
		}
	}
	if p.Info.Bytes != len(p.JPEG) || p.Info.SHA256 != sha256Hex(p.JPEG) || p.InputSHA == p.Info.SHA256 || len(p.InputSHA) != 64 {
		t.Fatalf("metadados: %+v in=%s", p.Info, p.InputSHA)
	}

	// pequena: não é ampliada (só recortada ao quadrado)
	p, err = processGroupPhoto(b64(encPNG(t, solid(150, 100, color.NRGBA{10, 20, 200, 255}))), "image/png", 0)
	if err != nil || p.Info.Width != 100 || p.Info.Height != 100 {
		t.Fatalf("pequena: %+v %+v", p, err)
	}
	if b := decodeOut(t, p.JPEG).Bounds(); b.Dx() != 100 || b.Dy() != 100 {
		t.Fatalf("pequena ampliada: %v", b)
	}

	// PNG transparente → JPEG com fundo branco
	tr := image.NewNRGBA(image.Rect(0, 0, 200, 200))
	for y := 0; y < 200; y++ {
		for x := 100; x < 200; x++ {
			tr.Set(x, y, color.NRGBA{220, 0, 0, 255}) // metade direita vermelha; esquerda totalmente transparente
		}
	}
	p, err = processGroupPhoto(b64(encPNG(t, tr)), "image/png", 0)
	if err != nil {
		t.Fatal(err)
	}
	out = decodeOut(t, p.JPEG)
	if !near(out.At(20, 100), 255, 255, 255) || !near(out.At(180, 100), 220, 0, 0) {
		t.Fatalf("transparência: %v / %v", out.At(20, 100), out.At(180, 100))
	}

	// ruído (o pior caso para JPEG): a qualidade desce (e, no limite, o lado) até caber em 150 KB
	rnd := rand.New(rand.NewSource(1))
	noise := image.NewNRGBA(image.Rect(0, 0, 900, 900))
	rnd.Read(noise.Pix)
	for i := 3; i < len(noise.Pix); i += 4 {
		noise.Pix[i] = 255
	}
	p, err = processGroupPhoto(b64(encPNG(t, noise)), "image/png", 4<<20)
	if err != nil {
		t.Fatalf("ruído: %+v", err)
	}
	if b := decodeOut(t, p.JPEG).Bounds(); b.Dx() != p.Info.Width || b.Dx() != b.Dy() || p.Info.Width > GroupPhotoSide || p.Info.Bytes > GroupPhotoMaxJPEG {
		t.Fatalf("ruído: %v %+v", b, p.Info)
	}

	// metadados (EXIF) não sobrevivem: o JPEG final é reencodado
	src := encJPEG(t, solid(300, 300, color.NRGBA{100, 100, 100, 255}))
	exif := append([]byte{0xFF, 0xE1, 0x00, 0x16}, append([]byte("Exif\x00\x00"), []byte("GPS-SECRETO-12345")[:14]...)...)
	withExif := append(append(append([]byte{}, src[:2]...), exif...), src[2:]...)
	p, err = processGroupPhoto(b64(withExif), "image/jpeg", 0)
	if err != nil {
		t.Fatalf("jpeg com exif: %+v", err)
	}
	if bytes.Contains(p.JPEG, []byte("Exif")) || bytes.Contains(p.JPEG, []byte("GPS-SECRETO")) {
		t.Fatal("metadados EXIF no JPEG final")
	}
}

func TestGroupPhotoValidation(t *testing.T) {
	okPNG := encPNG(t, solid(100, 100, color.NRGBA{1, 2, 3, 255}))
	okJPEG := encJPEG(t, solid(100, 100, color.NRGBA{1, 2, 3, 255}))
	gif := append([]byte("GIF89a"), make([]byte, 64)...)
	webp := append([]byte("RIFF\x00\x00\x00\x00WEBPVP8 "), make([]byte, 64)...)
	apng := append(append(append([]byte{}, okPNG[:33]...), pngChunk("acTL", make([]byte, 8))...), okPNG[33:]...)
	for _, c := range []struct {
		name, b64, mime string
		max             int64
		rule            string
	}{
		{"mime gif", b64(gif), "image/gif", 0, "image_mime_unsupported"},
		{"mime webp", b64(webp), "image/webp", 0, "image_mime_unsupported"},
		{"mime vazio", b64(okPNG), "", 0, "image_mime_unsupported"},
		{"png declarado jpeg", b64(okPNG), "image/jpeg", 0, "image_mime_mismatch"},
		{"jpeg declarado png", b64(okJPEG), "image/png", 0, "image_mime_mismatch"},
		{"gif declarado png", b64(gif), "image/png", 0, "image_mime_unsupported"},
		{"webp declarado jpeg", b64(webp), "image/jpeg", 0, "image_mime_unsupported"},
		{"png animado", b64(apng), "image/png", 0, "image_mime_unsupported"},
		{"base64 inválido", "isto não é base64!!", "image/png", 0, "image_base64_invalid"},
		{"base64 vazio", "", "image/png", 0, "image_base64_invalid"},
		{"não é imagem", b64([]byte("texto qualquer, sem bytes mágicos de imagem")), "image/png", 0, "image_decode_failed"},
		{"jpeg truncado", b64(okJPEG[:len(okJPEG)/2]), "image/jpeg", 0, "image_decode_failed"},
		{"bytes acima do limite", b64(okPNG), "image/png", int64(len(okPNG) - 1), "image_too_large"},
		// o tamanho do base64 é verificado ANTES de decodificar: lixo enorme → image_too_large, não base64_invalid
		{"base64 acima do limite", strings.Repeat("!", 5000), "image/png", 1000, "image_too_large"},
		{"pequena demais", b64(encPNG(t, solid(GroupPhotoMinSide-1, 300, color.White))), "image/png", 0, "image_dimensions"},
		{"lado acima do máximo", b64(pngHeaderOnly(GroupPhotoMaxSide+1, 100)), "image/png", 0, "image_dimensions"},
		// 7000×7000 = 49 MP: recusada pelo cabeçalho, sem nunca decodificar (o ficheiro nem tem dados de imagem)
		{"bomba de descompressão", b64(pngHeaderOnly(7000, 7000)), "image/png", 0, "image_dimensions"},
	} {
		_, err := processGroupPhoto(c.b64, c.mime, c.max)
		if code(err) != "invalid_argument" || err.Rule != c.rule {
			t.Fatalf("%s: esperado invalid_argument/%s, veio %+v", c.name, c.rule, err)
		}
		if c.name == "png animado" && err.Extra["reason"] != "animated" {
			t.Fatalf("png animado: %+v", err.Extra)
		}
		if c.name == "png declarado jpeg" && (err.Extra["detected"] != "image/png" || err.Extra["declared"] != "image/jpeg") {
			t.Fatalf("mismatch: %+v", err.Extra)
		}
	}
	// o cabeçalho de 7000×7000 é válido para DecodeConfig (confirma que o teste exercita o limite e não um erro de parsing)
	if cfg, err := png.DecodeConfig(bytes.NewReader(pngHeaderOnly(7000, 7000))); err != nil || cfg.Width != 7000 {
		t.Fatalf("cabeçalho sintético: %+v %v", cfg, err)
	}
}

// ---------- serviço (guardas) ----------

func photoReq(t *testing.T, kind string, img []byte, mime string) GroupRequest {
	r := greq(kind)
	r.Tool = kind
	if img != nil {
		r.ImageBase64, r.ImageMime = b64(img), mime
	}
	return r
}

func TestGroupSetPhotoFlow(t *testing.T) {
	e := setupGroups(t)
	ctx := context.Background()
	img := encPNG(t, solid(1000, 700, color.NRGBA{30, 60, 90, 255}))
	r := photoReq(t, GroupKindSetPhoto, img, "image/png")
	r.IP = "203.0.113.9"
	res, err := e.gs.Execute(ctx, r)
	if err != nil || res.Status != "done" || res.Action != GroupKindSetPhoto || res.PictureID != "1700000000" || res.AdminCheck != "live" ||
		res.Image == nil || res.Image.Width != 640 || res.Image.Height != 640 || res.GroupJID != group || res.AuditID == 0 {
		t.Fatalf("set_photo: %+v %v", res, err)
	}
	if len(e.fg.photos) != 1 || len(e.fg.photos[0]) != res.Image.Bytes || sha256Hex(e.fg.photos[0]) != res.Image.SHA256 {
		t.Fatalf("o cliente não recebeu o JPEG processado: %v", e.fg.calls)
	}
	decodeOut(t, e.fg.photos[0])
	// auditoria: só sha256 e tamanho; nunca bytes/base64
	var kind, sha, preview, outcome string
	var n int
	if err := e.db.QueryRow(`SELECT content_kind, content_sha256, bytes, content_preview, outcome FROM send_audit WHERE id=?`, res.AuditID).
		Scan(&kind, &sha, &n, &preview, &outcome); err != nil {
		t.Fatal(err)
	}
	if kind != GroupKindSetPhoto || sha != res.Image.SHA256 || n != res.Image.Bytes || outcome != "sent" || !strings.HasPrefix(preview, "[foto do grupo: 640x640") {
		t.Fatalf("auditoria: %s %s %d %q %s", kind, sha, n, preview, outcome)
	}
	probe := r.ImageBase64[20:60]
	var leaked int
	_ = e.db.QueryRow(`SELECT (SELECT COUNT(*) FROM send_audit WHERE content_preview LIKE '%'||?||'%' OR targets LIKE '%'||?||'%')
		+ (SELECT COUNT(*) FROM outbox WHERE result_json LIKE '%'||?||'%')`, probe, probe, probe).Scan(&leaked)
	if leaked != 0 {
		t.Fatal("base64 da imagem gravado na base de dados")
	}

	// remover: SetGroupPhoto(nil)
	res, err = e.gs.Execute(ctx, photoReq(t, GroupKindRemovePhoto, nil, ""))
	if err != nil || res.Status != "done" || res.PictureID != "remove" || res.Image != nil {
		t.Fatalf("remove_photo: %+v %v", res, err)
	}
	if len(e.fg.photos) != 2 || e.fg.photos[1] != nil || e.fg.calls[1] != "photo:remove" {
		t.Fatalf("remove devia chamar com nil: %v", e.fg.calls)
	}
	// imagem não é aceite em outras operações
	rn := greq(GroupKindSetName)
	rn.Name, rn.ImageBase64, rn.ImageMime = "X", b64(img), "image/png"
	if _, err := e.gs.Execute(ctx, rn); code(err) != "invalid_argument" || err.Rule != "image_not_allowed" {
		t.Fatalf("imagem em set_name: %+v", err)
	}
	// imagem inválida: bloqueada e auditada, sem chamar o WhatsApp
	before := e.fg.n()
	if _, err := e.gs.Execute(ctx, photoReq(t, GroupKindSetPhoto, img, "image/jpeg")); code(err) != "invalid_argument" || err.Rule != "image_mime_mismatch" {
		t.Fatalf("mismatch: %+v", err)
	}
	if e.fg.n() != before || auditRows(t, e, `outcome='blocked' AND block_reason='invalid_argument:image_mime_mismatch' AND content_kind='group_set_photo'`) != 1 {
		t.Fatalf("imagem inválida: calls=%v", e.fg.calls)
	}
}

func TestGroupPhotoDryRunNeverCallsWhatsApp(t *testing.T) {
	e := setupGroups(t)
	ctx := context.Background()
	r := photoReq(t, GroupKindSetPhoto, encJPEG(t, solid(800, 800, color.NRGBA{200, 10, 10, 255})), "image/jpeg")
	r.DryRun = true
	res, err := e.gs.Execute(ctx, r)
	if err != nil || !res.DryRun || res.Status != "would_apply" || res.AdminCheck != "archive_unknown" || res.Image == nil || res.Image.Width != 640 || res.PictureID != "" {
		t.Fatalf("dry_run: %+v %v", res, err)
	}
	rr := photoReq(t, GroupKindRemovePhoto, nil, "")
	rr.DryRun = true
	if res, err := e.gs.Execute(ctx, rr); err != nil || res.Status != "would_apply" {
		t.Fatalf("dry_run remove: %+v %v", res, err)
	}
	// dono membro (pelo arquivo): como set_name, o dry_run não sabe se o grupo está trancado → passa com admin_check=archive
	if _, err := e.db.Exec(`INSERT INTO chat_participants(chat_id,jid,role) VALUES((SELECT id FROM chats WHERE jid=?),?,'member')`, group, ownPN); err != nil {
		t.Fatal(err)
	}
	if res, err := e.gs.Execute(ctx, r); err != nil || res.AdminCheck != "archive" {
		t.Fatalf("dry_run membro: %+v %v", res, err)
	}
	// dry_run também valida a imagem
	bad := r
	bad.ImageMime = "image/png"
	if _, err := e.gs.Execute(ctx, bad); code(err) != "invalid_argument" || err.Rule != "image_mime_mismatch" {
		t.Fatalf("dry_run com imagem inválida: %+v", err)
	}
	if e.fg.n() != 0 || e.fg.stateCalls != 0 || auditRows(t, e, "1=1") != 0 {
		t.Fatalf("dry_run chamou o WhatsApp ou auditou: %v state=%d", e.fg.calls, e.fg.stateCalls)
	}
}

func TestGroupPhotoGuards(t *testing.T) {
	ctx := context.Background()
	img := encPNG(t, solid(300, 300, color.NRGBA{1, 1, 1, 255}))
	// kill switch: as duas ações, também em dry_run
	e := setupGroups(t)
	if _, err := e.ks.Engage(ctx, "read_only", "teste", "cli"); err != nil {
		t.Fatal(err)
	}
	for _, r := range []GroupRequest{photoReq(t, GroupKindSetPhoto, img, "image/png"), photoReq(t, GroupKindRemovePhoto, nil, "")} {
		if _, err := e.gs.Execute(ctx, r); code(err) != "kill_switch_active" {
			t.Fatalf("%s: %+v", r.Kind, err)
		}
		r.DryRun = true
		if _, err := e.gs.Execute(ctx, r); code(err) != "kill_switch_active" {
			t.Fatalf("%s dry_run: %+v", r.Kind, err)
		}
	}
	if e.fg.n() != 0 || e.fg.stateCalls != 0 {
		t.Fatalf("kill switch não bloqueou: %v", e.fg.calls)
	}
	// lista de exclusão (mcp_denied) no grupo
	e = setupGroups(t)
	if _, err := e.db.Exec(`UPDATE chats SET mcp_denied=1 WHERE jid=?`, group); err != nil {
		t.Fatal(err)
	}
	for _, r := range []GroupRequest{photoReq(t, GroupKindSetPhoto, img, "image/png"), photoReq(t, GroupKindRemovePhoto, nil, "")} {
		if _, err := e.gs.Execute(ctx, r); code(err) != "chat_denied" {
			t.Fatalf("grupo excluído %s: %+v", r.Kind, err)
		}
	}
	// group_jid inválido / desconhecido; groups.enabled=false
	e = setupGroups(t)
	r := photoReq(t, GroupKindRemovePhoto, nil, "")
	r.GroupJID = known(1)
	if _, err := e.gs.Execute(ctx, r); code(err) != "invalid_argument" || err.Rule != "group_jid" {
		t.Fatalf("group_jid DM: %+v", err)
	}
	r.GroupJID = "120363000000000099@g.us"
	if _, err := e.gs.Execute(ctx, r); code(err) != "not_found" {
		t.Fatalf("grupo desconhecido: %+v", err)
	}
	e.gs.Cfg.Enabled = false
	if _, err := e.gs.Execute(ctx, photoReq(t, GroupKindRemovePhoto, nil, "")); code(err) != "disabled" {
		t.Fatalf("groups desligado: %+v", err)
	}
	e.gs.Cfg.Enabled = true
	// admin: grupo trancado e dono sem admin → not_group_admin; fora do grupo → not_in_group
	e.fg.state.Participants[0].IsAdmin = false
	e.fg.state.Locked = true
	for _, r := range []GroupRequest{photoReq(t, GroupKindSetPhoto, img, "image/png"), photoReq(t, GroupKindRemovePhoto, nil, "")} {
		if _, err := e.gs.Execute(ctx, r); code(err) != "not_group_admin" || err.Rule != "group_locked" {
			t.Fatalf("%s sem admin: %+v", r.Kind, err)
		}
	}
	e.fg.state.Participants = e.fg.state.Participants[1:]
	if _, err := e.gs.Execute(ctx, photoReq(t, GroupKindSetPhoto, img, "image/png")); code(err) != "not_in_group" {
		t.Fatalf("fora do grupo: %+v", err)
	}
	if e.fg.n() != 0 {
		t.Fatalf("guardas deixaram chegar ao WhatsApp: %v", e.fg.calls)
	}
	// grupo não trancado: membro comum pode (igual a set_name)
	e = setupGroups(t)
	e.fg.state.Participants[0].IsAdmin = false
	if _, err := e.gs.Execute(ctx, photoReq(t, GroupKindRemovePhoto, nil, "")); err != nil {
		t.Fatalf("grupo aberto: %v", err)
	}
	// recusa da imagem pelo WhatsApp → invalid_argument/invalid_image (não ativa o kill switch automático)
	e.fg.callErr = fmt.Errorf("%w: 406", wa.ErrGroupInvalidImage)
	for i := 0; i < 3; i++ {
		if _, err := e.gs.Execute(ctx, photoReq(t, GroupKindSetPhoto, img, "image/png")); code(err) != "invalid_argument" || err.Rule != "invalid_image" {
			t.Fatalf("invalid_image: %+v", err)
		}
	}
	if st, _ := e.ks.Get(ctx); st.State != "off" {
		t.Fatalf("kill switch ativado por recusa de imagem: %+v", st)
	}
	if n := auditRows(t, e, `outcome='failed' AND block_reason LIKE 'invalid_image: tipo=%' AND content_kind='group_set_photo'`); n != 3 {
		t.Fatalf("auditoria invalid_image = %d", n)
	}
}

func TestGroupPhotoIdempotency(t *testing.T) {
	e := setupGroups(t)
	ctx := context.Background()
	imgA := encPNG(t, solid(300, 300, color.NRGBA{10, 10, 10, 255}))
	imgB := encPNG(t, solid(300, 300, color.NRGBA{250, 10, 10, 255}))
	r := photoReq(t, GroupKindSetPhoto, imgA, "image/png")
	r.ClientRequestID = "p-1"
	a, err := e.gs.Execute(ctx, r)
	if err != nil || a.Duplicate {
		t.Fatalf("1.º: %+v %v", a, err)
	}
	b, err := e.gs.Execute(ctx, r)
	if err != nil || !b.Duplicate || b.AuditID != a.AuditID || b.PictureID != a.PictureID || b.Image == nil || b.Image.SHA256 != a.Image.SHA256 {
		t.Fatalf("repetição: %+v %v", b, err)
	}
	if e.fg.n() != 1 || auditRows(t, e, "1=1") != 1 {
		t.Fatalf("repetição chamou o WhatsApp: %v", e.fg.calls)
	}
	// mesmo id, outra imagem → duplicate_request
	r2 := photoReq(t, GroupKindSetPhoto, imgB, "image/png")
	r2.ClientRequestID = "p-1"
	if _, err := e.gs.Execute(ctx, r2); code(err) != "duplicate_request" {
		t.Fatalf("outra imagem: %+v", err)
	}
	// mesmo id, outra ação → duplicate_request
	r3 := photoReq(t, GroupKindRemovePhoto, nil, "")
	r3.ClientRequestID = "p-1"
	if _, err := e.gs.Execute(ctx, r3); code(err) != "duplicate_request" {
		t.Fatalf("outra ação: %+v", err)
	}
	if e.fg.n() != 1 {
		t.Fatalf("conflitos chegaram ao WhatsApp: %v", e.fg.calls)
	}
}

func TestGroupPhotoLimits(t *testing.T) {
	ctx := context.Background()
	img := encPNG(t, solid(300, 300, color.NRGBA{5, 5, 5, 255}))
	e := setupGroups(t)
	e.gs.Cfg.Limits.PhotoPerHour = 2
	q0 := e.gs.quota(ctx)
	if q0.PhotoHourRemaining != 2 || q0.PhotoDayRemaining != 20 {
		t.Fatalf("quota inicial: %+v", q0)
	}
	for _, r := range []GroupRequest{photoReq(t, GroupKindSetPhoto, img, "image/png"), photoReq(t, GroupKindRemovePhoto, nil, "")} {
		if _, err := e.gs.Execute(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	q := e.gs.quota(ctx)
	if q.PhotoHourRemaining != 0 || q.PhotoDayRemaining != 18 || q.OpsHourRemaining != q0.OpsHourRemaining-2 {
		t.Fatalf("quota depois de 2 (conta também nas operações gerais): %+v", q)
	}
	_, err := e.gs.Execute(ctx, photoReq(t, GroupKindSetPhoto, img, "image/png"))
	if code(err) != "rate_limited" || err.Rule != "group_photo_per_hour" || err.RetryAfter < 1 {
		t.Fatalf("photo/hora: %+v", err)
	}
	// outras operações de grupo continuam
	rn := greq(GroupKindSetName)
	rn.Name = "Outro nome"
	if _, err := e.gs.Execute(ctx, rn); err != nil {
		t.Fatalf("set_name travado pelo limite de fotos: %v", err)
	}
	e.advance(time.Hour + time.Minute)
	if _, err := e.gs.Execute(ctx, photoReq(t, GroupKindRemovePhoto, nil, "")); err != nil {
		t.Fatalf("janela reaberta: %v", err)
	}
	// por dia
	e = setupGroups(t)
	e.gs.Cfg.Limits.PhotoPerDay = 1
	if _, err := e.gs.Execute(ctx, photoReq(t, GroupKindRemovePhoto, nil, "")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.gs.Execute(ctx, photoReq(t, GroupKindRemovePhoto, nil, "")); code(err) != "rate_limited" || err.Rule != "group_photo_per_day" {
		t.Fatalf("photo/dia: %+v", err)
	}
	// e o limite geral de operações também se aplica às fotos
	e = setupGroups(t)
	e.gs.Cfg.Limits.OpsPerHour = 1
	if _, err := e.gs.Execute(ctx, rn); err != nil {
		t.Fatal(err)
	}
	if _, err := e.gs.Execute(ctx, photoReq(t, GroupKindRemovePhoto, nil, "")); code(err) != "rate_limited" || err.Rule != "group_ops_per_hour" {
		t.Fatalf("ops/hora com foto: %+v", err)
	}
	if rep := e.gs.Report(ctx); rep.Limits.PhotoPerHour != 5 || rep.Limits.PhotoPerDay != 20 {
		t.Fatalf("relatório: %+v", rep.Limits)
	}
}
