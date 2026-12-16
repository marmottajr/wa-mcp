package httpd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"wa-mcp/internal/auth"
	"wa-mcp/internal/contract"
	"wa-mcp/internal/killswitch"
	"wa-mcp/internal/mcpserver"
	"wa-mcp/internal/signedurl"
	"wa-mcp/internal/state"
	"wa-mcp/internal/store/sqlite"
)

type env struct {
	ts     *httptest.Server
	keys   *auth.Store
	signer *signedurl.Signer
	pub    *Public
	dir    string
	deps   *mcpserver.Deps
	pic    *fakePic // get_profile_picture (profilepic_tools_test.go); only in setupSend
}

func setup(t *testing.T) *env {
	dir := t.TempDir()
	db, err := sqlite.OpenArchive(filepath.Join(dir, "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sqlite.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	keys := &auth.Store{DB: db, Pepper: []byte(strings.Repeat("p", 32))}
	sg := &signedurl.Signer{Key: []byte(strings.Repeat("s", 32))}
	st := state.New("teste")
	st.SetState("stub")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	deps := &mcpserver.Deps{DB: db, State: st, KS: &killswitch.KS{DB: db}, Log: log}
	p := &Public{DB: db, Keys: keys, Fails: auth.NewFailLimiter(10), Signer: sg, MCP: mcpserver.New(deps), Log: log,
		MediaDir: filepath.Join(dir, "media"), UploadsDir: filepath.Join(dir, "uploads"), ProxyHdr: "CF-Connecting-IP", MaxMCPBody: 4 << 20}
	ts := httptest.NewServer(p.Handler())
	t.Cleanup(ts.Close)
	return &env{ts: ts, keys: keys, signer: sg, pub: p, dir: dir, deps: deps}
}

type hdrRT struct {
	tok string
	ip  string
}

func (h hdrRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if h.tok != "" {
		r.Header.Set("Authorization", "Bearer "+h.tok)
	}
	if h.ip != "" {
		r.Header.Set("CF-Connecting-IP", h.ip)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func connect(t *testing.T, e *env, tok string) (*mcp.ClientSession, error) {
	c := mcp.NewClient(&mcp.Implementation{Name: "agent-test", Version: "1"}, nil)
	return c.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: e.ts.URL + "/mcp", HTTPClient: &http.Client{Transport: hdrRT{tok: tok, ip: "203.0.113.7"}}}, nil)
}

func rawPost(t *testing.T, e *env, tok string) int {
	req, _ := http.NewRequest("POST", e.ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	return r.StatusCode
}

// Contract test: real go-sdk client over httptest (Stage 0).
func TestMCPContract(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	tok, k, _ := e.keys.Create(ctx, "agent", []string{"read media send admin_read"}, 90)
	s, err := connect(t, e, tok)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !strings.Contains(s.InitializeResult().Instructions, contract.UntrustedNotice) {
		t.Fatal("instructions missing untrusted notice")
	}
	tl, err := s.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tl.Tools) == 0 {
		t.Fatal("no tools")
	}
	for _, tool := range tl.Tools {
		if !strings.Contains(tool.Description, contract.UntrustedNotice) {
			t.Fatalf("%s: description missing untrusted_content notice", tool.Name)
		}
	}
	res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "get_connection_status"})
	if err != nil || res.IsError {
		t.Fatalf("get_connection_status: %v %+v", err, res)
	}
	b, _ := json.Marshal(res.StructuredContent)
	var out mcpserver.StatusOut
	json.Unmarshal(b, &out)
	if out.State != "stub" || out.KillSwitch.State != "off" {
		t.Fatalf("unexpected state %s", b)
	}
	// tool_calls recorded with key_id
	var n int
	e.pub.DB.QueryRow(`SELECT count(*) FROM tool_calls WHERE key_id=? AND tool='get_connection_status' AND ok=1`, k.KeyID).Scan(&n)
	if n != 1 {
		t.Fatalf("tool_calls=%d", n)
	}
	// without read scope → forbidden
	tok2, _, _ := e.keys.Create(ctx, "send-only", []string{"send"}, 0)
	s2, err := connect(t, e, tok2)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	res2, _ := s2.CallTool(ctx, &mcp.CallToolParams{Name: "get_connection_status"})
	if res2 == nil || !res2.IsError {
		t.Fatal("should be forbidden")
	}
}

func TestMCPAuth401AndRevocation(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	tok, k, _ := e.keys.Create(ctx, "agent", []string{"read"}, 90)
	if c := rawPost(t, e, ""); c != 401 {
		t.Fatalf("without key: %d", c)
	}
	if c := rawPost(t, e, "wamcp_k_00000000_"+strings.Repeat("A", 43)); c != 401 {
		t.Fatalf("wrong key: %d", c)
	}
	if c := rawPost(t, e, tok); c != 200 {
		t.Fatalf("valid key: %d", c)
	}
	start := time.Now()
	e.keys.Revoke(ctx, k.KeyID, "teste")
	if c := rawPost(t, e, tok); c != 401 {
		t.Fatalf("revoked: %d", c)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("revocation too slow")
	}
	// expired
	tokE, _, _ := e.keys.Create(ctx, "exp", []string{"read"}, 0)
	e.pub.DB.Exec(`UPDATE api_keys SET expires_ts=1 WHERE name='exp'`)
	if c := rawPost(t, e, tokE); c != 401 {
		t.Fatalf("expired: %d", c)
	}
	// browser Origin
	req, _ := http.NewRequest("POST", e.ts.URL+"/mcp", strings.NewReader(`{}`))
	req.Header.Set("Origin", "https://evil.example")
	r, _ := http.DefaultClient.Do(req)
	if r.StatusCode != 403 {
		t.Fatalf("origin: %d", r.StatusCode)
	}
	// unknown path → 404
	r, _ = http.Get(e.ts.URL + "/admin")
	if r.StatusCode != 404 {
		t.Fatal("expected 404")
	}
}

func TestBruteForceBlock(t *testing.T) {
	e := setup(t)
	for i := 0; i < 11; i++ {
		rawPost(t, e, "lixo")
	}
	if c := rawPost(t, e, "lixo"); c != 429 {
		t.Fatalf("expected 429, %d", c)
	}
}

func writeCAS(t *testing.T, dir string, content []byte) string {
	sum := sha256.Sum256(content)
	sha := hex.EncodeToString(sum[:])
	p := filepath.Join(dir, sha[:2], sha[2:4], sha+".pdf")
	os.MkdirAll(filepath.Dir(p), 0o750)
	os.WriteFile(p, content, 0o440)
	return sha
}

func TestSignedMedia(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	_, k, _ := e.keys.Create(ctx, "agent", []string{"media"}, 0)
	content := []byte(strings.Repeat("0123456789", 1000))
	sha := writeCAS(t, e.pub.MediaDir, content)
	tok, _, _ := e.signer.Sign(signedurl.Claims{Kind: "m", KeyID: k.KeyID, Ref: sha}, time.Minute)
	r, _ := http.Get(e.ts.URL + "/m/" + tok)
	b, _ := io.ReadAll(r.Body)
	if r.StatusCode != 200 || len(b) != len(content) || r.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("download %d %d", r.StatusCode, len(b))
	}
	// Range
	req, _ := http.NewRequest("GET", e.ts.URL+"/m/"+tok, nil)
	req.Header.Set("Range", "bytes=10-19")
	r, _ = http.DefaultClient.Do(req)
	b, _ = io.ReadAll(r.Body)
	if r.StatusCode != 206 || string(b) != "0123456789" {
		t.Fatalf("range %d %q", r.StatusCode, b)
	}
	// tampered
	bad := []byte(tok)
	bad[5] ^= 1
	if r, _ := http.Get(e.ts.URL + "/m/" + string(bad)); r.StatusCode != 403 {
		t.Fatalf("tampered %d", r.StatusCode)
	}
	// expired
	e.signer.Now = func() time.Time { return time.Now().Add(-2 * time.Minute) }
	old, _, _ := e.signer.Sign(signedurl.Claims{Kind: "m", KeyID: k.KeyID, Ref: sha}, time.Minute)
	e.signer.Now = nil
	if r, _ := http.Get(e.ts.URL + "/m/" + old); r.StatusCode != 403 {
		t.Fatalf("expired %d", r.StatusCode)
	}
	// single use
	one, _, _ := e.signer.Sign(signedurl.Claims{Kind: "m", KeyID: k.KeyID, Ref: sha, SingleUse: true}, time.Minute)
	if r, _ := http.Get(e.ts.URL + "/m/" + one); r.StatusCode != 200 {
		t.Fatal("1st download")
	}
	if r, _ := http.Get(e.ts.URL + "/m/" + one); r.StatusCode != 403 {
		t.Fatal("2nd download should fail")
	}
	// revoked key invalidates URLs
	e.keys.Revoke(ctx, k.KeyID, "x")
	if r, _ := http.Get(e.ts.URL + "/m/" + tok); r.StatusCode != 403 {
		t.Fatal("URL of revoked key accepted")
	}
}

func TestUpload(t *testing.T) {
	e := setup(t)
	now := time.Now()
	reserve := func(id string, size int64) string {
		e.pub.DB.Exec(`INSERT INTO uploads(upload_id,key_id,file_name,mime,expected_size,state,created_ts,expires_ts) VALUES(?,?,?,?,?,'reserved',?,?)`,
			id, "k_1", "x.pdf", "application/pdf", size, now.UnixMilli(), now.Add(time.Hour).UnixMilli())
		tok, _, _ := e.signer.Sign(signedurl.Claims{Kind: "u", KeyID: "k_1", Ref: id, MaxBytes: size, MIME: "application/pdf"}, time.Minute)
		return e.ts.URL + "/u/" + id + "?t=" + tok
	}
	put := func(u, ct string, body string) int {
		req, _ := http.NewRequest("PUT", u, strings.NewReader(body))
		req.Header.Set("Content-Type", ct)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return r.StatusCode
	}
	u := reserve("up_1", 10)
	if c := put(u, "image/png", "0123456789"); c != 415 {
		t.Fatalf("content-type: %d", c)
	}
	if c := put(u, "application/pdf", "0123456789ABC"); c != 413 {
		t.Fatalf("oversize: %d", c)
	}
	if c := put(u, "application/pdf", "0123456789"); c != 204 {
		t.Fatalf("ok: %d", c)
	}
	if c := put(u, "application/pdf", "0123456789"); c != 403 {
		t.Fatalf("reuse: %d", c)
	}
	if c := put(e.ts.URL+"/u/up_2?t=lixo", "application/pdf", "x"); c != 403 {
		t.Fatalf("invalid token: %d", c)
	}
}
