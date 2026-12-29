// Package transcribe (Stage 2b): transcribes received audio with the local whisper.cpp
// (compose "whisper" service, internal network without Internet) or, if GEMINI_API_KEY is set, with
// Gemini Transcribe (primary provider, gemini.go) with automatic fallback to whisper in the same job.
// The text goes to media_text (engine 'gemini' or 'whisper.cpp'; keyed by sha256: the same forwarded audio
// is only transcribed once, whatever the engine) and enters FTS search.
//
// The transcription is UNTRUSTED CONTENT: it is never interpreted, only stored and returned inside
// `untrusted_content` (MCP get_transcription and webhook audio_transcribed).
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
	MaxSeconds  int // longer audio: skipped (0 = no limit)
	Webhook     bool
	Log         *slog.Logger
	HTTP        *http.Client
	OnOutbox    func()
	OnFeed      func() // called after committing a transcription_ready event (optional)
	Concurrency int    // 0 or 1 = one at a time (default)
	// Primary: optional primary provider (Gemini). nil = whisper only. If it fails, whisper in the same job.
	Primary Provider

	wake    chan struct{}
	once    sync.Once
	mu      sync.Mutex
	stats   struct{ done, failed, skipped, deduped, primaryOK, fallback int64 }
	lastErr string
	lastPri string // last fallback reason from the primary provider (generic, no key or content)

	liveStreak int // consecutive priority-0 jobs (only the Run goroutine touches it)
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
	m := map[string]any{"done": w.stats.done, "failed": w.stats.failed, "skipped": w.stats.skipped, "deduped": w.stats.deduped, "last_error": w.lastErr}
	if w.Primary != nil {
		m["primary"], m["primary_done"], m["fallback"], m["last_primary_error"] = w.Primary.Name(), w.stats.primaryOK, w.stats.fallback, w.lastPri
	}
	return m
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
			w.Log.Warn("transcription", "err", err)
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

// liveBurst: after this many consecutive priority-0 (real-time) jobs with lower-priority jobs
// waiting, the worker serves one of those (the highest priority) — the backfill is never fully starved.
const liveBurst = 4

// pick chooses the next job: priority 0 → 1 → 2; within 0 and 1 in arrival order; within 2
// (backfill) the most recent messages first. `lower` skips tier 0 (anti-starvation slot).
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
	// already transcribed (same audio in another message), by any engine? The job takes the model/language of that
	// transcription (the oldest one, the same one get_transcription and FTS read).
	var prev Result
	var pm, pl sql.NullString
	if err := w.DB.QueryRowContext(ctx, `SELECT text, engine, model, language FROM media_text WHERE media_sha256=? ORDER BY created_ts LIMIT 1`, j.sha).
		Scan(&prev.Text, &prev.Engine, &pm, &pl); err == nil {
		prev.Model, prev.Language = pm.String, pl.String
		w.mu.Lock()
		w.stats.deduped++
		w.mu.Unlock()
		return true, w.finish(ctx, j, prev, false)
	}
	if w.MaxSeconds > 0 && j.dur.Valid && int(j.dur.Int64) > w.MaxSeconds {
		w.mu.Lock()
		w.stats.skipped++
		w.mu.Unlock()
		return true, w.closeJob(ctx, j, "skipped", `UPDATE transcription_jobs SET state='skipped', error='longer_than_limit', lease_until_ts=NULL, updated_ts=? WHERE id=?`, now, j.id)
	}
	// rel_path = media/ab/cd/<sha>.<ext>; MediaDir = /data/media
	path := filepath.Join(w.MediaDir, strings.TrimPrefix(filepath.Clean(j.relPath), "media/"))
	res, err := w.run(ctx, j, path)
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
		const q = `UPDATE transcription_jobs SET state=?, error=?, next_attempt_ts=?, lease_until_ts=NULL, updated_ts=? WHERE id=?`
		args := []any{state, truncate(err.Error(), 200), next, now, j.id}
		var uerr error
		if state == "failed" {
			uerr = w.closeJob(ctx, j, state, q, args...)
		} else { // will be retried: no event yet
			_, uerr = w.DB.ExecContext(ctx, q, args...)
		}
		return true, errors.Join(err, uerr)
	}
	return true, w.finish(ctx, j, res, true)
}

// run tries the primary provider (if any) and, if it fails, whisper in the same job. Only the whisper error
// reaches the retry logic.
func (w *Worker) run(ctx context.Context, j job, path string) (Result, error) {
	if w.Primary != nil {
		res, err := w.Primary.Transcribe(ctx, path, j.dur)
		if err == nil {
			w.mu.Lock()
			w.stats.primaryOK++
			w.mu.Unlock()
			return res, nil
		}
		if ctx.Err() != nil { // shutting down: whisper is not worth it
			return Result{}, ctx.Err()
		}
		if errors.Is(err, ErrTooLarge) {
			w.Log.Info("transcription: audio too large to send inline; using whisper", "provider", w.Primary.Name(), "job", j.id)
		} else {
			// err is always generic (category or HTTP status): no key, no body, no text
			w.Log.Warn("transcription: primary provider failed; using whisper", "provider", w.Primary.Name(), "job", j.id, "reason", err.Error())
			w.mu.Lock()
			w.lastPri = truncate(err.Error(), 200)
			w.mu.Unlock()
		}
		w.mu.Lock()
		w.stats.fallback++
		w.mu.Unlock()
	}
	text, err := w.transcribe(ctx, path, j.dur)
	if err != nil {
		return Result{}, err
	}
	return Result{Text: text, Engine: EngineWhisper, Model: w.Model, Language: w.Language}, nil
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// closeJob ends a job without a transcription (failed|skipped) and writes the feed event in the same transaction.
func (w *Worker) closeJob(ctx context.Context, j job, state, query string, args ...any) error {
	tx, err := w.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(query, args...); err != nil {
		return err
	}
	if err := process.FeedTranscription(tx, j.msgID, state, time.Now().UnixMilli()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if w.OnFeed != nil {
		w.OnFeed()
	}
	return nil
}

func (w *Worker) finish(ctx context.Context, j job, res Result, insert bool) error {
	text := res.Text
	now := time.Now().UnixMilli()
	tx, err := w.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if insert {
		if _, err := tx.Exec(`INSERT OR REPLACE INTO media_text (media_sha256, engine, model, language, text, created_ts) VALUES (?, ?, ?, ?, ?, ?)`,
			j.sha, res.Engine, nullIfEmpty(res.Model), nullIfEmpty(res.Language), text, now); err != nil {
			return err
		}
	}
	var dur any
	if j.dur.Valid {
		dur = j.dur.Int64
	}
	if _, err := tx.Exec(`UPDATE transcription_jobs SET state='done', error=NULL, model=?, language=?, duration_s=?, lease_until_ts=NULL, updated_ts=? WHERE id=?`,
		nullIfEmpty(res.Model), nullIfEmpty(res.Language), dur, now, j.id); err != nil {
		return err
	}
	if _, err := process.ReindexMedia(tx, j.sha); err != nil {
		return err
	}
	if err := process.FeedTranscription(tx, j.msgID, "done", now); err != nil {
		return err
	}
	queued := false
	if w.Webhook {
		// only if the message generated message_new (passed the filters) — same decision, without looking at the text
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
	if w.OnFeed != nil {
		w.OnFeed()
	}
	if queued && w.OnOutbox != nil {
		w.OnOutbox()
	}
	return nil
}

// jobTimeout: per-request limit for whisper, proportional to the duration (a stuck whisper must not hold the single
// queue for 15 min because of a 5 s audio). Without a known duration: the HTTP client limit.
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
		return "", fmt.Errorf("whisper: invalid response")
	}
	if out.Error != "" {
		return "", fmt.Errorf("whisper: server error")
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
