-- 0005 — índices para a fusão LID→número (evitam varrimentos completos por cada mapeamento novo)
CREATE INDEX IF NOT EXISTS ix_msg_quoted_sender ON messages(quoted_sender_jid) WHERE quoted_sender_jid IS NOT NULL;
CREATE INDEX IF NOT EXISTS ix_react_reactor ON reactions(reactor_jid);
CREATE INDEX IF NOT EXISTS ix_receipts_jid ON receipts(jid);
CREATE INDEX IF NOT EXISTS ix_mentions_jid ON message_mentions(jid);
CREATE INDEX IF NOT EXISTS ix_feed_actor ON events_feed(actor_jid) WHERE actor_jid IS NOT NULL;
CREATE INDEX IF NOT EXISTS ix_msg_quoted ON messages(chat_id, quoted_wa_id) WHERE quoted_wa_id IS NOT NULL AND quoted_message_id IS NULL;
