-- 0009 — gestão de grupos (escopo `groups`): as operações usam a MESMA auditoria (send_audit, content_kind group_*)
-- e o MESMO outbox (idempotência por key_id + client_request_id) dos envios.
ALTER TABLE send_audit ADD COLUMN participants INTEGER;      -- nº de participantes pedidos (add/remove/promote/demote/create)
ALTER TABLE send_audit ADD COLUMN participants_new INTEGER;  -- dos quais desconhecidos do arquivo (add/create; limite próprio)
ALTER TABLE send_audit ADD COLUMN targets TEXT;              -- JIDs dos participantes (csv) — só no banco, como to_jid; nunca nos logs
ALTER TABLE outbox ADD COLUMN result_json TEXT;              -- resultado devolvido (repetição idempotente); NUNCA guarda o link de convite
CREATE INDEX ix_audit_kind_ts ON send_audit(content_kind, ts DESC);
