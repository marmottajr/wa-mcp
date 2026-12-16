-- 0006 — Stage 5 (operation): index on quoted_message_id, persistent alerts and a log of backup runs.

-- Merges/queries "who quotes this message" without a full scan (pending from Stage 3).
CREATE INDEX IF NOT EXISTS ix_msg_quoted_id ON messages(quoted_message_id) WHERE quoted_message_id IS NOT NULL;

-- Alerts: one open per code (reopen = update last_ts/count). Fixed text, never message content.
CREATE TABLE IF NOT EXISTS alerts (
  id           INTEGER PRIMARY KEY,
  code         TEXT NOT NULL,
  level        TEXT NOT NULL CHECK (level IN ('AVISO','ALTO','CRÍTICO')),
  message      TEXT NOT NULL,
  first_ts     INTEGER NOT NULL,
  last_ts      INTEGER NOT NULL,
  count        INTEGER NOT NULL DEFAULT 1,
  resolved_ts  INTEGER
);
CREATE UNIQUE INDEX IF NOT EXISTS ux_alerts_open ON alerts(code) WHERE resolved_ts IS NULL;
CREATE INDEX IF NOT EXISTS ix_alerts_ts ON alerts(first_ts);

-- Each run of the backup/restore scripts is recorded here (via `wa-mcp backup-report`).
CREATE TABLE IF NOT EXISTS backup_runs (
  id           INTEGER PRIMARY KEY,
  ts           INTEGER NOT NULL,
  kind         TEXT NOT NULL CHECK (kind IN ('snapshot','db','files','check','drill')),
  ok           INTEGER NOT NULL,
  duration_ms  INTEGER,
  bytes        INTEGER,
  snapshot_id  TEXT,
  detail       TEXT
);
CREATE INDEX IF NOT EXISTS ix_backup_runs ON backup_runs(kind, ts);
