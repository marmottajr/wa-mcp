-- 0010 — per-installation chat allowlist (docs/ALLOWLIST.md). The tables always exist but are only consulted when
-- [allowlist] enabled = true. They live in archive.db: effective without a restart and included in the backups.

CREATE TABLE chat_allowlist (
  jid         TEXT PRIMARY KEY,                 -- <digits>@s.whatsapp.net or <id>@g.us
  kind        TEXT NOT NULL CHECK (kind IN ('dm','group')),
  level       TEXT NOT NULL CHECK (level IN ('read','auto')),
  label       TEXT NOT NULL DEFAULT '',         -- written by the owner (CLI)
  created_ts  INTEGER NOT NULL,
  updated_ts  INTEGER NOT NULL
);

CREATE TABLE allowlist_audit (
  id      INTEGER PRIMARY KEY,
  ts      INTEGER NOT NULL,
  action  TEXT NOT NULL CHECK (action IN ('add','set','remove')),
  jid     TEXT NOT NULL,
  level   TEXT,
  label   TEXT,
  detail  TEXT
);
CREATE INDEX ix_allowlist_audit_ts ON allowlist_audit(ts DESC);

-- Write actions waiting for the owner's approval. Media bytes are NOT here: they are frozen in a file next to the
-- uploads and payload_json holds their SHA-256.
CREATE TABLE pending_approvals (
  id            TEXT PRIMARY KEY,
  tool_name     TEXT NOT NULL,
  target_jids   TEXT NOT NULL,                  -- JSON array
  payload_json  TEXT NOT NULL,                  -- exact execution parameters
  summary       TEXT NOT NULL,
  state         TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','approved','cancelled','expired','rejected')),
  created_ts    INTEGER NOT NULL,
  expires_ts    INTEGER NOT NULL,
  resolved_ts   INTEGER,
  result_json   TEXT,                           -- never contains a group invite link
  error_text    TEXT                            -- error code only, never content
);
CREATE INDEX ix_pending_approvals_state ON pending_approvals(state, expires_ts);

-- How each send was authorized: NULL = allowlist disabled (or blocked before the check) | 'auto' | 'approved'
ALTER TABLE send_audit ADD COLUMN auth_mode TEXT;
ALTER TABLE send_audit ADD COLUMN approval_id TEXT;      -- pending_approvals.id when auth_mode='approved'
