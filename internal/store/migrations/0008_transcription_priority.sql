-- 0008 — prioridade na fila de transcrição.
-- 0 = tempo real (mensagem recente), 1 = pedido a pedido (MCP get_transcription), 2 = atrasado/backfill
-- (mensagem antiga entregue tarde, p.ex. depois de a sessão ter estado em baixo).
-- O worker serve 0 → 1 → 2 e dá uma vaga ao 1/2 a cada 4 trabalhos seguidos de prioridade 0 (sem starvation).
ALTER TABLE transcription_jobs ADD COLUMN priority INTEGER NOT NULL DEFAULT 0 CHECK (priority IN (0,1,2));
DROP INDEX IF EXISTS ix_tj_due;
CREATE INDEX ix_tj_due ON transcription_jobs(state, priority, next_attempt_ts) WHERE state IN ('queued','running','waiting_media');
