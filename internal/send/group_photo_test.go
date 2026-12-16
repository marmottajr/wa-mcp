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

// Test images generated in code (no binary files in the repository).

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

// pngChunk builds a PNG chunk with a correct CRC.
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

// pngHeaderOnly: signature + IHDR (no image data) — only useful for DecodeConfig.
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
		t.Fatalf("final JPEG has %d bytes (> %d)", len(b), GroupPhotoMaxJPEG)
	}
	img, err := jpeg.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("output is not a valid JPEG: %v", err)
	}
	return img
}

func near(c color.Color, r, g, b uint8) bool {
	cr, cg, cb, _ := c.RGBA()
	d := func(a uint32, want uint8) bool { x := int(a>>8) - int(want); return x > -30 && x < 30 }
	return d(cr, r) && d(cg, g) && d(cb, b)
}

func TestGroupPhotoProcessing(t *testing.T) {
	// non-square → centred crop + 640×640
	wide := image.NewNRGBA(image.Rect(0, 0, 1800, 900))
	for y := 0; y < 900; y++ {
		for x := 0; x < 1800; x++ {
			c := color.NRGBA{0, 200, 0, 255} // green centre
			if x < 450 {
				c = color.NRGBA{0, 0, 220, 255} // blue left strip (cropped)
			} else if x >= 1350 {
				c = color.NRGBA{220, 0, 0, 255} // red right strip (cropped)
			}
			wide.Set(x, y, c)
		}
	}
	p, err := processGroupPhoto(b64(encJPEG(t, wide)), "image/jpeg", 0)
	if err != nil {
		t.Fatalf("wide jpeg: %+v", err)
	}
	out := decodeOut(t, p.JPEG)
	if b := out.Bounds(); b.Dx() != 640 || b.Dy() != 640 || p.Info.Width != 640 || p.Info.Height != 640 {
		t.Fatalf("dimensions: %v %+v", out.Bounds(), p.Info)
	}
	for _, pt := range []image.Point{{40, 320}, {320, 320}, {600, 320}} {
		if !near(out.At(pt.X, pt.Y), 0, 200, 0) {
			t.Fatalf("centre crop: pixel %v = %v (expected green)", pt, out.At(pt.X, pt.Y))
		}
	}
	if p.Info.Bytes != len(p.JPEG) || p.Info.SHA256 != sha256Hex(p.JPEG) || p.InputSHA == p.Info.SHA256 || len(p.InputSHA) != 64 {
		t.Fatalf("metadata: %+v in=%s", p.Info, p.InputSHA)
	}

	// small: not upscaled (only cropped to a square)
	p, err = processGroupPhoto(b64(encPNG(t, solid(150, 100, color.NRGBA{10, 20, 200, 255}))), "image/png", 0)
	if err != nil || p.Info.Width != 100 || p.Info.Height != 100 {
		t.Fatalf("small: %+v %+v", p, err)
	}
	if b := decodeOut(t, p.JPEG).Bounds(); b.Dx() != 100 || b.Dy() != 100 {
		t.Fatalf("small image upscaled: %v", b)
	}

	// transparent PNG → JPEG with white background
	tr := image.NewNRGBA(image.Rect(0, 0, 200, 200))
	for y := 0; y < 200; y++ {
		for x := 100; x < 200; x++ {
			tr.Set(x, y, color.NRGBA{220, 0, 0, 255}) // red right half; left fully transparent
		}
	}
	p, err = processGroupPhoto(b64(encPNG(t, tr)), "image/png", 0)
	if err != nil {
		t.Fatal(err)
	}
	out = decodeOut(t, p.JPEG)
	if !near(out.At(20, 100), 255, 255, 255) || !near(out.At(180, 100), 220, 0, 0) {
		t.Fatalf("transparency: %v / %v", out.At(20, 100), out.At(180, 100))
	}

	// noise (the worst case for JPEG): the quality drops (and, at the limit, the side) until it fits in 150 KB
	rnd := rand.New(rand.NewSource(1))
	noise := image.NewNRGBA(image.Rect(0, 0, 900, 900))
	rnd.Read(noise.Pix)
	for i := 3; i < len(noise.Pix); i += 4 {
		noise.Pix[i] = 255
	}
	p, err = processGroupPhoto(b64(encPNG(t, noise)), "image/png", 4<<20)
	if err != nil {
		t.Fatalf("noise: %+v", err)
	}
	if b := decodeOut(t, p.JPEG).Bounds(); b.Dx() != p.Info.Width || b.Dx() != b.Dy() || p.Info.Width > GroupPhotoSide || p.Info.Bytes > GroupPhotoMaxJPEG {
		t.Fatalf("noise: %v %+v", b, p.Info)
	}

	// metadata (EXIF) does not survive: the final JPEG is re-encoded
	src := encJPEG(t, solid(300, 300, color.NRGBA{100, 100, 100, 255}))
	exif := append([]byte{0xFF, 0xE1, 0x00, 0x16}, append([]byte("Exif\x00\x00"), []byte("GPS-SECRETO-12345")[:14]...)...)
	withExif := append(append(append([]byte{}, src[:2]...), exif...), src[2:]...)
	p, err = processGroupPhoto(b64(withExif), "image/jpeg", 0)
	if err != nil {
		t.Fatalf("jpeg with exif: %+v", err)
	}
	if bytes.Contains(p.JPEG, []byte("Exif")) || bytes.Contains(p.JPEG, []byte("GPS-SECRETO")) {
		t.Fatal("EXIF metadata in final JPEG")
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
		{"empty mime", b64(okPNG), "", 0, "image_mime_unsupported"},
		{"png declarado jpeg", b64(okPNG), "image/jpeg", 0, "image_mime_mismatch"},
		{"jpeg declared png", b64(okJPEG), "image/png", 0, "image_mime_mismatch"},
		{"gif declared png", b64(gif), "image/png", 0, "image_mime_unsupported"},
		{"webp declared jpeg", b64(webp), "image/jpeg", 0, "image_mime_unsupported"},
		{"png animado", b64(apng), "image/png", 0, "image_mime_unsupported"},
		{"invalid base64", "isto não é base64!!", "image/png", 0, "image_base64_invalid"},
		{"empty base64", "", "image/png", 0, "image_base64_invalid"},
		{"not an image", b64([]byte("texto qualquer, sem bytes mágicos de imagem")), "image/png", 0, "image_decode_failed"},
		{"truncated jpeg", b64(okJPEG[:len(okJPEG)/2]), "image/jpeg", 0, "image_decode_failed"},
		{"bytes over the limit", b64(okPNG), "image/png", int64(len(okPNG) - 1), "image_too_large"},
		// the base64 size is checked BEFORE decoding: huge garbage → image_too_large, not base64_invalid
		{"base64 over the limit", strings.Repeat("!", 5000), "image/png", 1000, "image_too_large"},
		{"too small", b64(encPNG(t, solid(GroupPhotoMinSide-1, 300, color.White))), "image/png", 0, "image_dimensions"},
		{"side over the maximum", b64(pngHeaderOnly(GroupPhotoMaxSide+1, 100)), "image/png", 0, "image_dimensions"},
		// 7000×7000 = 49 MP: rejected from the header, without ever decoding (the file has no image data at all)
		{"decompression bomb", b64(pngHeaderOnly(7000, 7000)), "image/png", 0, "image_dimensions"},
	} {
		_, err := processGroupPhoto(c.b64, c.mime, c.max)
		if code(err) != "invalid_argument" || err.Rule != c.rule {
			t.Fatalf("%s: expected invalid_argument/%s, got %+v", c.name, c.rule, err)
		}
		if c.name == "png animado" && err.Extra["reason"] != "animated" {
			t.Fatalf("animated png: %+v", err.Extra)
		}
		if c.name == "png declarado jpeg" && (err.Extra["detected"] != "image/png" || err.Extra["declared"] != "image/jpeg") {
			t.Fatalf("mismatch: %+v", err.Extra)
		}
	}
	// the 7000×7000 header is valid for DecodeConfig (confirms the test exercises the limit and not a parsing error)
	if cfg, err := png.DecodeConfig(bytes.NewReader(pngHeaderOnly(7000, 7000))); err != nil || cfg.Width != 7000 {
		t.Fatalf("synthetic header: %+v %v", cfg, err)
	}
}

// ---------- service (guards) ----------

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
		t.Fatalf("client did not receive the processed JPEG: %v", e.fg.calls)
	}
	decodeOut(t, e.fg.photos[0])
	// audit: only sha256 and size; never bytes/base64
	var kind, sha, preview, outcome string
	var n int
	if err := e.db.QueryRow(`SELECT content_kind, content_sha256, bytes, content_preview, outcome FROM send_audit WHERE id=?`, res.AuditID).
		Scan(&kind, &sha, &n, &preview, &outcome); err != nil {
		t.Fatal(err)
	}
	if kind != GroupKindSetPhoto || sha != res.Image.SHA256 || n != res.Image.Bytes || outcome != "sent" || !strings.HasPrefix(preview, "[group photo: 640x640") {
		t.Fatalf("audit: %s %s %d %q %s", kind, sha, n, preview, outcome)
	}
	probe := r.ImageBase64[20:60]
	var leaked int
	_ = e.db.QueryRow(`SELECT (SELECT COUNT(*) FROM send_audit WHERE content_preview LIKE '%'||?||'%' OR targets LIKE '%'||?||'%')
		+ (SELECT COUNT(*) FROM outbox WHERE result_json LIKE '%'||?||'%')`, probe, probe, probe).Scan(&leaked)
	if leaked != 0 {
		t.Fatal("image base64 stored in the database")
	}

	// remove: SetGroupPhoto(nil)
	res, err = e.gs.Execute(ctx, photoReq(t, GroupKindRemovePhoto, nil, ""))
	if err != nil || res.Status != "done" || res.PictureID != "remove" || res.Image != nil {
		t.Fatalf("remove_photo: %+v %v", res, err)
	}
	if len(e.fg.photos) != 2 || e.fg.photos[1] != nil || e.fg.calls[1] != "photo:remove" {
		t.Fatalf("remove should call with nil: %v", e.fg.calls)
	}
	// image is not accepted in other operations
	rn := greq(GroupKindSetName)
	rn.Name, rn.ImageBase64, rn.ImageMime = "X", b64(img), "image/png"
	if _, err := e.gs.Execute(ctx, rn); code(err) != "invalid_argument" || err.Rule != "image_not_allowed" {
		t.Fatalf("image in set_name: %+v", err)
	}
	// invalid image: blocked and audited, without calling WhatsApp
	before := e.fg.n()
	if _, err := e.gs.Execute(ctx, photoReq(t, GroupKindSetPhoto, img, "image/jpeg")); code(err) != "invalid_argument" || err.Rule != "image_mime_mismatch" {
		t.Fatalf("mismatch: %+v", err)
	}
	if e.fg.n() != before || auditRows(t, e, `outcome='blocked' AND block_reason='invalid_argument:image_mime_mismatch' AND content_kind='group_set_photo'`) != 1 {
		t.Fatalf("invalid image: calls=%v", e.fg.calls)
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
	// owner is a member (per the archive): as with set_name, dry_run does not know whether the group is locked → passes with admin_check=archive
	if _, err := e.db.Exec(`INSERT INTO chat_participants(chat_id,jid,role) VALUES((SELECT id FROM chats WHERE jid=?),?,'member')`, group, ownPN); err != nil {
		t.Fatal(err)
	}
	if res, err := e.gs.Execute(ctx, r); err != nil || res.AdminCheck != "archive" {
		t.Fatalf("dry_run member: %+v %v", res, err)
	}
	// dry_run also validates the image
	bad := r
	bad.ImageMime = "image/png"
	if _, err := e.gs.Execute(ctx, bad); code(err) != "invalid_argument" || err.Rule != "image_mime_mismatch" {
		t.Fatalf("dry_run with invalid image: %+v", err)
	}
	if e.fg.n() != 0 || e.fg.stateCalls != 0 || auditRows(t, e, "1=1") != 0 {
		t.Fatalf("dry_run called WhatsApp or audited: %v state=%d", e.fg.calls, e.fg.stateCalls)
	}
}

func TestGroupPhotoGuards(t *testing.T) {
	ctx := context.Background()
	img := encPNG(t, solid(300, 300, color.NRGBA{1, 1, 1, 255}))
	// kill switch: both actions, also in dry_run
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
		t.Fatalf("kill switch did not block: %v", e.fg.calls)
	}
	// exclusion list (mcp_denied) on the group
	e = setupGroups(t)
	if _, err := e.db.Exec(`UPDATE chats SET mcp_denied=1 WHERE jid=?`, group); err != nil {
		t.Fatal(err)
	}
	for _, r := range []GroupRequest{photoReq(t, GroupKindSetPhoto, img, "image/png"), photoReq(t, GroupKindRemovePhoto, nil, "")} {
		if _, err := e.gs.Execute(ctx, r); code(err) != "chat_denied" {
			t.Fatalf("excluded group %s: %+v", r.Kind, err)
		}
	}
	// invalid / unknown group_jid; groups.enabled=false
	e = setupGroups(t)
	r := photoReq(t, GroupKindRemovePhoto, nil, "")
	r.GroupJID = known(1)
	if _, err := e.gs.Execute(ctx, r); code(err) != "invalid_argument" || err.Rule != "group_jid" {
		t.Fatalf("group_jid DM: %+v", err)
	}
	r.GroupJID = "120363000000000099@g.us"
	if _, err := e.gs.Execute(ctx, r); code(err) != "not_found" {
		t.Fatalf("unknown group: %+v", err)
	}
	e.gs.Cfg.Enabled = false
	if _, err := e.gs.Execute(ctx, photoReq(t, GroupKindRemovePhoto, nil, "")); code(err) != "disabled" {
		t.Fatalf("groups disabled: %+v", err)
	}
	e.gs.Cfg.Enabled = true
	// admin: locked group and owner without admin → not_group_admin; outside the group → not_in_group
	e.fg.state.Participants[0].IsAdmin = false
	e.fg.state.Locked = true
	for _, r := range []GroupRequest{photoReq(t, GroupKindSetPhoto, img, "image/png"), photoReq(t, GroupKindRemovePhoto, nil, "")} {
		if _, err := e.gs.Execute(ctx, r); code(err) != "not_group_admin" || err.Rule != "group_locked" {
			t.Fatalf("%s without admin: %+v", r.Kind, err)
		}
	}
	e.fg.state.Participants = e.fg.state.Participants[1:]
	if _, err := e.gs.Execute(ctx, photoReq(t, GroupKindSetPhoto, img, "image/png")); code(err) != "not_in_group" {
		t.Fatalf("not in the group: %+v", err)
	}
	if e.fg.n() != 0 {
		t.Fatalf("guards let calls reach WhatsApp: %v", e.fg.calls)
	}
	// unlocked group: a regular member may (same as set_name)
	e = setupGroups(t)
	e.fg.state.Participants[0].IsAdmin = false
	if _, err := e.gs.Execute(ctx, photoReq(t, GroupKindRemovePhoto, nil, "")); err != nil {
		t.Fatalf("unlocked group: %v", err)
	}
	// image rejected by WhatsApp → invalid_argument/invalid_image (does not trigger the automatic kill switch)
	e.fg.callErr = fmt.Errorf("%w: 406", wa.ErrGroupInvalidImage)
	for i := 0; i < 3; i++ {
		if _, err := e.gs.Execute(ctx, photoReq(t, GroupKindSetPhoto, img, "image/png")); code(err) != "invalid_argument" || err.Rule != "invalid_image" {
			t.Fatalf("invalid_image: %+v", err)
		}
	}
	if st, _ := e.ks.Get(ctx); st.State != "off" {
		t.Fatalf("kill switch triggered by image rejection: %+v", st)
	}
	if n := auditRows(t, e, `outcome='failed' AND block_reason='invalid_image' AND content_kind='group_set_photo'`); n != 3 {
		t.Fatalf("invalid_image audit = %d", n)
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
		t.Fatalf("1st: %+v %v", a, err)
	}
	b, err := e.gs.Execute(ctx, r)
	if err != nil || !b.Duplicate || b.AuditID != a.AuditID || b.PictureID != a.PictureID || b.Image == nil || b.Image.SHA256 != a.Image.SHA256 {
		t.Fatalf("repeat: %+v %v", b, err)
	}
	if e.fg.n() != 1 || auditRows(t, e, "1=1") != 1 {
		t.Fatalf("repeat called WhatsApp: %v", e.fg.calls)
	}
	// same id, different image → duplicate_request
	r2 := photoReq(t, GroupKindSetPhoto, imgB, "image/png")
	r2.ClientRequestID = "p-1"
	if _, err := e.gs.Execute(ctx, r2); code(err) != "duplicate_request" {
		t.Fatalf("different image: %+v", err)
	}
	// same id, different action → duplicate_request
	r3 := photoReq(t, GroupKindRemovePhoto, nil, "")
	r3.ClientRequestID = "p-1"
	if _, err := e.gs.Execute(ctx, r3); code(err) != "duplicate_request" {
		t.Fatalf("different action: %+v", err)
	}
	if e.fg.n() != 1 {
		t.Fatalf("conflicts reached WhatsApp: %v", e.fg.calls)
	}
}

func TestGroupPhotoLimits(t *testing.T) {
	ctx := context.Background()
	img := encPNG(t, solid(300, 300, color.NRGBA{5, 5, 5, 255}))
	e := setupGroups(t)
	e.gs.Cfg.Limits.PhotoPerHour = 2
	q0 := e.gs.quota(ctx)
	if q0.PhotoHourRemaining != 2 || q0.PhotoDayRemaining != 20 {
		t.Fatalf("initial quota: %+v", q0)
	}
	for _, r := range []GroupRequest{photoReq(t, GroupKindSetPhoto, img, "image/png"), photoReq(t, GroupKindRemovePhoto, nil, "")} {
		if _, err := e.gs.Execute(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	q := e.gs.quota(ctx)
	if q.PhotoHourRemaining != 0 || q.PhotoDayRemaining != 18 || q.OpsHourRemaining != q0.OpsHourRemaining-2 {
		t.Fatalf("quota after 2 (also counts towards general operations): %+v", q)
	}
	_, err := e.gs.Execute(ctx, photoReq(t, GroupKindSetPhoto, img, "image/png"))
	if code(err) != "rate_limited" || err.Rule != "group_photo_per_hour" || err.RetryAfter < 1 {
		t.Fatalf("photo/hour: %+v", err)
	}
	// other group operations still work
	rn := greq(GroupKindSetName)
	rn.Name = "Outro nome"
	if _, err := e.gs.Execute(ctx, rn); err != nil {
		t.Fatalf("set_name blocked by the photo limit: %v", err)
	}
	e.advance(time.Hour + time.Minute)
	if _, err := e.gs.Execute(ctx, photoReq(t, GroupKindRemovePhoto, nil, "")); err != nil {
		t.Fatalf("window reopened: %v", err)
	}
	// per day
	e = setupGroups(t)
	e.gs.Cfg.Limits.PhotoPerDay = 1
	if _, err := e.gs.Execute(ctx, photoReq(t, GroupKindRemovePhoto, nil, "")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.gs.Execute(ctx, photoReq(t, GroupKindRemovePhoto, nil, "")); code(err) != "rate_limited" || err.Rule != "group_photo_per_day" {
		t.Fatalf("photo/day: %+v", err)
	}
	// and the general operations limit also applies to photos
	e = setupGroups(t)
	e.gs.Cfg.Limits.OpsPerHour = 1
	if _, err := e.gs.Execute(ctx, rn); err != nil {
		t.Fatal(err)
	}
	if _, err := e.gs.Execute(ctx, photoReq(t, GroupKindRemovePhoto, nil, "")); code(err) != "rate_limited" || err.Rule != "group_ops_per_hour" {
		t.Fatalf("ops/hour with photo: %+v", err)
	}
	if rep := e.gs.Report(ctx); rep.Limits.PhotoPerHour != 5 || rep.Limits.PhotoPerDay != 20 {
		t.Fatalf("report: %+v", rep.Limits)
	}
}
