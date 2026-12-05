package httpd

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// Admin: só em 127.0.0.1:8081 (publicado apenas no localhost do anfitrião). Nunca pelo túnel.
//
// Autenticação (mesmo só em localhost): Bearer com um segredo próprio (Key, ficheiro 600 montado como
// secret). Falha FECHADA: sem Key configurada, tudo exceto /healthz responde 503.
//   - /healthz — SEM autenticação, mínimo e sem dados ("ok"). Usado pelo HEALTHCHECK do contentor.
//   - /status, /pair/qr.png — Authorization: Bearer <chave> (ou o cookie de sessão da página /pair).
//   - /pair — sem chave mostra só um formulário; POST /pair/login (campo "key") define um cookie de
//     sessão (HttpOnly, SameSite=Strict, valor = HMAC da chave, nunca a chave) para o browser.
//
// A comparação é em tempo constante (SHA-256 de ambos + ConstantTimeCompare) e o segredo nunca é logado.
type Admin struct {
	PairDir string
	Status  func(r *http.Request) any
	Key     []byte // segredo Bearer; vazio = administração desativada (503)
}

const pairPage = `<!doctype html><html lang="pt"><meta charset="utf-8"><meta http-equiv="refresh" content="5">
<title>wa-mcp — emparelhamento</title><body style="font-family:system-ui;text-align:center">
<h2>Emparelhar WhatsApp</h2><p>WhatsApp &gt; Dispositivos conectados &gt; Conectar dispositivo. A página atualiza a cada 5 s.</p>
<img src="/pair/qr.png?ts=now" width="420" height="420" alt="QR (sem janela de emparelhamento aberta?)"></body></html>`

const loginPage = `<!doctype html><html lang="pt"><meta charset="utf-8"><title>wa-mcp — administração</title>
<body style="font-family:system-ui;text-align:center"><h2>Administração</h2>
<form method="post" action="/pair/login"><input type="password" name="key" autocomplete="off" autofocus placeholder="chave de administração">
<button>Entrar</button></form></body></html>`

const sessionCookie = "wa_mcp_admin"

func sha(b []byte) [32]byte { return sha256.Sum256(b) }

// eqConst compara em tempo constante (comprimentos iguais após o SHA-256).
func eqConst(a, b []byte) bool {
	x, y := sha(a), sha(b)
	return subtle.ConstantTimeCompare(x[:], y[:]) == 1
}

func (a *Admin) sessionToken() string {
	m := hmac.New(sha256.New, a.Key)
	m.Write([]byte("wa-mcp admin session v1"))
	return hex.EncodeToString(m.Sum(nil))
}

// authorized: Bearer válido, ou cookie de sessão válido. Sem Key configurada nunca autoriza.
func (a *Admin) authorized(r *http.Request) bool {
	if len(a.Key) == 0 {
		return false
	}
	if h := r.Header.Get("Authorization"); len(h) > 7 && strings.EqualFold(h[:7], "Bearer ") {
		return eqConst([]byte(strings.TrimSpace(h[7:])), a.Key)
	}
	if c, err := r.Cookie(sessionCookie); err == nil {
		return eqConst([]byte(c.Value), []byte(a.sessionToken()))
	}
	return false
}

// guard devolve 503 sem Key configurada e 401 (WWW-Authenticate: Bearer) sem credenciais válidas.
func (a *Admin) guard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if len(a.Key) == 0 {
			http.Error(w, "administração desativada: chave não configurada", http.StatusServiceUnavailable)
			return
		}
		if !a.authorized(r) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="wa-mcp-admin"`)
			http.Error(w, "não autorizado", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func (a *Admin) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok\n")) })
	mux.HandleFunc("/status", a.guard(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(a.Status(r))
	}))
	mux.HandleFunc("/pair", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if len(a.Key) == 0 {
			http.Error(w, "administração desativada: chave não configurada", http.StatusServiceUnavailable)
			return
		}
		if !a.authorized(r) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write([]byte(loginPage)) // só o formulário: nenhum dado
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(pairPage))
	})
	mux.HandleFunc("/pair/login", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if len(a.Key) == 0 {
			http.Error(w, "administração desativada: chave não configurada", http.StatusServiceUnavailable)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "método não permitido", http.StatusMethodNotAllowed)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
		if err := r.ParseForm(); err != nil || !eqConst([]byte(strings.TrimSpace(r.PostForm.Get("key"))), a.Key) {
			http.Error(w, "não autorizado", http.StatusUnauthorized)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: a.sessionToken(), Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: 3600})
		http.Redirect(w, r, "/pair", http.StatusSeeOther)
	})
	mux.HandleFunc("/pair/qr.png", a.guard(func(w http.ResponseWriter, r *http.Request) {
		b, err := os.ReadFile(filepath.Join(a.PairDir, "qr.png"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Write(b)
	}))
	return mux
}
