-- 0009 — group management (scope `groups`): the operations use the SAME audit (send_audit, content_kind group_*)
-- and the SAME outbox (idempotency by key_id + client_request_id) as sends.
ALTER TABLE send_audit ADD COLUMN participants INTEGER;      -- no. of participants requested (add/remove/promote/demote/create)
ALTER TABLE send_audit ADD COLUMN participants_new INTEGER;  -- of which unknown to the archive (add/create; own limit)
ALTER TABLE send_audit ADD COLUMN targets TEXT;              -- participant JIDs (csv) — only in the database, like to_jid; never in logs
ALTER TABLE outbox ADD COLUMN result_json TEXT;              -- returned result (idempotent repeat); NEVER stores the invite link
CREATE INDEX ix_audit_kind_ts ON send_audit(content_kind, ts DESC);
