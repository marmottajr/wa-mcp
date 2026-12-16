-- 0007 — new_recipients.confirmed_by → first_sent_by.
-- The old name suggested a confirmation that never existed: the column only stores the key_id that made the first send.
ALTER TABLE new_recipients RENAME COLUMN confirmed_by TO first_sent_by;
