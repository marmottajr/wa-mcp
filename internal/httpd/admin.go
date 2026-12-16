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

// Admin: only on 127.0.0.1:8081 (published only on the host's localhost). Never through the tunnel.
//
// Authentication (even though localhost-only): Bearer with its own secret (Key, mode-600 file mounted as a
// secret). Fails CLOSED: with no Key configured, everything except /healthz responds 503.
//   - /healthz — NO authentication, minimal and without data ("ok"). Used by the container HEALTHCHECK.
//   - /status, /pair/qr.png — Authorization: Bearer <key> (or the /pair page session cookie).
//   - /pair — without a key shows only a form; POST /pair/login (field "key") sets a session
//     cookie (HttpOnly, SameSite=Strict, value = HMAC of the key, never the key) for the browser.
//
// The comparison is constant-time (SHA-256 of both + ConstantTimeCompare) and the secret is never logged.
type Admin struct {
	PairDir string
	Status  func(r *http.Request) any
	Key     []byte // Bearer secret; empty = administration disabled (503)
}

const pairPage = `<!doctype html><html lang="en"><meta charset="utf-8"><meta http-equiv="refresh" content="5">
<title>wa-mcp — pairing</title><body style="font-family:system-ui;text-align:center">
<h2>Pair WhatsApp</h2><p>WhatsApp &gt; Linked devices &gt; Link a device. This page refreshes every 5 s.</p>
<img src="/pair/qr.png?ts=now" width="420" height="420" alt="QR (no pairing window open?)"></body></html>`

const loginPage = `<!doctype html><html lang="en"><meta charset="utf-8"><title>wa-mcp — administration</title>
<body style="font-family:system-ui;text-align:center"><h2>Administration</h2>
<form method="post" action="/pair/login"><input type="password" name="key" autocomplete="off" autofocus placeholder="admin key">
<button>Sign in</button></form></body></html>`

const sessionCookie = "wa_mcp_admin"

func sha(b []byte) [32]byte { return sha256.Sum256(b) }

// eqConst compares in constant time (equal lengths after SHA-256).
func eqConst(a, b []byte) bool {
	x, y := sha(a), sha(b)
	return subtle.ConstantTimeCompare(x[:], y[:]) == 1
}

func (a *Admin) sessionToken() string {
	m := hmac.New(sha256.New, a.Key)
	m.Write([]byte("wa-mcp admin session v1"))
	return hex.EncodeToString(m.Sum(nil))
}

// authorized: valid Bearer, or valid session cookie. With no Key configured it never authorizes.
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

// guard returns 503 with no Key configured and 401 (WWW-Authenticate: Bearer) without valid credentials.
func (a *Admin) guard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if len(a.Key) == 0 {
			http.Error(w, "administration disabled: key not configured", http.StatusServiceUnavailable)
			return
		}
		if !a.authorized(r) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="wa-mcp-admin"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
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
			http.Error(w, "administration disabled: key not configured", http.StatusServiceUnavailable)
			return
		}
		if !a.authorized(r) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write([]byte(loginPage)) // only the form: no data
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(pairPage))
	})
	mux.HandleFunc("/pair/login", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if len(a.Key) == 0 {
			http.Error(w, "administration disabled: key not configured", http.StatusServiceUnavailable)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
		if err := r.ParseForm(); err != nil || !eqConst([]byte(strings.TrimSpace(r.PostForm.Get("key"))), a.Key) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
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
