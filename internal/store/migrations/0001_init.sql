-- ============================================================
-- archive.db — schema v1 (SQLite >= 3.43, FTS5)
-- Conventions: times = INTEGER epoch in ms UTC; booleans = INTEGER 0/1;
-- SHA-256 = lowercase hex TEXT (64); JIDs = canonical TEXT without device suffix.
-- PRAGMAs on connection: journal_mode=WAL; synchronous=NORMAL; foreign_keys=ON;
--                     busy_timeout=5000; temp_store=MEMORY; mmap_size=0
-- ============================================================

-- ---------- Account (a single row) ----------
CREATE TABLE account (
  id              INTEGER PRIMARY KEY CHECK (id = 1),
  pn_jid          TEXT NOT NULL,
  lid_jid         TEXT,
  device_id       INTEGER,
  push_name       TEXT,
  device_label    TEXT,
  paired_ts       INTEGER,
  logged_out_ts   INTEGER,
  status          TEXT NOT NULL DEFAULT 'active'
                  CHECK (status IN ('active','logged_out','banned'))
);

-- ---------- Identities and JIDs ----------
-- Logical person (joins the number and LID of the same person)
CREATE TABLE identities (
  id              INTEGER PRIMARY KEY,
  display_name    TEXT,
  is_business     INTEGER NOT NULL DEFAULT 0,
  is_me           INTEGER NOT NULL DEFAULT 0,
  about           TEXT,
  created_ts      INTEGER NOT NULL,
  updated_ts      INTEGER NOT NULL
);

CREATE TABLE jids (
  jid             TEXT PRIMARY KEY,
  identity_id     INTEGER REFERENCES identities(id),
  kind            TEXT NOT NULL
                  CHECK (kind IN ('pn','lid','group','broadcast','status','newsletter','bot')),
  phone_e164      TEXT,
  first_seen_ts   INTEGER NOT NULL,
  last_seen_ts    INTEGER NOT NULL
);
CREATE INDEX ix_jids_identity ON jids(identity_id);
CREATE INDEX ix_jids_phone    ON jids(phone_e164) WHERE phone_e164 IS NOT NULL;

CREATE TABLE lid_pn_map (
  lid_jid         TEXT NOT NULL,
  pn_jid          TEXT NOT NULL,
  source          TEXT NOT NULL,              -- history_sync|message|usync|contact_action|group_notification
  observed_ts     INTEGER NOT NULL,
  PRIMARY KEY (lid_jid, pn_jid)
);

CREATE TABLE contact_names (
  id              INTEGER PRIMARY KEY,
  identity_id     INTEGER NOT NULL REFERENCES identities(id),
  source          TEXT NOT NULL,              -- address_book|push_name|verified_business|member_label
  name            TEXT NOT NULL,
  first_seen_ts   INTEGER NOT NULL,
  last_seen_ts    INTEGER NOT NULL,
  UNIQUE (identity_id, source, name)
);

-- ---------- Physical media (CAS) ----------
CREATE TABLE media_files (
  sha256          TEXT PRIMARY KEY,
  size_bytes      INTEGER NOT NULL,
  mimetype        TEXT,
  ext             TEXT,
  rel_path        TEXT NOT NULL UNIQUE,        -- media/ab/cd/<sha>.<ext>
  stored_ts       INTEGER NOT NULL,
  last_verified_ts INTEGER,
  ref_count       INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE profile_pictures (
  id              INTEGER PRIMARY KEY,
  jid             TEXT NOT NULL REFERENCES jids(jid),
  wa_picture_id   TEXT,
  media_sha256    TEXT REFERENCES media_files(sha256),
  fetched_ts      INTEGER NOT NULL,
  removed_ts      INTEGER,
  UNIQUE (jid, wa_picture_id)
);

-- ---------- Chats and groups ----------
CREATE TABLE chats (
  id                   INTEGER PRIMARY KEY,
  jid                  TEXT NOT NULL UNIQUE REFERENCES jids(jid),
  type                 TEXT NOT NULL
                       CHECK (type IN ('dm','group','community','community_announce','broadcast','status','newsletter')),
  name                 TEXT,
  description          TEXT,
  parent_community_jid TEXT,
  created_ts           INTEGER,
  created_by_jid       TEXT,
  announce_only        INTEGER NOT NULL DEFAULT 0,
  ephemeral_seconds    INTEGER,
  is_archived          INTEGER NOT NULL DEFAULT 0,
  is_pinned            INTEGER NOT NULL DEFAULT 0,
  muted_until_ts       INTEGER,
  unread_count         INTEGER,
  last_message_ts      INTEGER,
  last_message_id      INTEGER,                 -- messages.id (no FK to avoid a cycle)
  mcp_denied           INTEGER NOT NULL DEFAULT 0,  -- 1 = invisible to MCP (deny-list)
  send_blocked         INTEGER NOT NULL DEFAULT 0,  -- 1 = never send to this chat
  updated_ts           INTEGER NOT NULL
);
CREATE INDEX ix_chats_last ON chats(last_message_ts DESC);
CREATE INDEX ix_chats_type ON chats(type, last_message_ts DESC);

CREATE TABLE chat_participants (
  chat_id         INTEGER NOT NULL REFERENCES chats(id),
  jid             TEXT NOT NULL REFERENCES jids(jid),
  role            TEXT NOT NULL DEFAULT 'member' CHECK (role IN ('member','admin','superadmin')),
  joined_ts       INTEGER NOT NULL DEFAULT 0,   -- 0 = unknown
  left_ts         INTEGER,                      -- NULL = still in the group
  added_by_jid    TEXT,
  PRIMARY KEY (chat_id, jid, joined_ts)
);
CREATE INDEX ix_part_jid ON chat_participants(jid);

-- ---------- Raw (ingestion outbox; source of truth) ----------
CREATE TABLE history_sync_batches (
  id              INTEGER PRIMARY KEY,
  sync_type       TEXT NOT NULL,                -- INITIAL_BOOTSTRAP|RECENT|FULL|PUSH_NAME|ON_DEMAND|...
  chunk_order     INTEGER,
  progress        INTEGER,
  blob_path       TEXT,                         -- raw/history/YYYY/MM/<sha>.pb.zst
  blob_sha256     TEXT UNIQUE,
  conversations   INTEGER,
  messages        INTEGER,
  received_ts     INTEGER NOT NULL,
  processed_ts    INTEGER
);

CREATE TABLE raw_events (
  id              INTEGER PRIMARY KEY,
  kind            TEXT NOT NULL,                -- message|receipt|history_sync|group_info|picture|app_state|undecryptable|call|...
  wa_message_id   TEXT,
  chat_jid        TEXT,
  sender_jid      TEXT,
  event_ts        INTEGER,
  received_ts     INTEGER NOT NULL,
  payload         BLOB NOT NULL,                -- protobuf + zstd
  payload_format  TEXT NOT NULL,                -- e.g.: 'events.Message/pb+zstd'
  payload_sha256  TEXT NOT NULL UNIQUE,
  history_batch_id INTEGER REFERENCES history_sync_batches(id),
  parser_version  INTEGER,
  processed_ts    INTEGER,
  process_error   TEXT
);
CREATE INDEX ix_raw_pending ON raw_events(id) WHERE processed_ts IS NULL;
CREATE INDEX ix_raw_msg     ON raw_events(chat_jid, wa_message_id);

-- ---------- Messages ----------
CREATE TABLE messages (
  id                 INTEGER PRIMARY KEY,
  chat_id            INTEGER NOT NULL REFERENCES chats(id),
  wa_message_id      TEXT NOT NULL,
  sender_jid         TEXT NOT NULL REFERENCES jids(jid),
  sender_alt_jid     TEXT,                      -- PN if it came as LID and vice versa
  from_me            INTEGER NOT NULL,
  sent_from_device   INTEGER,                   -- 0 = phone; >0 = other device
  sent_via           TEXT,                      -- 'phone'|'other_device'|'wa-mcp' (sent by our service)
  ts                 INTEGER NOT NULL,          -- server timestamp (ms)
  type               TEXT NOT NULL,
  text               TEXT,                      -- ORIGINAL content
  current_text       TEXT,                      -- after the last edit
  caption            TEXT,
  quoted_wa_id       TEXT,
  quoted_sender_jid  TEXT,
  quoted_message_id  INTEGER REFERENCES messages(id),
  quoted_snapshot    BLOB,                      -- copy of the quote (if the original does not exist in the archive)
  is_forwarded       INTEGER NOT NULL DEFAULT 0,
  forwarding_score   INTEGER,
  is_view_once       INTEGER NOT NULL DEFAULT 0,
  ephemeral_seconds  INTEGER,
  is_broadcast       INTEGER NOT NULL DEFAULT 0,
  push_name_at_time  TEXT,
  link_preview_json  TEXT,
  system_event_json  TEXT,
  status             TEXT CHECK (status IN ('pending','server_ack','delivered','read','played')),
  edited_ts          INTEGER,
  revoked_ts         INTEGER,
  revoked_by_jid     TEXT,
  deleted_for_me_ts  INTEGER,
  starred            INTEGER NOT NULL DEFAULT 0,
  source             TEXT NOT NULL CHECK (source IN ('live','offline','history_sync','on_demand','import','sent')),
  raw_event_id       INTEGER REFERENCES raw_events(id),
  created_ts         INTEGER NOT NULL,
  updated_ts         INTEGER NOT NULL,
  UNIQUE (chat_id, sender_jid, wa_message_id)
);
CREATE INDEX ix_msg_chat_ts ON messages(chat_id, ts DESC, id DESC);
CREATE INDEX ix_msg_sender  ON messages(sender_jid, ts DESC);
CREATE INDEX ix_msg_waid    ON messages(wa_message_id);
CREATE INDEX ix_msg_type    ON messages(chat_id, type, ts DESC);
CREATE INDEX ix_msg_fromme  ON messages(from_me, ts DESC);

CREATE TABLE message_mentions (
  message_id      INTEGER NOT NULL REFERENCES messages(id),
  jid             TEXT NOT NULL,
  PRIMARY KEY (message_id, jid)
);

CREATE TABLE message_revisions (
  message_id      INTEGER NOT NULL REFERENCES messages(id),
  rev_no          INTEGER NOT NULL,             -- 0 = original
  text            TEXT,
  caption         TEXT,
  edited_ts       INTEGER NOT NULL,
  raw_event_id    INTEGER REFERENCES raw_events(id),
  PRIMARY KEY (message_id, rev_no)
);

CREATE TABLE reactions (
  message_id      INTEGER NOT NULL REFERENCES messages(id),
  reactor_jid     TEXT NOT NULL,
  emoji           TEXT,                         -- empty/NULL = removed
  ts              INTEGER NOT NULL,
  PRIMARY KEY (message_id, reactor_jid)
);

CREATE TABLE receipts (
  message_id      INTEGER NOT NULL REFERENCES messages(id),
  jid             TEXT NOT NULL,                -- in a group: each participant
  type            TEXT NOT NULL CHECK (type IN ('delivered','read','played')),
  ts              INTEGER NOT NULL,
  PRIMARY KEY (message_id, jid, type)
);

CREATE TABLE message_media (
  id              INTEGER PRIMARY KEY,
  message_id      INTEGER NOT NULL UNIQUE REFERENCES messages(id),
  kind            TEXT NOT NULL CHECK (kind IN ('image','video','gif','ptv','audio','ptt','document','sticker')),
  mimetype        TEXT,
  file_name       TEXT,
  file_length     INTEGER,
  file_sha256     TEXT,                         -- reported by WhatsApp (plaintext)
  file_enc_sha256 TEXT,
  media_key       BLOB,                         -- SENSITIVE: allows downloading from the CDN
  direct_path     TEXT,
  media_key_ts    INTEGER,
  width           INTEGER,
  height          INTEGER,
  duration_s      INTEGER,
  page_count      INTEGER,
  waveform        BLOB,
  is_animated     INTEGER,
  jpeg_thumbnail  BLOB,
  media_sha256    TEXT REFERENCES media_files(sha256),   -- NULL until downloaded
  download_state  TEXT NOT NULL DEFAULT 'pending'
                  CHECK (download_state IN ('pending','done','expired','failed','not_available'))
);
CREATE INDEX ix_mm_sha   ON message_media(media_sha256);
CREATE INDEX ix_mm_state ON message_media(download_state);

CREATE TABLE download_jobs (
  id                  INTEGER PRIMARY KEY,
  message_media_id    INTEGER NOT NULL UNIQUE REFERENCES message_media(id),
  state               TEXT NOT NULL
                      CHECK (state IN ('queued','running','done','retry_wait','retry_requested','expired','failed')),
  priority            INTEGER NOT NULL,         -- 0 = MCP request / live ... 9 = old history
  attempts            INTEGER NOT NULL DEFAULT 0,
  next_attempt_ts     INTEGER NOT NULL,
  lease_until_ts      INTEGER,
  last_http_status    INTEGER,
  last_error          TEXT,
  media_retry_sent_ts INTEGER,
  created_ts          INTEGER NOT NULL,
  updated_ts          INTEGER NOT NULL
);
CREATE INDEX ix_jobs_ready ON download_jobs(state, priority, next_attempt_ts);

CREATE TABLE message_locations (
  message_id      INTEGER PRIMARY KEY REFERENCES messages(id),
  latitude        REAL NOT NULL,
  longitude       REAL NOT NULL,
  accuracy_m      REAL,
  name            TEXT,
  address         TEXT,
  url             TEXT,
  is_live         INTEGER NOT NULL DEFAULT 0,
  live_until_ts   INTEGER
);

CREATE TABLE message_contacts (
  id              INTEGER PRIMARY KEY,
  message_id      INTEGER NOT NULL REFERENCES messages(id),
  display_name    TEXT,
  vcard           TEXT NOT NULL
);
CREATE INDEX ix_mc_msg ON message_contacts(message_id);

CREATE TABLE polls (
  message_id       INTEGER PRIMARY KEY REFERENCES messages(id),
  question         TEXT NOT NULL,
  options_json     TEXT NOT NULL,               -- [{name, sha256}]
  selectable_count INTEGER NOT NULL
);

CREATE TABLE poll_votes (
  poll_message_id INTEGER NOT NULL REFERENCES polls(message_id),
  voter_jid       TEXT NOT NULL,
  selected_json   TEXT NOT NULL,                -- '[]' = vote withdrawn
  ts              INTEGER NOT NULL,
  PRIMARY KEY (poll_message_id, voter_jid)
);

-- Mutation received before the original message (out of order)
CREATE TABLE pending_mutations (
  id              INTEGER PRIMARY KEY,
  target_chat_jid TEXT NOT NULL,
  target_wa_id    TEXT NOT NULL,
  raw_event_id    INTEGER NOT NULL REFERENCES raw_events(id),
  created_ts      INTEGER NOT NULL
);
CREATE INDEX ix_pending_target ON pending_mutations(target_chat_jid, target_wa_id);

CREATE TABLE call_log (
  id              INTEGER PRIMARY KEY,
  call_id         TEXT NOT NULL UNIQUE,
  peer_jid        TEXT NOT NULL,
  is_video        INTEGER,
  is_group        INTEGER,
  from_me         INTEGER,
  offered_ts      INTEGER,
  ended_ts        INTEGER,
  outcome         TEXT                          -- missed|rejected|answered|unknown
);

-- Stories/statuses (only populated if archive.status=true)
CREATE TABLE status_updates (
  id              INTEGER PRIMARY KEY,
  sender_jid      TEXT NOT NULL,
  wa_message_id   TEXT NOT NULL,
  ts              INTEGER NOT NULL,
  expires_ts      INTEGER,
  type            TEXT NOT NULL,
  text            TEXT,
  message_media_ref INTEGER,
  UNIQUE (sender_jid, wa_message_id)
);

-- ---------- Full-text search ----------
-- No 'content': the index is maintained by the application (rowid = messages.id).
CREATE VIRTUAL TABLE messages_fts USING fts5(
  body,                                          -- current_text + caption + file_name + (phase 2) transcription
  sender_name,
  chat_name,
  content='', contentless_delete=1,
  tokenize='unicode61 remove_diacritics 2',
  prefix='2 3 4'
);

-- Phase 2 (reserved): transcriptions and text extraction
CREATE TABLE media_text (
  media_sha256    TEXT NOT NULL REFERENCES media_files(sha256),
  engine          TEXT NOT NULL,                -- whisper.cpp|tesseract|pdftotext
  model           TEXT,
  language        TEXT,
  text            TEXT NOT NULL,
  created_ts      INTEGER NOT NULL,
  PRIMARY KEY (media_sha256, engine)
);

-- ---------- Incremental feed for MCP ----------
CREATE TABLE events_feed (
  seq             INTEGER PRIMARY KEY AUTOINCREMENT,   -- monotonic, never reused
  kind            TEXT NOT NULL
                  CHECK (kind IN ('message_new','message_edited','message_revoked','reaction','receipt','chat_update')),
  chat_id         INTEGER NOT NULL,
  message_id      INTEGER,
  actor_jid       TEXT,
  payload_json    TEXT,
  ts              INTEGER NOT NULL
);
CREATE INDEX ix_feed_chat ON events_feed(chat_id, seq);
CREATE INDEX ix_feed_ts   ON events_feed(ts);

-- ---------- Sending: outbox, audit, limits, kill switch ----------
CREATE TABLE api_keys (
  id              INTEGER PRIMARY KEY,
  key_id          TEXT NOT NULL UNIQUE,          -- public part, e.g.: 'k_7f3a9c2e'
  name            TEXT NOT NULL,                 -- e.g.: 'agent-prod'
  secret_hmac     BLOB NOT NULL,                 -- HMAC-SHA256(pepper, secret); the secret is never stored
  scopes          TEXT NOT NULL,                 -- 'read media send admin_read'
  created_ts      INTEGER NOT NULL,
  expires_ts      INTEGER,
  not_before_ts   INTEGER,
  last_used_ts    INTEGER,
  last_used_ip    TEXT,
  revoked_ts      INTEGER,
  revoked_reason  TEXT,
  replaced_by     TEXT                           -- key_id of the key that replaced it (rotation)
);

CREATE TABLE outbox (
  id                 INTEGER PRIMARY KEY,
  client_request_id  TEXT,
  key_id             TEXT NOT NULL,
  tool               TEXT NOT NULL,
  to_jid             TEXT NOT NULL,
  request_sha256     TEXT NOT NULL,              -- hash of the normalised request (detects the same ID with different content)
  state              TEXT NOT NULL CHECK (state IN ('pending','sending','sent','failed','blocked')),
  message_id         INTEGER REFERENCES messages(id),
  wa_message_id      TEXT,
  error_code         TEXT,
  created_ts         INTEGER NOT NULL,
  updated_ts         INTEGER NOT NULL,
  UNIQUE (key_id, client_request_id)
);
CREATE INDEX ix_outbox_state ON outbox(state, created_ts);

CREATE TABLE send_audit (
  id                 INTEGER PRIMARY KEY,         -- audit_id
  ts                 INTEGER NOT NULL,
  key_id             TEXT NOT NULL,
  remote_ip          TEXT,                         -- CF-Connecting-IP
  tool               TEXT NOT NULL,
  to_jid             TEXT NOT NULL,
  recipient_kind     TEXT NOT NULL CHECK (recipient_kind IN ('known','new','group')),
  content_kind       TEXT NOT NULL,                -- text|image|video|document|audio|ptt|sticker|reaction|edit|read
  content_preview    TEXT,                         -- ≤ 80 characters
  content_sha256     TEXT,
  bytes              INTEGER,
  outcome            TEXT NOT NULL CHECK (outcome IN ('pending','sent','blocked','failed')),
  block_reason       TEXT,
  client_request_id  TEXT,
  outbox_id          INTEGER REFERENCES outbox(id),
  message_id         INTEGER REFERENCES messages(id),
  latency_ms         INTEGER
);
CREATE INDEX ix_audit_ts   ON send_audit(ts DESC);
CREATE INDEX ix_audit_chat ON send_audit(to_jid, ts DESC);

-- Counters for limits (sliding windows are computed over send_audit where outcome='sent')
CREATE TABLE new_recipients (
  jid             TEXT PRIMARY KEY,
  first_sent_ts   INTEGER NOT NULL,
  confirmed_by    TEXT NOT NULL                    -- key_id
);

CREATE TABLE kill_switch (
  id              INTEGER PRIMARY KEY CHECK (id = 1),
  state           TEXT NOT NULL CHECK (state IN ('off','read_only','halt')),
  reason          TEXT,
  set_by          TEXT,                            -- 'auto:<rule>'|'key:<key_id>'|'cli'
  since_ts        INTEGER NOT NULL
);
INSERT INTO kill_switch (id, state, since_ts) VALUES (1, 'off', 0);

CREATE TABLE tool_calls (                          -- lightweight audit of ALL MCP calls
  id              INTEGER PRIMARY KEY,
  ts              INTEGER NOT NULL,
  key_id          TEXT,
  remote_ip       TEXT,
  tool            TEXT NOT NULL,
  args_redacted   TEXT,                            -- JSON without message text/base64; strings truncated to 120
  ok              INTEGER NOT NULL,
  error_code      TEXT,
  result_count    INTEGER,
  latency_ms      INTEGER
);
CREATE INDEX ix_tc_ts ON tool_calls(ts DESC);

CREATE TABLE url_tokens_used (                     -- only for single-use links
  nonce           TEXT PRIMARY KEY,
  used_ts         INTEGER NOT NULL,
  expires_ts      INTEGER NOT NULL
);

CREATE TABLE uploads (
  upload_id       TEXT PRIMARY KEY,
  key_id          TEXT NOT NULL,
  file_name       TEXT NOT NULL,                   -- already sanitised
  mime            TEXT NOT NULL,
  expected_size   INTEGER NOT NULL,
  expected_sha256 TEXT,
  tmp_path        TEXT,
  state           TEXT NOT NULL CHECK (state IN ('reserved','uploaded','used','expired')),
  created_ts      INTEGER NOT NULL,
  expires_ts      INTEGER NOT NULL
);

-- ---------- State and operation ----------
CREATE TABLE sync_state (
  key             TEXT PRIMARY KEY,                -- last_connected_ts, full_sync_done, schema_version, ...
  value           TEXT NOT NULL,
  updated_ts      INTEGER NOT NULL
);

CREATE TABLE connection_log (
  id              INTEGER PRIMARY KEY,
  ts              INTEGER NOT NULL,
  event           TEXT NOT NULL,                   -- connected|disconnected|logged_out|temp_ban|stream_replaced|client_outdated|at_risk|...
  detail          TEXT
);
CREATE INDEX ix_conn_ts ON connection_log(ts DESC);
