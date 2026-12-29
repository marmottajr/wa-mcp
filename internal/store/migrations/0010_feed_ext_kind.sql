-- 0010 — opt-in feed event `transcription_ready` (get_updates).
-- events_feed.kind has a CHECK with a closed list, and SQLite cannot change a CHECK without rebuilding the table.
-- Additive alternative: the new events are stored with kind='chat_update' plus their real kind in ext_kind; readers use
-- COALESCE(ext_kind, kind). They share the same seq (AUTOINCREMENT), so cursors keep a single monotonic order.
-- An older binary opened on this database sees them as chat_update (not part of the default kinds).
ALTER TABLE events_feed ADD COLUMN ext_kind TEXT;
