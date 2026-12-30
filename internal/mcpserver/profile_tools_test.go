package mcpserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/gif"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"wa-mcp/internal/send"
	"wa-mcp/internal/wa"
)

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func photoArgs(kv ...any) map[string]any {
	src := map[string]any{}
	for i := 0; i < len(kv); i += 2 {
		src[kv[i].(string)] = kv[i+1]
	}
	return map[string]any{"source": src}
}

func testPNGBytes(w, h int) []byte {
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, w, h)))
	return b.Bytes()
}

// upload inserts an upload already received, owned by keyID, and returns its id.
func (e *alEnv) upload(id, keyID string, data []byte) string {
	e.t.Helper()
	p := filepath.Join(e.dir, id)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		e.t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	if _, err := e.d.DB.Exec(`INSERT INTO uploads(upload_id,key_id,file_name,mime,expected_size,tmp_path,state,created_ts,expires_ts) VALUES(?,?,'a','image/jpeg',?,?,'uploaded',?,?)`,
		id, keyID, len(data), p, now, now+60_000); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *alEnv) uploadState(id string) string {
	return e.str(`SELECT state FROM uploads WHERE upload_id=?`, id)
}

func (e *alEnv) failsRule(code, rule, name string, args map[string]any) map[string]any {
	e.t.Helper()
	m, got := e.call(name, args)
	if det, _ := m["details"].(map[string]any); got != code || det["rule"] != rule {
		e.t.Fatalf("%s: want %s/%s, got %q %v", name, code, rule, got, m)
	}
	return m
}

func TestSetProfilePhotoSources(t *testing.T) {
	e := newAlEnv(t, true)
	// base64
	out := e.ok("set_profile_photo", photoArgs("base64", b64(testPNGBytes(900, 600)), "mime", "image/png"))
	im := out["image"].(map[string]any)
	if out["status"] != "done" || out["picture_id"] != "1700000001" || im["width"] != 600.0 || im["height"] != 600.0 {
		t.Fatalf("base64: %v", out)
	}
	// upload: consumed only by a real change
	up := e.upload("up_mine", "k_test", testJPEG())
	dry := photoArgs("upload_id", up)
	dry["dry_run"] = true
	if out := e.ok("set_profile_photo", dry); out["status"] != "would_apply" || out["dry_run"] != true || out["image"] == nil || e.uploadState(up) != "uploaded" || e.fw.count() != 1 {
		t.Fatalf("dry_run: %v %v", out, e.fw.effects)
	}
	e.fw.profileErr = errors.New("x")
	e.fails("internal", "set_profile_photo", photoArgs("upload_id", up))
	if e.uploadState(up) != "uploaded" {
		t.Fatal("a failed change consumed the upload")
	}
	e.fw.profileErr = nil
	e.ok("set_profile_photo", photoArgs("upload_id", up))
	if e.uploadState(up) != "used" {
		t.Fatal("upload not consumed")
	}
	e.fails("media_unavailable", "set_profile_photo", photoArgs("upload_id", up))
	// an upload of another key does not exist for this one
	other := e.upload("up_other", "k_other", testJPEG())
	e.fails("not_found", "set_profile_photo", photoArgs("upload_id", other))
	// url: the SSRF guards of send_media
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain") // ignored: the content decides
		_, _ = w.Write(testJPEG())
	}))
	defer srv.Close()
	n := e.fw.count()
	for _, u := range []string{srv.URL, strings.Replace(srv.URL, "http:", "https:", 1), "https://169.254.169.254/x", "https://10.0.0.1/x", "file:///etc/passwd"} {
		e.fails("invalid_argument", "set_profile_photo", photoArgs("url", u))
	}
	if e.fw.count() != n {
		t.Fatalf("refused url reached WhatsApp: %v", e.fw.effects)
	}
	e.d.Send.Fetch = &send.Fetcher{MaxBytes: 1 << 20, Timeout: 5 * time.Second, AllowHTTP: true, AllowPrivate: true}
	e.ok("set_profile_photo", photoArgs("url", srv.URL+"/a.jpg?token=url-secret"))
	if e.str(`SELECT COUNT(*) FROM tool_calls WHERE args_redacted LIKE '%url-secret%'`) != "0" {
		t.Fatal("query string of the url in tool_calls")
	}
	for _, x := range e.fw.effects {
		if x != "profile:photo:true" {
			t.Fatalf("not a JPEG or not the own photo: %v", e.fw.effects)
		}
	}
}

func TestSetProfilePhotoValidation(t *testing.T) {
	e := newAlEnv(t, false)
	var g bytes.Buffer
	if err := gif.Encode(&g, image.NewRGBA(image.Rect(0, 0, 80, 80)), nil); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		rule, mime string
		data       []byte
	}{
		{"image_mime_mismatch", "image/png", testJPEG()},
		{"image_mime_unsupported", "image/gif", g.Bytes()},
		{"image_decode_failed", "image/jpeg", []byte("<html>not an image</html>")},
		{"image_decode_failed", "image/png", testPNGBytes(80, 80)[:60]},
		{"image_dimensions", "image/png", testPNGBytes(63, 80)},
		{"image_dimensions", "image/png", testPNGBytes(8001, 64)},
	} {
		e.failsRule("invalid_argument", c.rule, "set_profile_photo", photoArgs("base64", b64(c.data), "mime", c.mime))
	}
	// real content also decides for uploads (declared as image/jpeg)
	e.failsRule("invalid_argument", "image_mime_unsupported", "set_profile_photo", photoArgs("upload_id", e.upload("up_gif", "k_test", g.Bytes())))
	e.failsRule("invalid_argument", "image_too_large", "set_profile_photo",
		photoArgs("upload_id", e.upload("up_big", "k_test", append(testJPEG(), make([]byte, send.ProfilePhotoMaxBytes)...))))
	img := b64(testJPEG())
	e.fails("invalid_argument", "set_profile_photo", photoArgs())
	e.fails("invalid_argument", "set_profile_photo", photoArgs("base64", img)) // no mime
	e.fails("invalid_argument", "set_profile_photo", photoArgs("base64", "@@@", "mime", "image/jpeg"))
	e.fails("invalid_argument", "set_profile_photo", photoArgs("base64", img, "mime", "image/jpeg", "url", "https://example.com/a.jpg"))
	e.fails("media_too_large", "set_profile_photo", photoArgs("base64", strings.Repeat("A", 3<<20), "mime", "image/jpeg"))
	if e.fw.count() != 0 {
		t.Fatalf("reached WhatsApp: %v", e.fw.effects)
	}
	if e.str(`SELECT COUNT(*) FROM send_audit WHERE outcome='blocked' AND content_kind='profile_set_photo'`) != "8" {
		t.Fatal("refused images are audited")
	}
}

func TestSetProfileNameAndStatus(t *testing.T) {
	e := newAlEnv(t, true)
	if out := e.ok("set_profile_name", map[string]any{"name": "  " + strings.Repeat("é", 25) + " "}); out["announced"] != true || out["action"] != "profile_set_name" {
		t.Fatalf("name: %v", out)
	}
	e.ok("set_profile_status", map[string]any{"text": strings.Repeat("ã", 138) + "👍"})
	want := []string{"profile:name:" + strings.Repeat("é", 25), "profile:status:" + strings.Repeat("ã", 138) + "👍"}
	if strings.Join(e.fw.effects, "|") != strings.Join(want, "|") {
		t.Fatalf("effects: %v", e.fw.effects)
	}
	for _, bad := range []string{"", "   ", strings.Repeat("a", 26), "a\nb", "a\x00b", "\u200b", "a\u2028b"} {
		e.failsRule("invalid_argument", "name", "set_profile_name", map[string]any{"name": bad})
	}
	for _, bad := range []string{"", " \n ", strings.Repeat("a", 140), "a\x07b"} {
		e.failsRule("invalid_argument", "text", "set_profile_status", map[string]any{"text": bad})
	}
	if e.fw.count() != 2 {
		t.Fatalf("invalid text reached WhatsApp: %v", e.fw.effects)
	}
}

func TestProfileAuditHasNoImageContent(t *testing.T) {
	e := newAlEnv(t, false)
	img := b64(testJPEG())
	id := e.ok("set_profile_photo", photoArgs("base64", img, "mime", "image/jpeg"))["audit_id"]
	e.ok("set_profile_name", map[string]any{"name": "Private Name"})
	if got := e.str(`SELECT tool||'|'||key_id||'|'||to_jid||'|'||content_kind||'|'||outcome||'|'||length(content_sha256) FROM send_audit WHERE id=?`, id); got != "set_profile_photo|k_test|"+alOwn+"|profile_set_photo|sent|64" {
		t.Fatalf("audit: %s", got)
	}
	if e.str(`SELECT COUNT(*) FROM tool_calls WHERE ok=1 AND tool LIKE 'set_profile_%'`) != "2" {
		t.Fatal("tool_calls")
	}
	probe := "%" + img[:40] + "%"
	if e.str(`SELECT (SELECT COUNT(*) FROM tool_calls WHERE args_redacted LIKE ?1 OR args_redacted LIKE '%Private Name%') + (SELECT COUNT(*) FROM send_audit WHERE content_preview LIKE ?1)`, probe) != "0" {
		t.Fatal("content in the audit")
	}
	// the same redaction covers every tool with a source object
	e.ok("send_media", guardArgs()["send_media"])
	if e.str(`SELECT COUNT(*) FROM tool_calls WHERE args_redacted LIKE ?`, probe) != "0" {
		t.Fatal("send_media: base64 in tool_calls")
	}
	// visible in get_audit_log, and out of the message quota
	if n := len(e.ok("get_audit_log", map[string]any{"tool": "set_profile_photo"})["entries"].([]any)); n != 1 {
		t.Fatalf("get_audit_log: %d", n)
	}
	if u := e.ok("get_send_quota", nil)["usage"].(map[string]any); u["global_per_hour"] != 1.0 { // send_media only
		t.Fatalf("usage: %v", u)
	}
}

func TestProfileRateLimit(t *testing.T) {
	e := newAlEnv(t, true)
	now := time.Now().Truncate(time.Millisecond)
	e.d.Send.Svc.Now = func() time.Time { return now }
	name, dry := map[string]any{"name": "Example"}, map[string]any{"name": "Example", "dry_run": true}
	for i := 0; i < 10; i++ { // neither dry runs nor refused calls count
		if q := e.ok("set_profile_name", dry)["quota"].(map[string]any); q["hour_remaining"] != 5.0 || q["day_remaining"] != 10.0 {
			t.Fatalf("quota: %v", q)
		}
		e.fails("invalid_argument", "set_profile_name", map[string]any{"name": ""})
	}
	if e.str(`SELECT COUNT(*) FROM send_audit WHERE outcome != 'blocked'`) != "0" {
		t.Fatal("dry run audited as a change")
	}
	hour := func() {
		t.Helper()
		e.ok("set_profile_photo", guardArgs()["set_profile_photo"]) // the three tools share the limit
		e.ok("set_profile_status", guardArgs()["set_profile_status"])
		e.ok("set_profile_name", name)
		e.fw.profileErr = errors.New("info query timed out") // may have changed the profile: counts
		if m := e.failsRule("internal", "timeout", "set_profile_name", name); m["details"].(map[string]any)["may_have_changed"] != true {
			t.Fatalf("timeout: %v", m)
		}
		e.fw.profileErr = nil
		if q := e.ok("set_profile_name", name)["quota"].(map[string]any); q["hour_remaining"] != 0.0 {
			t.Fatalf("quota: %v", q)
		}
	}
	hour()
	n := e.fw.count()
	if m := e.failsRule("rate_limited", "profile_per_hour", "set_profile_name", name); m["retry_after_s"] != 3600.0 {
		t.Fatalf("retry: %v", m)
	}
	e.failsRule("rate_limited", "profile_per_hour", "set_profile_name", dry)
	now = now.Add(61 * time.Minute)
	hour()
	now = now.Add(61 * time.Minute)
	e.failsRule("rate_limited", "profile_per_day", "set_profile_status", guardArgs()["set_profile_status"])
	if e.fw.count() != 2*n {
		t.Fatalf("limited calls reached WhatsApp: %v", e.fw.effects)
	}
	now = now.Add(24 * time.Hour)
	e.ok("set_profile_name", name)
}

func TestProfileGuardsAndFailures(t *testing.T) {
	e := newAlEnv(t, false)
	name := guardArgs()["set_profile_name"]
	for i := 0; i < 4; i++ {
		e.fw.profileErr = []error{wa.ErrProfileRejected, wa.ErrProfilePicInvalidImage, wa.ErrProfilePicNotConnected, errors.New("boom secret-detail")}[i]
		m, code := e.call("set_profile_name", name)
		want := []string{"invalid_argument", "invalid_argument", "not_connected", "internal"}[i]
		if code != want || strings.Contains(m["message"].(string), "secret-detail") {
			t.Fatalf("failure %d: %q %v", i, code, m)
		}
	}
	// profile failures never stop the messages
	if st, _ := e.d.KS.Get(context.Background()); st.State != "off" || e.str(`SELECT COUNT(*) FROM send_audit WHERE outcome='failed'`) != "4" {
		t.Fatalf("kill switch: %+v", st)
	}
	n := e.fw.count()
	e.d.Send.Svc.Cfg.Enabled = false
	e.failsRule("disabled", "send_disabled", "set_profile_name", name)
	e.d.Send.Svc.Cfg.Enabled = true
	if _, err := e.d.KS.Engage(context.Background(), "read_only", "test", "cli"); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"set_profile_photo", "set_profile_name", "set_profile_status"} {
		e.fails("kill_switch_active", tool, guardArgs()[tool])
	}
	if e.fw.count() != n {
		t.Fatalf("blocked calls reached WhatsApp: %v", e.fw.effects)
	}
}
