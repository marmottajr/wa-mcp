package transcribe

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// BacklogResult is the transcribe-backlog summary: only counts and duration, never content/JIDs/names.
type BacklogResult struct {
	Days               int   `json:"days"`
	Candidates         int64 `json:"candidates"`          // ready audio messages in the interval
	AlreadyTranscribed int64 `json:"already_transcribed"` // already have media_text (same sha)
	AlreadyQueued      int64 `json:"already_queued"`      // already had a job
	Inserted           int64 `json:"inserted"`
	DurationS          int64 `json:"inserted_duration_s"` // sum of the duration of the inserted jobs
}

// EnqueueBacklog creates priority-2 (backfill) jobs for audio/PTT already downloaded
// (download_state='done', with sha) in the last `days` days, without requesting a redownload or a resend
// from the phone. Ignores expired/failed/not_available. Idempotent: does not duplicate jobs nor
// re-transcribe what is already in media_text.
func EnqueueBacklog(ctx context.Context, db *sql.DB, days int, now time.Time, dryRun bool) (BacklogResult, error) {
	var r BacklogResult
	if days <= 0 {
		return r, fmt.Errorf("days must be > 0")
	}
	r.Days = days
	since := now.UnixMilli() - int64(days)*24*3600*1000
	nowMS := now.UnixMilli()

	err := db.QueryRowContext(ctx, `SELECT count(*) FROM message_media mm JOIN messages m ON m.id=mm.message_id
		WHERE mm.kind IN ('audio','ptt') AND mm.download_state='done' AND mm.media_sha256 IS NOT NULL AND m.ts>=?`, since).Scan(&r.Candidates)
	if err != nil {
		return r, err
	}
	err = db.QueryRowContext(ctx, `SELECT count(*) FROM message_media mm JOIN messages m ON m.id=mm.message_id
		WHERE mm.kind IN ('audio','ptt') AND mm.download_state='done' AND mm.media_sha256 IS NOT NULL AND m.ts>=?
		  AND EXISTS (SELECT 1 FROM media_text t WHERE t.media_sha256=mm.media_sha256)`, since).Scan(&r.AlreadyTranscribed)
	if err != nil {
		return r, err
	}
	err = db.QueryRowContext(ctx, `SELECT count(*) FROM message_media mm JOIN messages m ON m.id=mm.message_id
		WHERE mm.kind IN ('audio','ptt') AND mm.download_state='done' AND mm.media_sha256 IS NOT NULL AND m.ts>=?
		  AND EXISTS (SELECT 1 FROM transcription_jobs j WHERE j.message_id=mm.message_id)
		  AND NOT EXISTS (SELECT 1 FROM media_text t WHERE t.media_sha256=mm.media_sha256)`, since).Scan(&r.AlreadyQueued)
	if err != nil {
		return r, err
	}

	sel := `FROM message_media mm JOIN messages m ON m.id=mm.message_id
		WHERE mm.kind IN ('audio','ptt') AND mm.download_state='done' AND mm.media_sha256 IS NOT NULL AND m.ts>=?
		  AND NOT EXISTS (SELECT 1 FROM media_text t WHERE t.media_sha256=mm.media_sha256)
		  AND NOT EXISTS (SELECT 1 FROM transcription_jobs j WHERE j.message_id=mm.message_id)`
	_ = db.QueryRowContext(ctx, `SELECT count(*), COALESCE(SUM(mm.duration_s),0) `+sel, since).Scan(&r.Inserted, &r.DurationS)
	if dryRun {
		return r, nil
	}
	res, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO transcription_jobs
		(message_id, media_sha256, state, priority, next_attempt_ts, created_ts, updated_ts)
		SELECT mm.message_id, mm.media_sha256, 'queued', 2, ?, ?, ? `+sel, nowMS, nowMS, nowMS, since)
	if err != nil {
		return r, err
	}
	n, _ := res.RowsAffected()
	r.Inserted = n
	return r, nil
}
