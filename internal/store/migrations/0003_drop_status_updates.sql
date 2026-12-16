-- 0003 — Specification v1.1 (owner decision 6): statuses/stories are NOT archived;
-- the status_updates table (and the list_status_updates tool) are removed.
DROP TABLE IF EXISTS status_updates;
