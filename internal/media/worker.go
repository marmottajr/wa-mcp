// Package media downloads message media into the CAS on the data disk (§1.9/§3.5):
// media/ab/cd/<sha256>.<ext>, written tmp → fsync → rename, validated by sha256.
//
// Automatic pause when the disk reaches the limit (95% by default): text keeps coming in,
// only downloads stop, with an alert. Resumes on its own when there is space.
package media

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"wa-mcp/internal/alert"

	"wa-mcp/internal/wa"
)

type Client interface {
	DownloadMedia(ctx context.Context, ref wa.MediaDownloadRef) ([]byte, error)
	SendMediaRetry(ctx context.Context, ref wa.MediaDownloadRef) error
	DecryptMediaRetry(raw []byte, mediaKey []byte) (string, error)
}

type Worker struct {
	DB            *sql.DB
	MediaDir      string // /data/media
	Client        Client
	Log           *slog.Logger
	Connected     func() bool
	PauseAt       float64 // fraction of the disk used from which it pauses (0.95)
	ResumeAt      float64 // resumes below this (0.93)
	Workers       int
	OnDone        func() // wakes the transcription worker
	Alert         func(level, msg string, attrs ...any)
	RetryMaxAge   time.Duration // only requests media retry for messages more recent than this (90 days)
	RetryInterval time.Duration // minimum interval between media retry requests (20 s)
	// DiskUsage can be replaced in tests.
	DiskUsage func(path string) (used float64, err error)

	wake      chan struct{}
	once      sync.Once
	paused    atomic.Bool
	retryMu   sync.Mutex
	lastRetry time.Time
	stats     struct {
		sync.Mutex
		done, failed, retries, bytes int64
	}
}

func (w *Worker) init() {
	w.once.Do(func() {
		w.wake = make(chan struct{}, 1)
		if w.PauseAt == 0 {
			w.PauseAt = 0.95
		}
		if w.ResumeAt == 0 {
			w.ResumeAt = w.PauseAt - 0.02
		}
		if w.Workers == 0 {
			w.Workers = 2
		}
		if w.RetryMaxAge == 0 {
			w.RetryMaxAge = 90 * 24 * time.Hour
		}
		if w.RetryInterval == 0 {
			w.RetryInterval = 20 * time.Second
		}
		if w.DiskUsage == nil {
			w.DiskUsage = diskUsage
		}
		if w.Log == nil {
			w.Log = slog.Default()
		}
		if w.Alert == nil {
			w.Alert = func(level, msg string, attrs ...any) { alert.Raise(level, "media_paused_disk_full", msg, attrs...) }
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

func (w *Worker) Paused() bool { return w.paused.Load() }

func (w *Worker) Stats() map[string]any {
	w.stats.Lock()
	defer w.stats.Unlock()
	return map[string]any{"paused_disk_full": w.paused.Load(), "downloaded": w.stats.done, "failed": w.stats.failed, "media_retries": w.stats.retries, "bytes": w.stats.bytes}
}

func diskUsage(path string) (float64, error) {
	var s syscall.Statfs_t
	if err := syscall.Statfs(path, &s); err != nil {
		return 0, err
	}
	if s.Blocks == 0 {
		return 0, nil
	}
	return 1 - float64(s.Bavail)/float64(s.Blocks), nil
}

// checkDisk returns true if downloading is allowed.
func (w *Worker) checkDisk() bool {
	u, err := w.DiskUsage(w.MediaDir)
	if err != nil {
		w.Log.Warn("media: could not measure the disk", "err", err)
		return !w.paused.Load()
	}
	if !w.paused.Load() && u >= w.PauseAt {
		w.paused.Store(true)
		w.Alert("ALTO", "data disk almost full: media downloads paused (text is still being archived)", "used_pct", int(u*100))
	} else if w.paused.Load() && u < w.ResumeAt {
		w.paused.Store(false)
		w.Log.Info("media: space recovered, downloads resumed", "used_pct", int(u*100))
		alert.Resolve("media_paused_disk_full")
	}
	return !w.paused.Load()
}

func (w *Worker) Run(ctx context.Context) {
	w.init()
	now := time.Now().UnixMilli()
	_, _ = w.DB.ExecContext(ctx, `UPDATE download_jobs SET state='queued', lease_until_ts=NULL, updated_ts=? WHERE state='running'`, now)
	var wg sync.WaitGroup
	for i := 0; i < w.Workers; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); w.loop(ctx) }()
	}
	wg.Wait()
}

func (w *Worker) loop(ctx context.Context) {
	for ctx.Err() == nil {
		worked := false
		if (w.Connected == nil || w.Connected()) && w.checkDisk() {
			ok, err := w.RunOne(ctx)
			if err != nil {
				w.Log.Warn("media", "err", err)
			}
			worked = ok
		}
		if worked {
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
	id, mmID, msgID                     int64
	attempts                            int
	kind, mimetype, directPath, fileSHA string
	encSHA                              string
	mediaKey                            []byte
	fileLen                             int64
	chatJID, sender, waID               string
	fromMe                              bool
	retrySent                           bool
	msgTS                               int64
	explicit                            bool // priority 0 = explicit request (redownload_media)
}

var claimMu sync.Mutex

// RunOne handles a ready job. Returns false if there was none.
func (w *Worker) RunOne(ctx context.Context) (bool, error) {
	w.init()
	j, err := w.claim(ctx)
	if err != nil || j == nil {
		return false, err
	}
	w.process(ctx, j)
	return true, nil
}

func (w *Worker) claim(ctx context.Context) (*job, error) {
	claimMu.Lock()
	defer claimMu.Unlock()
	now := time.Now().UnixMilli()
	var j job
	var fromMe, prio int
	var retrySent sql.NullInt64
	var mt, dp, fs, es sql.NullString
	var fl sql.NullInt64
	err := w.DB.QueryRowContext(ctx, `SELECT dj.id, dj.attempts, dj.priority, dj.media_retry_sent_ts, mm.id, mm.message_id, mm.kind, mm.mimetype, mm.direct_path, mm.file_sha256, mm.file_enc_sha256,
		mm.media_key, mm.file_length, c.jid, m.sender_jid, m.wa_message_id, m.from_me, m.ts
		FROM download_jobs dj JOIN message_media mm ON mm.id=dj.message_media_id JOIN messages m ON m.id=mm.message_id JOIN chats c ON c.id=m.chat_id
		WHERE dj.state IN ('queued','retry_wait') AND dj.next_attempt_ts <= ? ORDER BY dj.priority, dj.next_attempt_ts, dj.id LIMIT 1`, now).Scan(
		&j.id, &j.attempts, &prio, &retrySent, &j.mmID, &j.msgID, &j.kind, &mt, &dp, &fs, &es, &j.mediaKey, &fl, &j.chatJID, &j.sender, &j.waID, &fromMe, &j.msgTS)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	j.mimetype, j.directPath, j.fileSHA, j.encSHA, j.fileLen, j.fromMe, j.retrySent = mt.String, dp.String, fs.String, es.String, fl.Int64, fromMe == 1, retrySent.Valid
	j.explicit = prio == 0
	_, err = w.DB.ExecContext(ctx, `UPDATE download_jobs SET state='running', attempts=attempts+1, lease_until_ts=?, updated_ts=? WHERE id=?`, now+10*60*1000, now, j.id)
	return &j, err
}

func unhex(s string) []byte {
	b, _ := hex.DecodeString(s)
	return b
}

func (j *job) ref() wa.MediaDownloadRef {
	return wa.MediaDownloadRef{Kind: j.kind, DirectPath: j.directPath, MediaKey: j.mediaKey, FileSHA256: unhex(j.fileSHA), FileEncSHA256: unhex(j.encSHA),
		FileLength: j.fileLen, MessageID: j.waID, ChatJID: j.chatJID, SenderJID: j.sender, FromMe: j.fromMe, IsGroup: strings.HasSuffix(j.chatJID, "@g.us")}
}

func backoff(attempts int) time.Duration {
	d := time.Minute << min(attempts, 10)
	if d > 24*time.Hour {
		d = 24 * time.Hour
	}
	return d
}

// retryAllowed: rate-limits media retry requests. If the limit does not allow it, the job goes back to the queue
// later (it does not expire because of the limit).
func (w *Worker) retryAllowed() bool {
	w.retryMu.Lock()
	defer w.retryMu.Unlock()
	if time.Since(w.lastRetry) < w.RetryInterval {
		return false
	}
	w.lastRetry = time.Now()
	return true
}

func (w *Worker) process(ctx context.Context, j *job) {
	dctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	data, err := w.Client.DownloadMedia(dctx, j.ref())
	now := time.Now().UnixMilli()
	switch {
	case err == nil:
		if err := w.store(ctx, j, data); err != nil {
			w.fail(ctx, j, "store: "+err.Error(), true) // e.g. SQLITE_BUSY: try again
			return
		}
		w.stats.Lock()
		w.stats.done++
		w.stats.bytes += int64(len(data))
		w.stats.Unlock()
		if w.OnDone != nil {
			w.OnDone()
		}
	case errors.Is(err, wa.ErrMediaGone):
		recent := j.explicit || time.Since(time.UnixMilli(j.msgTS)) <= w.RetryMaxAge
		// The CDN no longer has it: ask the phone to re-upload (once, only for recent media and
		// at a low rate — thousands of requests to the phone would be abnormal)
		if !j.retrySent && recent && !w.retryAllowed() {
			_, _ = w.DB.ExecContext(ctx, `UPDATE download_jobs SET state='retry_wait', next_attempt_ts=?, last_error='media_gone', lease_until_ts=NULL, updated_ts=? WHERE id=?`,
				now+w.RetryInterval.Milliseconds(), now, j.id)
			return
		}
		if j.retrySent || !recent {
			_, _ = w.DB.ExecContext(ctx, `UPDATE download_jobs SET state='expired', last_error='media_gone', lease_until_ts=NULL, updated_ts=? WHERE id=?`, now, j.id)
			_, _ = w.DB.ExecContext(ctx, `UPDATE message_media SET download_state='expired' WHERE id=?`, j.mmID)
			return
		}
		if rerr := w.Client.SendMediaRetry(dctx, j.ref()); rerr != nil {
			w.fail(ctx, j, "media_retry: "+rerr.Error(), true)
			return
		}
		w.stats.Lock()
		w.stats.retries++
		w.stats.Unlock()
		// if the phone does not respond within 24 h, it expires
		_, _ = w.DB.ExecContext(ctx, `UPDATE download_jobs SET state='retry_requested', media_retry_sent_ts=?, next_attempt_ts=?, last_error='media_gone', lease_until_ts=NULL, updated_ts=? WHERE id=?`,
			now, now+24*3600*1000, now, j.id)
	case errors.Is(err, wa.ErrMediaNoReference):
		w.fail(ctx, j, "media_no_reference", false)
		_, _ = w.DB.ExecContext(ctx, `UPDATE message_media SET download_state='not_available' WHERE id=?`, j.mmID)
	case errors.Is(err, wa.ErrMediaCorrupt):
		w.fail(ctx, j, "media_corrupt", j.attempts+1 < 3)
	default:
		w.fail(ctx, j, truncate(err.Error(), 200), true)
	}
}

func (w *Worker) fail(ctx context.Context, j *job, msg string, retry bool) {
	now := time.Now().UnixMilli()
	if retry && j.attempts+1 < 8 {
		_, _ = w.DB.ExecContext(ctx, `UPDATE download_jobs SET state='retry_wait', next_attempt_ts=?, last_error=?, lease_until_ts=NULL, updated_ts=? WHERE id=?`,
			now+backoff(j.attempts).Milliseconds(), msg, now, j.id)
		return
	}
	w.stats.Lock()
	w.stats.failed++
	w.stats.Unlock()
	_, _ = w.DB.ExecContext(ctx, `UPDATE download_jobs SET state='failed', last_error=?, lease_until_ts=NULL, updated_ts=? WHERE id=?`, msg, now, j.id)
	_, _ = w.DB.ExecContext(ctx, `UPDATE message_media SET download_state='failed' WHERE id=? AND download_state='pending'`, j.mmID)
}

// store writes to the CAS and updates the DB.
func (w *Worker) store(ctx context.Context, j *job, data []byte) error {
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	if j.fileSHA != "" && j.fileSHA != sha {
		return fmt.Errorf("sha256 differs from the announced one")
	}
	mt := Sniff(data, j.mimetype)
	ext := Ext(mt, j.kind)
	rel := filepath.Join("media", sha[:2], sha[2:4], sha+"."+ext)
	abs := filepath.Join(w.MediaDir, sha[:2], sha[2:4], sha+"."+ext)
	if err := writeAtomic(abs, data); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	tx, err := w.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO media_files (sha256, size_bytes, mimetype, ext, rel_path, stored_ts, last_verified_ts, ref_count) VALUES (?,?,?,?,?,?,?,0)
		ON CONFLICT(sha256) DO NOTHING`, sha, len(data), mt, ext, rel, now, now); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE media_files SET ref_count=ref_count+1 WHERE sha256=?`, sha); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE message_media SET media_sha256=?, download_state='done', mimetype=COALESCE(mimetype, ?) WHERE id=?`, sha, mt, j.mmID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE download_jobs SET state='done', last_error=NULL, lease_until_ts=NULL, updated_ts=? WHERE id=?`, now, j.id); err != nil {
		return err
	}
	// other messages with the same media (forwarded): they get resolved too
	if _, err := tx.Exec(`UPDATE download_jobs SET state='done', updated_ts=? WHERE state IN ('queued','retry_wait','retry_requested') AND message_media_id IN
		(SELECT id FROM message_media WHERE file_sha256=? AND media_sha256 IS NULL)`, now, sha); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE media_files SET ref_count=ref_count+(SELECT COUNT(*) FROM message_media WHERE file_sha256=?1 AND media_sha256 IS NULL) WHERE sha256=?1`, sha); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE message_media SET media_sha256=?1, download_state='done' WHERE file_sha256=?1 AND media_sha256 IS NULL`, sha); err != nil {
		return err
	}
	// transcriptions waiting for this media
	if _, err := tx.Exec(`UPDATE transcription_jobs SET media_sha256=?, state='queued', next_attempt_ts=?, updated_ts=? WHERE state='waiting_media'
		AND message_id IN (SELECT message_id FROM message_media WHERE media_sha256=?)`, sha, now, now, sha); err != nil {
		return err
	}
	return tx.Commit()
}

func writeAtomic(abs string, data []byte) error {
	if st, err := os.Stat(abs); err == nil && st.Size() == int64(len(data)) {
		return nil // already exists (CAS: same content)
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
		return err
	}
	tmp := abs + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, abs)
}

// Sniff: the real type from the content; the declared one only if the content is generic.
func Sniff(data []byte, declared string) string {
	d := http.DetectContentType(data)
	if i := strings.Index(d, ";"); i > 0 {
		d = d[:i]
	}
	if d == "application/octet-stream" || d == "text/plain" || d == "application/zip" {
		if declared != "" {
			if i := strings.Index(declared, ";"); i > 0 {
				return strings.TrimSpace(declared[:i])
			}
			return declared
		}
	}
	if d == "audio/ogg" || d == "application/ogg" {
		return "audio/ogg"
	}
	return d
}

var extByMime = map[string]string{
	"image/jpeg": "jpg", "image/png": "png", "image/webp": "webp", "image/gif": "gif", "video/mp4": "mp4", "video/3gpp": "3gp",
	"audio/ogg": "ogg", "audio/mpeg": "mp3", "audio/mp4": "m4a", "audio/aac": "aac", "audio/amr": "amr", "audio/wave": "wav",
	"application/pdf": "pdf", "text/plain": "txt", "application/zip": "zip", "video/quicktime": "mov", "video/webm": "webm",
}

func Ext(mt, kind string) string {
	if e, ok := extByMime[mt]; ok {
		return e
	}
	if exts, _ := mime.ExtensionsByType(mt); len(exts) > 0 {
		e := strings.TrimPrefix(exts[0], ".")
		if len(e) <= 5 && isAlnum(e) {
			return e
		}
	}
	return "bin"
}

func isAlnum(s string) bool {
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return s != ""
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// HandleRetry: the phone's response to a media retry (MediaRetry event stored in raw).
func (w *Worker) HandleRetry(ctx context.Context, mr *wa.MediaRetry) {
	w.init()
	if mr == nil || mr.MessageID == "" {
		return
	}
	var mmID, jobID int64
	var key []byte
	err := w.DB.QueryRowContext(ctx, `SELECT mm.id, mm.media_key, dj.id FROM messages m JOIN message_media mm ON mm.message_id=m.id JOIN download_jobs dj ON dj.message_media_id=mm.id
		WHERE m.wa_message_id=? AND dj.state IN ('retry_requested','retry_wait','queued','failed','expired') ORDER BY m.id LIMIT 1`, mr.MessageID).Scan(&mmID, &key, &jobID)
	if err != nil {
		return
	}
	now := time.Now().UnixMilli()
	dp, err := w.Client.DecryptMediaRetry(mr.Raw, key)
	if err != nil {
		state := "failed"
		if errors.Is(err, wa.ErrMediaNotOnPhone) {
			state = "expired"
		}
		_, _ = w.DB.ExecContext(ctx, `UPDATE download_jobs SET state=?, last_error=?, updated_ts=? WHERE id=?`, state, truncate(err.Error(), 200), now, jobID)
		_, _ = w.DB.ExecContext(ctx, `UPDATE message_media SET download_state=? WHERE id=?`, map[string]string{"failed": "failed", "expired": "expired"}[state], mmID)
		return
	}
	_, _ = w.DB.ExecContext(ctx, `UPDATE message_media SET direct_path=?, download_state='pending' WHERE id=?`, dp, mmID)
	_, _ = w.DB.ExecContext(ctx, `UPDATE download_jobs SET state='queued', priority=MIN(priority,1), next_attempt_ts=?, updated_ts=? WHERE id=?`, now, now, jobID)
	w.Wake()
}

// Requeue queues the retry_requested jobs whose deadline has passed (no response from the phone → expires).
func (w *Worker) ExpireStaleRetries(ctx context.Context) {
	now := time.Now().UnixMilli()
	_, _ = w.DB.ExecContext(ctx, `UPDATE message_media SET download_state='expired' WHERE id IN (SELECT message_media_id FROM download_jobs WHERE state='retry_requested' AND next_attempt_ts <= ?)`, now)
	_, _ = w.DB.ExecContext(ctx, `UPDATE download_jobs SET state='expired', updated_ts=? WHERE state='retry_requested' AND next_attempt_ts <= ?`, now, now)
}

// Requeue: explicit request (redownload_media tool). Puts the media back in the queue with
// maximum priority (0); if the CDN no longer has it, it may request a media retry from the phone even if it is
// old (the request rate limit still applies). Returns "already_ready" or "queued".
// RequeueStoreFailures: jobs that failed only due to a write error (e.g. DB busy) go back to the queue.
func RequeueStoreFailures(ctx context.Context, db *sql.DB) (int64, error) {
	now := time.Now().UnixMilli()
	r, err := db.ExecContext(ctx, `UPDATE download_jobs SET state='queued', attempts=0, next_attempt_ts=?, updated_ts=? WHERE state='failed' AND last_error LIKE 'store:%'`, now, now)
	if err != nil {
		return 0, err
	}
	_, _ = db.ExecContext(ctx, `UPDATE message_media SET download_state='pending' WHERE download_state='failed' AND id IN (SELECT message_media_id FROM download_jobs WHERE state='queued')`)
	return r.RowsAffected()
}

func Requeue(ctx context.Context, db *sql.DB, messageMediaID int64) (string, error) {
	var state string
	if err := db.QueryRowContext(ctx, `SELECT download_state FROM message_media WHERE id=?`, messageMediaID).Scan(&state); err != nil {
		return "", err
	}
	if state == "done" {
		return "already_ready", nil
	}
	now := time.Now().UnixMilli()
	r, err := db.ExecContext(ctx, `UPDATE download_jobs SET state='queued', priority=0, attempts=0, next_attempt_ts=?, media_retry_sent_ts=NULL, lease_until_ts=NULL, updated_ts=?
		WHERE message_media_id=? AND state<>'running'`, now, now, messageMediaID)
	if err != nil {
		return "", err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		if _, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO download_jobs (message_media_id, state, priority, next_attempt_ts, created_ts, updated_ts) VALUES (?, 'queued', 0, ?, ?, ?)`,
			messageMediaID, now, now, now); err != nil {
			return "", err
		}
	}
	_, err = db.ExecContext(ctx, `UPDATE message_media SET download_state='pending' WHERE id=? AND download_state IN ('expired','failed')`, messageMediaID)
	return "queued", err
}
