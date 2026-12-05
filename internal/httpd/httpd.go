// Package httpd: listener público (só alcançável pelo cloudflared na rede Docker 'edge')
// com /mcp, /m/{token}, /u/{id}; tudo o resto → 404. Admin separado em 127.0.0.1.
package httpd

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	mcpauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/marmottajr/whatsapp-mcp/internal/auth"
	"github.com/marmottajr/whatsapp-mcp/internal/mcpserver"
	"github.com/marmottajr/whatsapp-mcp/internal/signedurl"
)

type Public struct {
	DB           *sql.DB
	Keys         *auth.Store
	Fails        *auth.FailLimiter
	Signer       *signedurl.Signer
	MCP          *mcp.Server
	Log          *slog.Logger
	MediaDir     string
	UploadsDir   string
	ProxyHdr     string
	RequireProxy bool
	AllowedHosts []string // vazio = qualquer
	MaxMCPBody   int64
}

func (p *Public) clientIP(r *http.Request) string {
	if p.ProxyHdr != "" {
		if v := r.Header.Get(p.ProxyHdr); v != "" {
			return v
		}
	}
	h, _, _ := net.SplitHostPort(r.RemoteAddr)
	return h
}

func (p *Public) hostOK(r *http.Request) bool {
	if len(p.AllowedHosts) == 0 {
		return true
	}
	h := r.Host
	if hh, _, err := net.SplitHostPort(h); err == nil {
		h = hh
	}
	for _, a := range p.AllowedHosts {
		if strings.EqualFold(a, h) {
			return true
		}
	}
	return false
}

func notFound(w http.ResponseWriter) { http.Error(w, "404 page not found", http.StatusNotFound) }

// statusRecorder deteta 401 para contar falhas por IP.
type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (s *statusRecorder) WriteHeader(c int) { s.code = c; s.ResponseWriter.WriteHeader(c) }
func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (p *Public) Handler() http.Handler {
	verifier := func(ctx context.Context, tok string, r *http.Request) (*mcpauth.TokenInfo, error) {
		k, err := p.Keys.Verify(ctx, tok, p.clientIP(r))
		if err != nil {
			return nil, mcpauth.ErrInvalidToken
		}
		return mcpserver.TokenInfo(k.KeyID, k.Scopes, p.clientIP(r), time.Time{}), nil
	}
	mcpH := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return p.MCP },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	protected := mcpauth.RequireBearerToken(verifier, &mcpauth.RequireBearerTokenOptions{AllowMissingExpiration: true})(mcpH)

	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		ip := p.clientIP(r)
		if p.Fails != nil && p.Fails.Blocked(ip) {
			w.Header().Set("Retry-After", "900")
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}
		if r.Header.Get("Origin") != "" { // recusar origens de navegador (§4.3)
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, p.MaxMCPBody)
		rec := &statusRecorder{ResponseWriter: w, code: 200}
		protected.ServeHTTP(rec, r)
		if rec.code == http.StatusUnauthorized && p.Fails != nil {
			if p.Fails.Fail(ip) {
				p.Log.Error("ALERTA: IP bloqueado por falhas de autenticação", "ip", ip)
			}
		}
	})
	mux.HandleFunc("/m/{token}", p.serveMedia)
	mux.HandleFunc("/u/{id}", p.serveUpload)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { notFound(w) })

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p.RequireProxy && r.Header.Get(p.ProxyHdr) == "" {
			notFound(w)
			return
		}
		if !p.hostOK(r) {
			notFound(w)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, code: 200}
		mux.ServeHTTP(rec, r)
		path := r.URL.Path
		if strings.HasPrefix(path, "/m/") || strings.HasPrefix(path, "/u/") {
			path = path[:3] + signedurl.ShortHash(path[3:]) // nunca registar tokens
		}
		p.Log.Info("http", "method", r.Method, "path", path, "status", rec.code, "ms", time.Since(start).Milliseconds(), "ip", p.clientIP(r))
	})
}

var shaRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// CASPath devolve o caminho do ficheiro CAS (media/ab/cd/<sha>.<ext>) ou "".
func CASPath(mediaDir, sha string) string {
	if !shaRe.MatchString(sha) {
		return ""
	}
	m, _ := filepath.Glob(filepath.Join(mediaDir, sha[:2], sha[2:4], sha+"*"))
	if len(m) == 0 {
		return ""
	}
	return m[0]
}

func (p *Public) serveMedia(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	c, err := p.Signer.Verify(r.PathValue("token"), "m")
	if err != nil {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	// chave revogada → URLs dela deixam de valer
	if k, err := p.Keys.Get(r.Context(), c.KeyID); err != nil || k.RevokedTS.Valid {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if c.SingleUse {
		res, err := p.DB.ExecContext(r.Context(), `INSERT OR IGNORE INTO url_tokens_used(nonce,used_ts,expires_ts) VALUES(?,?,?)`, c.Nonce, time.Now().UnixMilli(), c.Exp*1000)
		if err != nil {
			http.Error(w, "internal", 500)
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
	}
	path := CASPath(p.MediaDir, c.Ref)
	f, err := os.Open(path)
	if path == "" || err != nil {
		notFound(w)
		return
	}
	defer f.Close()
	st, _ := f.Stat()
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if ct := mime.TypeByExtension(filepath.Ext(path)); ct != "" {
		w.Header().Set("Content-Type", ct)
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	http.ServeContent(w, r, "", st.ModTime(), f) // suporta Range
}

func (p *Public) serveUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := r.PathValue("id")
	c, err := p.Signer.Verify(r.URL.Query().Get("t"), "u")
	if err != nil || c.Ref != id {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	var mimeT, state string
	var expected int64
	var expSHA sql.NullString
	err = p.DB.QueryRowContext(r.Context(), `SELECT mime, expected_size, expected_sha256, state FROM uploads WHERE upload_id=?`, id).Scan(&mimeT, &expected, &expSHA, &state)
	if err != nil || state != "reserved" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if ct == "" || !strings.EqualFold(ct, mimeT) || !strings.EqualFold(ct, c.MIME) {
		http.Error(w, "unsupported media type", http.StatusUnsupportedMediaType)
		return
	}
	limit := expected
	if c.MaxBytes > 0 && c.MaxBytes < limit {
		limit = c.MaxBytes
	}
	if r.ContentLength > limit {
		http.Error(w, "request entity too large", http.StatusRequestEntityTooLarge)
		return
	}
	if err := os.MkdirAll(p.UploadsDir, 0o750); err != nil {
		http.Error(w, "internal", 500)
		return
	}
	tmp := filepath.Join(p.UploadsDir, id+".part")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		http.Error(w, "internal", 500)
		return
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), http.MaxBytesReader(w, r.Body, limit))
	f.Close()
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		os.Remove(tmp)
		http.Error(w, "request entity too large", http.StatusRequestEntityTooLarge)
		return
	}
	if err != nil || n != expected {
		os.Remove(tmp)
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if expSHA.Valid && expSHA.String != "" && !strings.EqualFold(expSHA.String, sum) {
		os.Remove(tmp)
		http.Error(w, "checksum mismatch", http.StatusBadRequest)
		return
	}
	final := filepath.Join(p.UploadsDir, id)
	if err := os.Rename(tmp, final); err != nil {
		http.Error(w, "internal", 500)
		return
	}
	_, _ = p.DB.ExecContext(r.Context(), `UPDATE uploads SET state='uploaded', tmp_path=? WHERE upload_id=? AND state='reserved'`, final, id)
	w.WriteHeader(http.StatusNoContent)
}
