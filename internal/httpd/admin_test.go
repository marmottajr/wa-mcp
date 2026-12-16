package httpd

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var adminTestKey = strings.Repeat("chave-de-teste-", 3) // construída em runtime (não é um segredo)

func adminSrv(t *testing.T, key string) (*httptest.Server, string) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "qr.png"), []byte("\x89PNG-fake"), 0o600)
	a := &Admin{PairDir: dir, Key: []byte(key), Status: func(*http.Request) any { return map[string]any{"state": "online"} }}
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)
	return srv, dir
}

func get(t *testing.T, url, auth string, cookies ...*http.Cookie) (int, string) {
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	b := make([]byte, 4096)
	n, _ := r.Body.Read(b)
	return r.StatusCode, string(b[:n])
}

func TestAdminRequiresBearer(t *testing.T) {
	srv, _ := adminSrv(t, adminTestKey)
	for _, p := range []string{"/status", "/pair/qr.png"} {
		if c, body := get(t, srv.URL+p, ""); c != 401 || strings.Contains(body, "online") {
			t.Fatalf("%s sem chave: %d", p, c)
		}
		if c, _ := get(t, srv.URL+p, "Bearer errada"); c != 401 {
			t.Fatalf("%s chave errada: %d", p, c)
		}
		if c, _ := get(t, srv.URL+p, "Basic "+adminTestKey); c != 401 {
			t.Fatalf("%s esquema errado: %d", p, c)
		}
	}
	if c, body := get(t, srv.URL+"/status", "Bearer "+adminTestKey); c != 200 || !strings.Contains(body, "online") {
		t.Fatalf("status com chave: %d %s", c, body)
	}
	if c, body := get(t, srv.URL+"/pair/qr.png", "bearer "+adminTestKey); c != 200 || !strings.HasPrefix(body, "\x89PNG") {
		t.Fatalf("qr com chave: %d", c)
	}
}

func TestAdminHealthzOpenAndMinimal(t *testing.T) {
	srv, _ := adminSrv(t, adminTestKey)
	c, body := get(t, srv.URL+"/healthz", "")
	if c != 200 || strings.TrimSpace(body) != "ok" {
		t.Fatalf("healthz: %d %q", c, body)
	}
}

func TestAdminFailsClosedWithoutKey(t *testing.T) {
	srv, _ := adminSrv(t, "")
	for _, p := range []string{"/status", "/pair", "/pair/qr.png"} {
		if c, _ := get(t, srv.URL+p, "Bearer "); c != 503 {
			t.Fatalf("%s sem chave configurada devia ser 503, foi %d", p, c)
		}
		if c, _ := get(t, srv.URL+p, "Bearer x"); c != 503 {
			t.Fatalf("%s: %d", p, c)
		}
	}
	if c, _ := get(t, srv.URL+"/healthz", ""); c != 200 {
		t.Fatal("healthz tem de continuar a responder")
	}
}

func TestAdminPairLoginCookie(t *testing.T) {
	srv, _ := adminSrv(t, adminTestKey)
	// sem sessão: só o formulário, sem a imagem nem dados
	c, body := get(t, srv.URL+"/pair", "")
	if c != 200 || !strings.Contains(body, "/pair/login") || strings.Contains(body, "qr.png") {
		t.Fatalf("pair sem sessão: %d", c)
	}
	cl := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	bad, _ := cl.PostForm(srv.URL+"/pair/login", url.Values{"key": {"errada"}})
	if bad.StatusCode != 401 || len(bad.Cookies()) != 0 {
		t.Fatalf("login errado: %d", bad.StatusCode)
	}
	r, err := cl.PostForm(srv.URL+"/pair/login", url.Values{"key": {adminTestKey}})
	if err != nil || r.StatusCode != http.StatusSeeOther || len(r.Cookies()) != 1 {
		t.Fatalf("login: %v %d", err, r.StatusCode)
	}
	ck := r.Cookies()[0]
	if !ck.HttpOnly || ck.SameSite != http.SameSiteStrictMode || strings.Contains(ck.Value, adminTestKey) {
		t.Fatalf("cookie inseguro: %+v", ck)
	}
	if c, body := get(t, srv.URL+"/pair", "", ck); c != 200 || !strings.Contains(body, "qr.png") {
		t.Fatalf("pair com sessão: %d", c)
	}
	if c, _ := get(t, srv.URL+"/pair/qr.png", "", ck); c != 200 {
		t.Fatalf("qr com sessão: %d", c)
	}
	if c, _ := get(t, srv.URL+"/status", "", &http.Cookie{Name: sessionCookie, Value: "forjado"}); c != 401 {
		t.Fatalf("cookie forjado aceite: %d", c)
	}
}

func TestEqConst(t *testing.T) {
	if !eqConst([]byte("abc"), []byte("abc")) || eqConst([]byte("abc"), []byte("abd")) || eqConst([]byte("abc"), []byte("abcd")) || eqConst(nil, []byte("x")) {
		t.Fatal("eqConst")
	}
}
