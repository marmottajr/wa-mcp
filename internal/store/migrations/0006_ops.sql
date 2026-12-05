-- 0006 — Etapa 5 (operação): índice em quoted_message_id, alertas persistentes e registo das execuções de backup.

-- Fusões/consultas "quem cita esta mensagem" sem varrimento completo (pendente da Etapa 3).
CREATE INDEX IF NOT EXISTS ix_msg_quoted_id ON messages(quoted_message_id) WHERE quoted_message_id IS NOT NULL;

-- Alertas: um aberto por código (reabrir = atualizar last_ts/count). Texto fixo, nunca conteúdo de mensagens.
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

-- Cada execução dos scripts de backup/restauro regista-se aqui (via `wa-mcp backup-report`).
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
