-- ============================================================
-- 0002 — Acréscimos de âmbito aprovados pelo Marcio em 05/12/2026
--   1) Webhook de saída (outbox persistente, HMAC, retry)        → implementação: Etapa 2c
--   2) Transcrição automática de áudio recebido (Whisper local)  → implementação: Etapa 2b; MCP get_transcription: Etapa 3
--   3) Isenção de limites p/ self-chat e allowlist de chats      → implementação: Etapa 4a
-- O esquema entra já (Etapa 0) para não exigir migrações destrutivas depois.
-- ============================================================

-- ---------- 1) Webhook de saída ----------
-- Uma linha por evento a entregar. Escrita na MESMA transação que insere a mensagem
-- (padrão transactional outbox) → nenhum evento perdido em kill -9.
CREATE TABLE webhook_outbox (
  id               INTEGER PRIMARY KEY,
  event_type       TEXT NOT NULL CHECK (event_type IN ('message_new','audio_transcribed')),
  message_id       INTEGER REFERENCES messages(id),
  chat_jid         TEXT NOT NULL,
  wa_message_id    TEXT NOT NULL,
  payload_json     TEXT NOT NULL,                -- corpo exato a enviar (assinado no envio)
  state            TEXT NOT NULL DEFAULT 'pending'
                   CHECK (state IN ('pending','delivering','delivered','failed','dropped')),
  attempts         INTEGER NOT NULL DEFAULT 0,
  next_attempt_ts  INTEGER NOT NULL,
  last_status      INTEGER,                      -- último HTTP status
  last_error       TEXT,                         -- sem conteúdo de mensagens
  created_ts       INTEGER NOT NULL,
  delivered_ts     INTEGER,
  UNIQUE (event_type, chat_jid, wa_message_id)   -- idempotência (reprocess / eventos repetidos)
);
CREATE INDEX ix_whk_due ON webhook_outbox(state, next_attempt_ts) WHERE state IN ('pending','delivering');

-- ---------- 2) Transcrição ----------
-- O texto fica em media_text (engine='whisper.cpp'), por sha256 da média (dedupe).
-- Esta tabela é a fila assíncrona com retry, por mensagem.
CREATE TABLE transcription_jobs (
  id               INTEGER PRIMARY KEY,
  message_id       INTEGER NOT NULL UNIQUE REFERENCES messages(id),
  media_sha256     TEXT REFERENCES media_files(sha256),  -- preenchido quando a média estiver em disco
  state            TEXT NOT NULL DEFAULT 'waiting_media'
                   CHECK (state IN ('waiting_media','queued','running','done','failed','skipped')),
  attempts         INTEGER NOT NULL DEFAULT 0,
  next_attempt_ts  INTEGER NOT NULL,
  lease_until_ts   INTEGER,
  model            TEXT,
  language         TEXT,
  duration_s       REAL,
  error            TEXT,
  created_ts       INTEGER NOT NULL,
  updated_ts       INTEGER NOT NULL
);
CREATE INDEX ix_tj_due ON transcription_jobs(state, next_attempt_ts) WHERE state IN ('queued','running','waiting_media');

-- ---------- 3) Isenção de limites (auditoria) ----------
-- A allowlist vive na configuração (env WA_MCP_SEND_EXEMPT_CHATS); aqui só se regista
-- o motivo da isenção em cada envio, para a auditoria continuar completa.
ALTER TABLE send_audit ADD COLUMN limit_exempt TEXT;   -- NULL | 'self_chat' | 'allowlist'
