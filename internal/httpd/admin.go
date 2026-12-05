package httpd

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
)

// Admin: só em 127.0.0.1:8081 (publicado apenas no localhost do Mac Mini). Nunca pelo túnel.
type Admin struct {
	PairDir string
	Status  func(r *http.Request) any
}

const pairPage = `<!doctype html><html lang="pt"><meta charset="utf-8"><meta http-equiv="refresh" content="5">
<title>wa-mcp — emparelhamento</title><body style="font-family:system-ui;text-align:center">
<h2>Emparelhar WhatsApp</h2><p>WhatsApp &gt; Dispositivos conectados &gt; Conectar dispositivo. A página atualiza a cada 5 s.</p>
<img src="/pair/qr.png?ts=now" width="420" height="420" alt="QR (sem janela de emparelhamento aberta?)"></body></html>`

func (a *Admin) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok\n")) })
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(a.Status(r))
	})
	mux.HandleFunc("/pair", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Write([]byte(pairPage))
	})
	mux.HandleFunc("/pair/qr.png", func(w http.ResponseWriter, r *http.Request) {
		b, err := os.ReadFile(filepath.Join(a.PairDir, "qr.png"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "image/png")
		w.Write(b)
	})
	return mux
}
