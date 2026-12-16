-- 0004 — Etapa 2 (ingestão)
-- Mutações fora de ordem: o original exige raw_event_id, mas mutações vindas do history sync não
-- têm raw_event próprio. Nova tabela guarda a mutação canónica (JSON, sem segredos).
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
