-- ============================================================
-- 0002 — Scope additions approved by the owner on 05/12/2026
--   1) Outbound webhook (persistent outbox, HMAC, retry)          → implementation: Stage 2c
--   2) Automatic transcription of received audio (local Whisper)  → implementation: Stage 2b; MCP get_transcription: Stage 3
--   3) Limit exemption for self-chat and chat allowlist           → implementation: Stage 4a
-- The schema goes in now (Stage 0) so destructive migrations are not needed later.
-- ============================================================

-- ---------- 1) Outbound webhook ----------
-- One row per event to deliver. Written in the SAME transaction that inserts the message
-- (transactional outbox pattern) → no event lost on kill -9.
CREATE TABLE webhook_outbox (
  id               INTEGER PRIMARY KEY,
  event_type       TEXT NOT NULL CHECK (event_type IN ('message_new','audio_transcribed')),
  message_id       INTEGER REFERENCES messages(id),
  chat_jid         TEXT NOT NULL,
  wa_message_id    TEXT NOT NULL,
  payload_json     TEXT NOT NULL,                -- exact body to send (signed at send time)
  state            TEXT NOT NULL DEFAULT 'pending'
                   CHECK (state IN ('pending','delivering','delivered','failed','dropped')),
  attempts         INTEGER NOT NULL DEFAULT 0,
  next_attempt_ts  INTEGER NOT NULL,
  last_status      INTEGER,                      -- last HTTP status
  last_error       TEXT,                         -- no message content
  created_ts       INTEGER NOT NULL,
  delivered_ts     INTEGER,
  UNIQUE (event_type, chat_jid, wa_message_id)   -- idempotency (reprocess / repeated events)
);
CREATE INDEX ix_whk_due ON webhook_outbox(state, next_attempt_ts) WHERE state IN ('pending','delivering');

-- ---------- 2) Transcription ----------
-- The text lives in media_text (engine='whisper.cpp'), keyed by the media sha256 (dedupe).
-- This table is the asynchronous queue with retry, per message.
CREATE TABLE transcription_jobs (
  id               INTEGER PRIMARY KEY,
  message_id       INTEGER NOT NULL UNIQUE REFERENCES messages(id),
  media_sha256     TEXT REFERENCES media_files(sha256),  -- filled in once the media is on disk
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

-- ---------- 3) Limit exemption (audit) ----------
-- The allowlist lives in the configuration (env WA_MCP_SEND_EXEMPT_CHATS); here we only record
-- the exemption reason on each send, so the audit stays complete.
ALTER TABLE send_audit ADD COLUMN limit_exempt TEXT;   -- NULL | 'self_chat' | 'allowlist'
