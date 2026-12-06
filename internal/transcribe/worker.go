// Package transcribe (Etapa 2b): transcreve áudios recebidos com o whisper.cpp local
// (serviço "whisper" do compose, rede interna sem Internet). O texto vai para media_text
// (por sha256: o mesmo áudio reencaminhado só se transcreve uma vez) e entra na pesquisa FTS.
//
// A transcrição é CONTEÚDO NÃO CONFIÁVEL: nunca é interpretada, só guardada e devolvida dentro
// de `untrusted_content` (MCP get_transcription e webhook audio_transcribed).
package transcribe

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"wa-mcp/internal/ingest/process"
)

type Worker struct {
	DB          *sql.DB
	MediaDir    string
	URL         string // http://whisper:8080/inference
	Model       string
	Language    string
	MaxAttempts int
	MaxSeconds  int // áudios mais longos: skipped (0 = sem limite)
	Webhook     bool
	Log         *slog.Logger
	HTTP        *http.Client
	OnOutbox    func()
	Concurrency int // 0 ou 1 = um de cada vez (omissão)

	wake    chan struct{}
	once    sync.Once
	mu      sync.Mutex
	stats   struct{ done, failed, skipped, deduped int64 }
	lastErr string

	liveStreak int // trabalhos seguidos de prioridade 0 (só a goroutine do Run lhe toca)
}

func (w *Worker) init() {
	w.once.Do(func() {
		w.wake = make(chan struct{}, 1)
		if w.HTTP == nil {
			w.HTTP = &http.Client{Timeout: 15 * time.Minute}
		}
		if w.MaxAttempts == 0 {
			w.MaxAttempts = 5
		}
		if w.Log == nil {
			w.Log = slog.Default()
		}
	})
}

func (w *Worker) Wake() {
	w.init()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *Worker) Stats() map[string]any {
	w.mu.Lock()
	defer w.mu.Unlock()
	return map[string]any{"done": w.stats.done, "failed": w.stats.failed, "skipped": w.stats.skipped, "deduped": w.stats.deduped, "last_error": w.lastErr}
}

func (w *Worker) Run(ctx context.Context) {
	w.init()
	_, _ = w.DB.ExecContext(ctx, `UPDATE transcription_jobs SET state='queued', lease_until_ts=NULL WHERE state='running'`)
	n := w.Concurrency
	if n <= 1 {
		w.loop(ctx)
		return
	}
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.loop(ctx)
		}()
	}
	wg.Wait()
}

func (w *Worker) loop(ctx context.Context) {
	for ctx.Err() == nil {
		ok, err := w.RunOne(ctx)
		if err != nil {
			w.Log.Warn("transcrição", "err", err)
		}
		if ok {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-w.wake:
		case <-time.After(30 * time.Second):
		}
	}
}

type job struct {
	id, msgID int64
	attempts  int
	sha       string
	relPath   string
	dur       sql.NullInt64
}

// liveBurst: depois de tantos trabalhos seguidos de prioridade 0 (tempo real) com trabalhos de prioridade
// inferior à espera, o worker serve um destes (o mais prioritário) — o backfill nunca fica em starvation total.
const liveBurst = 4

// pick escolhe o próximo trabalho: prioridade 0 → 1 → 2; dentro de 0 e 1 por ordem de chegada; dentro de 2
// (backfill) as mensagens mais recentes primeiro. `lower` salta o tier 0 (vaga anti-starvation).
func (w *Worker) pick(ctx context.Context, now int64, lower bool) (job, int, error) {
	var j job
	var prio int
	cond := ""
	if lower {
		cond = " AND tj.priority > 0"
	}
	err := w.DB.QueryRowContext(ctx, `SELECT tj.id, tj.message_id, tj.attempts, tj.media_sha256, mf.rel_path, mm.duration_s, tj.priority
		FROM transcription_jobs tj JOIN media_files mf ON mf.sha256=tj.media_sha256 JOIN message_media mm ON mm.message_id=tj.message_id
		JOIN messages m ON m.id=tj.message_id
		WHERE tj.state='queued' AND tj.next_attempt_ts <= ?`+cond+`
		ORDER BY tj.priority, CASE WHEN tj.priority=2 THEN -m.ts ELSE tj.next_attempt_ts END, tj.id LIMIT 1`, now).
		Scan(&j.id, &j.msgID, &j.attempts, &j.sha, &j.relPath, &j.dur, &prio)
	return j, prio, err
}

func (w *Worker) RunOne(ctx context.Context) (bool, error) {
	w.init()
	now := time.Now().UnixMilli()
	w.mu.Lock()
	lower := w.liveStreak >= liveBurst
	w.mu.Unlock()
	j, prio, err := w.pick(ctx, now, lower)
	if lower && errors.Is(err, sql.ErrNoRows) {
		j, prio, err = w.pick(ctx, now, false)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	w.mu.Lock()
	if prio == 0 {
		w.liveStreak++
	} else {
		w.liveStreak = 0
	}
	w.mu.Unlock()
	if _, err := w.DB.ExecContext(ctx, `UPDATE transcription_jobs SET state='running', attempts=attempts+1, lease_until_ts=?, updated_ts=? WHERE id=?`, now+20*60*1000, now, j.id); err != nil {
		return false, err
	}
	// já transcrito (mesmo áudio noutra mensagem)?
	var text string
	if err := w.DB.QueryRowContext(ctx, `SELECT text FROM media_text WHERE media_sha256=? AND engine='whisper.cpp'`, j.sha).Scan(&text); err == nil {
		w.mu.Lock()
		w.stats.deduped++
		w.mu.Unlock()
		return true, w.finish(ctx, j, text, false)
	}
	if w.MaxSeconds > 0 && j.dur.Valid && int(j.dur.Int64) > w.MaxSeconds {
		w.mu.Lock()
		w.stats.skipped++
		w.mu.Unlock()
		_, err := w.DB.ExecContext(ctx, `UPDATE transcription_jobs SET state='skipped', error='longer_than_limit', lease_until_ts=NULL, updated_ts=? WHERE id=?`, now, j.id)
		return true, err
	}
	// rel_path = media/ab/cd/<sha>.<ext>; MediaDir = /data/media
	path := filepath.Join(w.MediaDir, strings.TrimPrefix(filepath.Clean(j.relPath), "media/"))
	text, err = w.transcribe(ctx, path, j.dur)
	if err != nil {
		w.mu.Lock()
		w.lastErr = truncate(err.Error(), 200)
		w.mu.Unlock()
		state, next := "queued", now+int64((time.Minute<<min(j.attempts, 8)).Milliseconds())
		if j.attempts+1 >= w.MaxAttempts {
			state = "failed"
			w.mu.Lock()
			w.stats.failed++
			w.mu.Unlock()
		}
		_, uerr := w.DB.ExecContext(ctx, `UPDATE transcription_jobs SET state=?, error=?, next_attempt_ts=?, lease_until_ts=NULL, updated_ts=? WHERE id=?`, state, truncate(err.Error(), 200), next, now, j.id)
		return true, errors.Join(err, uerr)
	}
	return true, w.finish(ctx, j, text, true)
}

func (w *Worker) finish(ctx context.Context, j job, text string, insert bool) error {
	now := time.Now().UnixMilli()
	tx, err := w.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if insert {
		if _, err := tx.Exec(`INSERT OR REPLACE INTO media_text (media_sha256, engine, model, language, text, created_ts) VALUES (?, 'whisper.cpp', ?, ?, ?, ?)`,
			j.sha, w.Model, w.Language, text, now); err != nil {
			return err
		}
	}
	var dur any
	if j.dur.Valid {
		dur = j.dur.Int64
	}
	if _, err := tx.Exec(`UPDATE transcription_jobs SET state='done', error=NULL, model=?, language=?, duration_s=?, lease_until_ts=NULL, updated_ts=? WHERE id=?`,
		w.Model, w.Language, dur, now, j.id); err != nil {
		return err
	}
	if _, err := process.ReindexMedia(tx, j.sha); err != nil {
		return err
	}
	queued := false
	if w.Webhook {
		// só se a mensagem gerou message_new (passou os filtros) — mesma decisão, sem olhar ao texto
		var chatJID, waID string
		if err := tx.QueryRow(`SELECT chat_jid, wa_message_id FROM webhook_outbox WHERE event_type='message_new' AND message_id=?`, j.msgID).Scan(&chatJID, &waID); err == nil {
			body, err := process.WebhookPayload(tx, "audio_transcribed", j.msgID, false, text)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT OR IGNORE INTO webhook_outbox (event_type, message_id, chat_jid, wa_message_id, payload_json, next_attempt_ts, created_ts)
				VALUES ('audio_transcribed',?,?,?,?,?,?)`, j.msgID, chatJID, waID, body, now, now); err != nil {
				return err
			}
			queued = true
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	w.mu.Lock()
	w.stats.done++
	w.mu.Unlock()
	if queued && w.OnOutbox != nil {
		w.OnOutbox()
	}
	return nil
}

// jobTimeout: limite por pedido ao whisper, proporcional à duração (um whisper bloqueado não pode reter a fila
// única durante 15 min por causa de um áudio de 5 s). Sem duração conhecida: o limite do cliente HTTP.
func jobTimeout(dur sql.NullInt64) time.Duration {
	if !dur.Valid {
		return 0
	}
	return min(15*time.Minute, max(3*time.Minute, time.Duration(dur.Int64)*3*time.Second+time.Minute))
}

func (w *Worker) transcribe(ctx context.Context, path string, dur sql.NullInt64) (string, error) {
	if d := jobTimeout(dur); d > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d)
		defer cancel()
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", filepath.Base(path))
	if _, err := io.Copy(fw, f); err != nil {
		return "", err
	}
	_ = mw.WriteField("response_format", "json")
	_ = mw.WriteField("temperature", "0.0")
	if w.Language != "" {
		_ = mw.WriteField("language", w.Language)
	}
	mw.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.URL, &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := w.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("whisper http %d", resp.StatusCode)
	}
	var out struct {
		Text  string `json:"text"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return "", fmt.Errorf("whisper: resposta inválida")
	}
	if out.Error != "" {
		return "", fmt.Errorf("whisper: erro do servidor")
	}
	return trimSpace(out.Text), nil
}

func trimSpace(s string) string { return string(bytes.TrimSpace([]byte(s))) }

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
