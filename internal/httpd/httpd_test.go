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

	"github.com/marmottajr/whatsapp-mcp/internal/auth"
	"github.com/marmottajr/whatsapp-mcp/internal/contract"
	"github.com/marmottajr/whatsapp-mcp/internal/killswitch"
	"github.com/marmottajr/whatsapp-mcp/internal/mcpserver"
	"github.com/marmottajr/whatsapp-mcp/internal/signedurl"
	"github.com/marmottajr/whatsapp-mcp/internal/state"
	"github.com/marmottajr/whatsapp-mcp/internal/store/sqlite"
)

type env struct {
	ts     *httptest.Server
	keys   *auth.Store
	signer *signedurl.Signer
	pub    *Public
	dir    string
	deps   *mcpserver.Deps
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
	c := mcp.NewClient(&mcp.Implementation{Name: "donna-test", Version: "1"}, nil)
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

// Contract test: cliente go-sdk real sobre httptest (Etapa 0).
func TestMCPContract(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	tok, k, _ := e.keys.Create(ctx, "donna", []string{"read media send admin_read"}, 90)
	s, err := connect(t, e, tok)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !strings.Contains(s.InitializeResult().Instructions, contract.UntrustedNotice) {
		t.Fatal("instructions sem aviso untrusted")
	}
	tl, err := s.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tl.Tools) == 0 {
		t.Fatal("sem ferramentas")
	}
	for _, tool := range tl.Tools {
		if !strings.Contains(tool.Description, contract.UntrustedNotice) {
			t.Fatalf("%s: descrição sem aviso untrusted_content", tool.Name)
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
		t.Fatalf("estado inesperado %s", b)
	}
	// tool_calls registada com key_id
	var n int
	e.pub.DB.QueryRow(`SELECT count(*) FROM tool_calls WHERE key_id=? AND tool='get_connection_status' AND ok=1`, k.KeyID).Scan(&n)
	if n != 1 {
		t.Fatalf("tool_calls=%d", n)
	}
	// sem escopo read → forbidden
	tok2, _, _ := e.keys.Create(ctx, "so-envio", []string{"send"}, 0)
	s2, err := connect(t, e, tok2)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	res2, _ := s2.CallTool(ctx, &mcp.CallToolParams{Name: "get_connection_status"})
	if res2 == nil || !res2.IsError {
		t.Fatal("devia dar forbidden")
	}
}

func TestMCPAuth401AndRevocation(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	tok, k, _ := e.keys.Create(ctx, "donna", []string{"read"}, 90)
	if c := rawPost(t, e, ""); c != 401 {
		t.Fatalf("sem chave: %d", c)
	}
	if c := rawPost(t, e, "wamcp_k_00000000_"+strings.Repeat("A", 43)); c != 401 {
		t.Fatalf("chave errada: %d", c)
	}
	if c := rawPost(t, e, tok); c != 200 {
		t.Fatalf("chave boa: %d", c)
	}
	start := time.Now()
	e.keys.Revoke(ctx, k.KeyID, "teste")
	if c := rawPost(t, e, tok); c != 401 {
		t.Fatalf("revogada: %d", c)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("revogação lenta")
	}
	// expirada
	tokE, _, _ := e.keys.Create(ctx, "exp", []string{"read"}, 0)
	e.pub.DB.Exec(`UPDATE api_keys SET expires_ts=1 WHERE name='exp'`)
	if c := rawPost(t, e, tokE); c != 401 {
		t.Fatalf("expirada: %d", c)
	}
	// Origin de navegador
	req, _ := http.NewRequest("POST", e.ts.URL+"/mcp", strings.NewReader(`{}`))
	req.Header.Set("Origin", "https://evil.example")
	r, _ := http.DefaultClient.Do(req)
	if r.StatusCode != 403 {
		t.Fatalf("origin: %d", r.StatusCode)
	}
	// caminho desconhecido → 404
	r, _ = http.Get(e.ts.URL + "/admin")
	if r.StatusCode != 404 {
		t.Fatal("404 esperado")
	}
}

func TestBruteForceBlock(t *testing.T) {
	e := setup(t)
	for i := 0; i < 11; i++ {
		rawPost(t, e, "lixo")
	}
	if c := rawPost(t, e, "lixo"); c != 429 {
		t.Fatalf("esperava 429, %d", c)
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
	_, k, _ := e.keys.Create(ctx, "donna", []string{"media"}, 0)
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
	// adulterado
	bad := []byte(tok)
	bad[5] ^= 1
	if r, _ := http.Get(e.ts.URL + "/m/" + string(bad)); r.StatusCode != 403 {
		t.Fatalf("adulterado %d", r.StatusCode)
	}
	// expirado
	e.signer.Now = func() time.Time { return time.Now().Add(-2 * time.Minute) }
	old, _, _ := e.signer.Sign(signedurl.Claims{Kind: "m", KeyID: k.KeyID, Ref: sha}, time.Minute)
	e.signer.Now = nil
	if r, _ := http.Get(e.ts.URL + "/m/" + old); r.StatusCode != 403 {
		t.Fatalf("expirado %d", r.StatusCode)
	}
	// uso único
	one, _, _ := e.signer.Sign(signedurl.Claims{Kind: "m", KeyID: k.KeyID, Ref: sha, SingleUse: true}, time.Minute)
	if r, _ := http.Get(e.ts.URL + "/m/" + one); r.StatusCode != 200 {
		t.Fatal("1.ª descarga")
	}
	if r, _ := http.Get(e.ts.URL + "/m/" + one); r.StatusCode != 403 {
		t.Fatal("2.ª descarga devia falhar")
	}
	// chave revogada invalida URLs
	e.keys.Revoke(ctx, k.KeyID, "x")
	if r, _ := http.Get(e.ts.URL + "/m/" + tok); r.StatusCode != 403 {
		t.Fatal("URL de chave revogada aceite")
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
		t.Fatalf("excesso: %d", c)
	}
	if c := put(u, "application/pdf", "0123456789"); c != 204 {
		t.Fatalf("ok: %d", c)
	}
	if c := put(u, "application/pdf", "0123456789"); c != 403 {
		t.Fatalf("reutilização: %d", c)
	}
	if c := put(e.ts.URL+"/u/up_2?t=lixo", "application/pdf", "x"); c != 403 {
		t.Fatalf("token inválido: %d", c)
	}
}
