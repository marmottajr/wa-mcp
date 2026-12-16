// Package alert: alertas persistentes (tabela alerts + ficheiro jsonl + log). Sem canal externo por agora:
// são lidos por get_connection_status (campo alerts/warnings) e, no anfitrião, pelo ficheiro de alertas.
// Os textos são fixos; nunca contêm conteúdo de mensagens, nomes ou números.
package alert

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"os"
	"sync"
	"time"
)

type Open struct {
	Code    string `json:"code"`
	Level   string `json:"level"`
	Message string `json:"message"`
	Since   int64  `json:"since_ms"`
	Last    int64  `json:"last_ms"`
	Count   int    `json:"count"`
}

type Hub struct {
	DB   *sql.DB
	Log  *slog.Logger
	File string // opcional: /data/control/alerts.jsonl (linha por alerta novo/resolvido)
	mu   sync.Mutex
}

// Default é o hub do processo (nil-seguro: sem hub, só regista em log).
var (
	defMu   sync.RWMutex
	Default *Hub
)

func SetDefault(h *Hub) { defMu.Lock(); Default = h; defMu.Unlock() }

func Raise(level, code, msg string, kv ...any) {
	defMu.RLock()
	h := Default
	defMu.RUnlock()
	if h == nil {
		slog.Error("ALERTA "+level+": "+msg, append([]any{"code", code}, kv...)...)
		return
	}
	h.Raise(level, code, msg, kv...)
}

func Resolve(code string) {
	defMu.RLock()
	h := Default
	defMu.RUnlock()
	if h != nil {
		h.Resolve(code)
	}
}

func (h *Hub) log() *slog.Logger {
	if h.Log != nil {
		return h.Log
	}
	return slog.Default()
}

// Raise abre (ou atualiza) o alerta com este código. Só loga/escreve ficheiro quando é novo ou muda de nível.
func (h *Hub) Raise(level, code, msg string, kv ...any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now().UnixMilli()
	isNew := true
	if h.DB != nil {
		var cur string
		err := h.DB.QueryRow(`SELECT level FROM alerts WHERE code=? AND resolved_ts IS NULL`, code).Scan(&cur)
		if err == nil {
			isNew = cur != level
			_, _ = h.DB.Exec(`UPDATE alerts SET last_ts=?, count=count+1, level=?, message=? WHERE code=? AND resolved_ts IS NULL`, now, level, msg, code)
		} else {
			_, _ = h.DB.Exec(`INSERT INTO alerts (code, level, message, first_ts, last_ts) VALUES (?,?,?,?,?)`, code, level, msg, now, now)
		}
	}
	if !isNew {
		return
	}
	h.log().Error("ALERTA "+level+": "+msg, append([]any{"code", code}, kv...)...)
	h.append(map[string]any{"ts": time.UnixMilli(now).UTC().Format(time.RFC3339), "event": "raised", "code": code, "level": level, "message": msg})
}

func (h *Hub) Resolve(code string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.DB == nil {
		return
	}
	res, err := h.DB.Exec(`UPDATE alerts SET resolved_ts=? WHERE code=? AND resolved_ts IS NULL`, time.Now().UnixMilli(), code)
	if err != nil {
		return
	}
	if n, _ := res.RowsAffected(); n > 0 {
		h.log().Info("alerta resolvido", "code", code)
		h.append(map[string]any{"ts": time.Now().UTC().Format(time.RFC3339), "event": "resolved", "code": code})
	}
}

func (h *Hub) OpenAlerts(ctx context.Context) []Open {
	out := []Open{}
	if h == nil || h.DB == nil {
		return out
	}
	rows, err := h.DB.QueryContext(ctx, `SELECT code, level, message, first_ts, last_ts, count FROM alerts WHERE resolved_ts IS NULL
		ORDER BY CASE level WHEN 'CRÍTICO' THEN 0 WHEN 'ALTO' THEN 1 ELSE 2 END, first_ts`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var o Open
		if rows.Scan(&o.Code, &o.Level, &o.Message, &o.Since, &o.Last, &o.Count) == nil {
			out = append(out, o)
		}
	}
	return out
}

// append escreve uma linha jsonl (0600); roda para .1 acima de 1 MiB.
func (h *Hub) append(v map[string]any) {
	if h.File == "" {
		return
	}
	if st, err := os.Stat(h.File); err == nil && st.Size() > 1<<20 {
		_ = os.Rename(h.File, h.File+".1")
	}
	f, err := os.OpenFile(h.File, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	b, _ := json.Marshal(v)
	_, _ = f.Write(append(b, '\n'))
}
