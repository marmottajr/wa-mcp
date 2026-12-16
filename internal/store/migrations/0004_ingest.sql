-- 0004 — Stage 2 (ingestion)
-- Out-of-order mutations: the original requires raw_event_id, but mutations coming from history sync do not
-- have their own raw_event. A new table stores the canonical mutation (JSON, no secrets).
DROP TABLE IF EXISTS pending_mutations;
CREATE TABLE pending_mutations (
  id              INTEGER PRIMARY KEY,
  target_chat_jid TEXT NOT NULL,
  target_wa_id    TEXT NOT NULL,
  mutation_json   TEXT NOT NULL,
  raw_event_id    INTEGER REFERENCES raw_events(id),
  created_ts      INTEGER NOT NULL
);
CREATE INDEX ix_pending_target ON pending_mutations(target_chat_jid, target_wa_id);

CREATE INDEX IF NOT EXISTS ix_msg_chat_waid ON messages(chat_id, wa_message_id);
CREATE INDEX IF NOT EXISTS ix_hsb_pending ON history_sync_batches(received_ts) WHERE processed_ts IS NULL;
CREATE INDEX IF NOT EXISTS ix_raw_pending_ts ON raw_events(received_ts, id) WHERE processed_ts IS NULL;
CREATE INDEX IF NOT EXISTS ix_mm_filesha ON message_media(file_sha256);
CREATE INDEX IF NOT EXISTS ix_lidpn_pn ON lid_pn_map(pn_jid);
