package transcribe

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// BacklogResult é o resumo de transcribe-backlog: só contagens e duração, nunca conteúdo/JIDs/nomes.
type BacklogResult struct {
	Days               int   `json:"days"`
	Candidates         int64 `json:"candidates"`          // áudios ready no intervalo
	AlreadyTranscribed int64 `json:"already_transcribed"` // já têm media_text (mesmo sha)
	AlreadyQueued      int64 `json:"already_queued"`      // já tinham job
	Inserted           int64 `json:"inserted"`
	DurationS          int64 `json:"inserted_duration_s"` // soma da duração dos jobs inseridos
}

// EnqueueBacklog cria jobs de prioridade 2 (backfill) para áudios/PTT já descarregados
// (download_state='done', com sha) nos últimos `days` dias, sem pedir redownload nem reenvio
// ao telemóvel. Ignora expired/failed/not_available. Idempotente: não duplica jobs nem
// retranscreve o que já está em media_text.
func EnqueueBacklog(ctx context.Context, db *sql.DB, days int, now time.Time, dryRun bool) (BacklogResult, error) {
	var r BacklogResult
	if days <= 0 {
		return r, fmt.Errorf("days deve ser > 0")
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
