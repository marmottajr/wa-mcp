-- 0008 — priority in the transcription queue.
-- 0 = real time (recent message), 1 = on demand (MCP get_transcription), 2 = late/backfill
-- (old message delivered late, e.g. after the session had been down).
-- The worker serves 0 → 1 → 2 and gives a slot to 1/2 every 4 consecutive priority-0 jobs (no starvation).
ALTER TABLE transcription_jobs ADD COLUMN priority INTEGER NOT NULL DEFAULT 0 CHECK (priority IN (0,1,2));
DROP INDEX IF EXISTS ix_tj_due;
CREATE INDEX ix_tj_due ON transcription_jobs(state, priority, next_attempt_ts) WHERE state IN ('queued','running','waiting_media');
