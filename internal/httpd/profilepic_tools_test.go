package httpd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"testing"

	"wa-mcp/internal/profilepic"
	"wa-mcp/internal/wa"
)

// get_profile_picture through the real MCP client. Fake data only; WhatsApp and the CDN are fakes
// (fakePic + fake RoundTripper behind the real Fetcher, with all SSRF guards): no network.

const (
	picPN       = "5511999990000@s.whatsapp.net"
	picLIDHid   = "111111111111111@lid" // hidden photo (unauthorized)
	picNotSet   = "5511999990001@s.whatsapp.net"
	picNilInfo  = "5511999990004@s.whatsapp.net"
	picBig      = "5511999990005@s.whatsapp.net" // high resolution above the inline limit
	picEvilURL  = "5511999990006@s.whatsapp.net" // the "server" returns a URL outside the allowlist
	picGroup    = "grupoA@g.us"
	picDeniedPN = "5511999990009@s.whatsapp.net"
	picDeniedLD = "222222222222222@lid" // same person as picDeniedPN (lid_pn_map)
	picDeniedGr = "grupoB@g.us"
)

type picReq struct {
	jid     string
	preview bool
}

type fakePic struct {
	mu      sync.Mutex
	calls   []picReq
	offline bool
}

func (f *fakePic) IsConnected() bool { f.mu.Lock(); defer f.mu.Unlock(); return !f.offline }
func (f *fakePic) GetProfilePicture(ctx context.Context, jid string, preview bool) (*wa.ProfilePictureInfo, error) {
	f.mu.Lock()
	f.calls = append(f.calls, picReq{jid, preview})
	f.mu.Unlock()
	switch jid {
	case picNotSet:
		return nil, wa.ErrProfilePicNotSet
	case picLIDHid:
		return nil, wa.ErrProfilePicUnauthorized
	case picNilInfo:
		return nil, nil
	case picEvilURL:
		return &wa.ProfilePictureInfo{URL: "https://evilwhatsapp.net/x.jpg", ID: "1"}, nil
	}
	name := "small"
	if jid == picBig && !preview {
		name = "big"
	} else if preview {
		name = "preview"
	}
	return &wa.ProfilePictureInfo{URL: "https://pps.whatsapp.net/v/t61.24694-24/" + name + ".jpg?oh=segredo&oe=1", ID: "1700000000", Type: "image"}, nil
}

func (f *fakePic) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.calls) }
func (f *fakePic) last() picReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[len(f.calls)-1]
}

// picPNG: deterministic pseudo-random noise (poorly compressible), generated in code.
func picPNG(w, h int, seed uint64) []byte {
	r := rand.New(rand.NewPCG(seed, 42))
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.NRGBA{uint8(r.UintN(256)), uint8(r.UintN(256)), uint8(r.UintN(256)), 255})
		}
	}
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return b.Bytes()
}

var (
	picSmall   = picPNG(32, 32, 1)
	picPreview = picPNG(8, 8, 2)
	picLarge   = picPNG(500, 500, 3) // > 512 KiB (poorly compressible noise), < 5 MiB
)

type cdnRT struct{}

func (cdnRT) RoundTrip(r *http.Request) (*http.Response, error) {
	var b []byte
	switch {
	case r.URL.Host != "pps.whatsapp.net":
		return nil, errors.New("unexpected host")
	case strings.HasSuffix(r.URL.Path, "/big.jpg"):
		b = picLarge
	case strings.HasSuffix(r.URL.Path, "/preview.jpg"):
		b = picPreview
	default:
		b = picSmall
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"image/jpeg"}}, Body: io.NopCloser(bytes.NewReader(b)), ContentLength: int64(len(b)), Request: r}, nil
}

func newTestProfilePic(t *testing.T, f *fakePic) *profilepic.Service {
	t.Helper()
	return &profilepic.Service{Client: f, Fetcher: &profilepic.Fetcher{Transport: cdnRT{}}, InlineMax: 512 << 10, Log: slog.New(slog.DiscardHandler)}
}

func seedPicDenied(t *testing.T, e *env) {
	t.Helper()
	for _, q := range []string{
		`INSERT INTO identities(id,display_name,is_me,created_ts,updated_ts) VALUES(90,'Pessoa Excluida',0,0,0)`,
		`INSERT INTO jids(jid,identity_id,kind,first_seen_ts,last_seen_ts) VALUES('` + picDeniedPN + `',90,'pn',0,0),('` + picDeniedLD + `',90,'lid',0,0),('` + picDeniedGr + `',NULL,'group',0,0)`,
		`INSERT INTO lid_pn_map(lid_jid,pn_jid,source,observed_ts) VALUES('` + picDeniedLD + `','` + picDeniedPN + `','message',0)`,
		`INSERT INTO chats(id,jid,type,name,last_message_ts,updated_ts,mcp_denied) VALUES(90,'` + picDeniedPN + `','dm',NULL,0,0,1),(91,'` + picDeniedGr + `','group','Grupo B',0,0,1)`,
	} {
		if _, err := e.pub.DB.Exec(q); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
}

func TestProfilePictureTool(t *testing.T) {
	e, _ := setupSend(t)
	seedPicDenied(t, e)
	fp := e.pic
	ctx := context.Background()
	if len(picLarge) <= 512<<10 || len(picLarge) > profilepic.MaxImageBytes {
		t.Fatalf("large test image has %d bytes", len(picLarge))
	}

	// without the read scope → forbidden and nothing reaches WhatsApp
	tokNo, _, _ := e.keys.Create(ctx, "no-read", []string{"media send"}, 0)
	sn, err := connect(t, e, tokNo)
	if err != nil {
		t.Fatal(err)
	}
	defer sn.Close()
	if _, code := call(t, sn, "get_profile_picture", map[string]any{"jid": picPN}); code != "forbidden" || fp.count() != 0 {
		t.Fatalf("without scope: %q", code)
	}

	tok, _, _ := e.keys.Create(ctx, "agent", []string{"read"}, 0)
	s, err := connect(t, e, tok)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// contact by jid, high resolution
	o, code := call(t, s, "get_profile_picture", map[string]any{"jid": picPN})
	img, _ := base64.StdEncoding.DecodeString(stringOf(o["image_base64"]))
	sum := sha256.Sum256(picSmall)
	if code != "" || o["has_picture"] != true || o["jid"] != picPN || o["preview"] != false || o["cached"] != false || o["mime"] != "image/png" ||
		o["picture_id"] != "1700000000" || o["size_bytes"] != float64(len(picSmall)) || o["sha256"] != hex.EncodeToString(sum[:]) || !bytes.Equal(img, picSmall) ||
		o["notice"] == nil || o["reason"] != nil {
		t.Fatalf("contact: %q %v", code, keysOf(o))
	}
	if fp.last() != (picReq{picPN, false}) {
		t.Fatalf("call: %v", fp.last())
	}
	raw, _ := json.Marshal(o)
	for _, bad := range []string{"https://", "pps.whatsapp.net", "segredo", "direct_path", "\"url\""} {
		if strings.Contains(string(raw), bad) {
			t.Fatalf("response exposes %q", bad)
		}
	}
	// cache hit
	n := fp.count()
	if o, code = call(t, s, "get_profile_picture", map[string]any{"jid": picPN}); code != "" || o["cached"] != true || fp.count() != n {
		t.Fatalf("cache: %q %v", code, o["cached"])
	}
	// preview=true (different key; parameter passed through)
	o, code = call(t, s, "get_profile_picture", map[string]any{"jid": picPN, "preview": true})
	img, _ = base64.StdEncoding.DecodeString(stringOf(o["image_base64"]))
	if code != "" || o["preview"] != true || o["cached"] != false || !bytes.Equal(img, picPreview) || fp.last() != (picReq{picPN, true}) {
		t.Fatalf("preview: %q %v", code, fp.last())
	}
	// group
	if o, code = call(t, s, "get_profile_picture", map[string]any{"jid": picGroup}); code != "" || o["has_picture"] != true || fp.last() != (picReq{picGroup, false}) {
		t.Fatalf("group: %q %v", code, o)
	}
	// phone: E.164 and digits only → PN JID
	if o, code = call(t, s, "get_profile_picture", map[string]any{"phone": "+5511999990002"}); code != "" || o["jid"] != "5511999990002@s.whatsapp.net" ||
		fp.last() != (picReq{"5511999990002@s.whatsapp.net", false}) {
		t.Fatalf("phone E.164: %q %v", code, o["jid"])
	}
	if o, code = call(t, s, "get_profile_picture", map[string]any{"phone": "5511999990003", "preview": true}); code != "" || o["jid"] != "5511999990003@s.whatsapp.net" ||
		fp.last() != (picReq{"5511999990003@s.whatsapp.net", true}) {
		t.Fatalf("phone digits: %q %v", code, o["jid"])
	}
	// no photo / hidden / nil info: has_picture=false, no MCP error
	for jid, reason := range map[string]string{picNotSet: "not_set", picLIDHid: "unauthorized", picNilInfo: "not_set"} {
		o, code = call(t, s, "get_profile_picture", map[string]any{"jid": jid})
		if code != "" || o["has_picture"] != false || o["reason"] != reason || o["image_base64"] != nil || o["mime"] != nil || o["jid"] != jid {
			t.Fatalf("%s: %q %v", jid, code, o)
		}
		if o, _ = call(t, s, "get_profile_picture", map[string]any{"jid": jid}); o["cached"] != true || o["reason"] != reason {
			t.Fatalf("%s not cached: %v", jid, o)
		}
	}
	// above the inline limit → media_too_large with hint preview=true; the thumbnail passes
	o, code = call(t, s, "get_profile_picture", map[string]any{"jid": picBig})
	det, _ := o["details"].(map[string]any)
	if code != "media_too_large" || det["hint"] != "preview=true" || det["max_bytes"] != float64(512<<10) || det["size_bytes"] != float64(len(picLarge)) {
		t.Fatalf("too_large: %q %v", code, o)
	}
	if o, code = call(t, s, "get_profile_picture", map[string]any{"jid": picBig, "preview": true}); code != "" || o["has_picture"] != true {
		t.Fatalf("too_large preview: %q", code)
	}
	// URL outside the allowlist coming from the "server": refused before any request
	if o, code = call(t, s, "get_profile_picture", map[string]any{"jid": picEvilURL}); code != "media_unavailable" {
		t.Fatalf("SSRF: %q %v", code, o)
	}

	// validation: nothing reaches WhatsApp
	n = fp.count()
	for _, args := range []map[string]any{
		{},
		{"preview": true},
		{"jid": picPN, "phone": "+5511999990000"},
		{"jid": "nome do contacto"},
		{"jid": "Maria"},
		{"jid": "status@broadcast"},
		{"jid": "123456@newsletter"},
		{"jid": "5511999990000:3@s.whatsapp.net"},
		{"jid": "@s.whatsapp.net"},
		{"phone": "abc"},
		{"phone": "+0123456789"},
		{"phone": "+55"},
		{"phone": "+55 11 99999-0000"},
	} {
		if _, code := call(t, s, "get_profile_picture", args); code != "invalid_argument" {
			t.Fatalf("%v: %q", args, code)
		}
	}
	// exclusion list: PN, the same person via LID, the phone and the group
	for _, args := range []map[string]any{{"jid": picDeniedPN}, {"jid": picDeniedLD}, {"phone": "+5511999990009"}, {"jid": picDeniedGr, "preview": true}} {
		if _, code := call(t, s, "get_profile_picture", args); code != "chat_denied" {
			t.Fatalf("%v: %q", args, code)
		}
	}
	if fp.count() != n {
		t.Fatalf("validation/exclusion reached WhatsApp: %v", fp.calls[n:])
	}
	// a chat excluded after being cached is no longer served
	if _, err := e.pub.DB.Exec(`INSERT INTO jids(jid,identity_id,kind,first_seen_ts,last_seen_ts) VALUES('` + picPN + `',NULL,'pn',0,0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pub.DB.Exec(`INSERT INTO chats(jid,type,last_message_ts,updated_ts,mcp_denied) VALUES('` + picPN + `','dm',0,0,1)`); err != nil {
		t.Fatal(err)
	}
	if _, code := call(t, s, "get_profile_picture", map[string]any{"jid": picPN}); code != "chat_denied" {
		t.Fatalf("cache served excluded chat: %q", code)
	}

	// kill switch: read_only still allows reads; halt blocks
	e.pub.DB.Exec(`UPDATE kill_switch SET state='read_only' WHERE id=1`)
	if _, code := call(t, s, "get_profile_picture", map[string]any{"jid": picGroup}); code != "" {
		t.Fatalf("read_only: %q", code)
	}
	e.pub.DB.Exec(`UPDATE kill_switch SET state='halt' WHERE id=1`)
	n = fp.count()
	o, code = call(t, s, "get_profile_picture", map[string]any{"jid": "5511999990007@s.whatsapp.net"})
	if det, _ := o["details"].(map[string]any); code != "kill_switch_active" || det["state"] != "halt" || fp.count() != n {
		t.Fatalf("halt: %q %v", code, o)
	}
	e.pub.DB.Exec(`UPDATE kill_switch SET state='off' WHERE id=1`)

	// offline → not_connected (cache keeps serving)
	fp.mu.Lock()
	fp.offline = true
	fp.mu.Unlock()
	if _, code := call(t, s, "get_profile_picture", map[string]any{"jid": "5511999990008@s.whatsapp.net"}); code != "not_connected" {
		t.Fatalf("offline: %q", code)
	}
	if o, code := call(t, s, "get_profile_picture", map[string]any{"jid": picGroup}); code != "" || o["cached"] != true {
		t.Fatalf("offline + cache: %q", code)
	}
	fp.mu.Lock()
	fp.offline = false
	fp.mu.Unlock()

	// audit in tool_calls, without base64
	var calls int
	_ = e.pub.DB.QueryRow(`SELECT COUNT(*) FROM tool_calls WHERE tool='get_profile_picture'`).Scan(&calls)
	var leaked int
	_ = e.pub.DB.QueryRow(`SELECT COUNT(*) FROM tool_calls WHERE args_redacted LIKE '%base64%' OR args_redacted LIKE '%https%'`).Scan(&leaked)
	if calls == 0 || leaked != 0 {
		t.Fatalf("tool_calls: %d %d", calls, leaked)
	}
}

func TestProfilePictureRateLimit(t *testing.T) {
	e, _ := setupSend(t)
	e.deps.ProfilePic.PerHour = 2
	fp := e.pic
	ctx := context.Background()
	tok, _, _ := e.keys.Create(ctx, "agent", []string{"read"}, 0)
	s, err := connect(t, e, tok)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, j := range []string{"5511999990010@s.whatsapp.net", "5511999990011@s.whatsapp.net"} {
		if _, code := call(t, s, "get_profile_picture", map[string]any{"jid": j}); code != "" {
			t.Fatal(code)
		}
	}
	// hits do not count
	if o, code := call(t, s, "get_profile_picture", map[string]any{"jid": "5511999990010@s.whatsapp.net"}); code != "" || o["cached"] != true {
		t.Fatalf("hit: %q", code)
	}
	o, code := call(t, s, "get_profile_picture", map[string]any{"jid": "5511999990012@s.whatsapp.net"})
	det, _ := o["details"].(map[string]any)
	ra, _ := o["retry_after_s"].(float64)
	if code != "rate_limited" || ra <= 0 || det["rule"] != "profile_picture_per_hour" || fp.count() != 2 {
		t.Fatalf("limit: %q %v calls=%d", code, o, fp.count())
	}
}

// Without a photo client (e.g. stub mode) the tool does not exist.
func TestProfilePictureNotRegisteredWithoutClient(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	tok, _, _ := e.keys.Create(ctx, "agent", []string{"read"}, 0)
	s, err := connect(t, e, tok)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tl, err := s.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range tl.Tools {
		if x.Name == "get_profile_picture" {
			t.Fatal("registered without client")
		}
	}
}

func stringOf(v any) string { s, _ := v.(string); return s }

func keysOf(m map[string]any) []string {
	var out []string
	for k, v := range m {
		if k == "image_base64" {
			continue
		}
		out = append(out, k+"="+strings.TrimSpace(strings.ReplaceAll(stringOfAny(v), "\n", "")))
	}
	return out
}

func stringOfAny(v any) string { b, _ := json.Marshal(v); return string(b) }
