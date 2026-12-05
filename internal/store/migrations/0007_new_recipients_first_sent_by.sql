-- 0007 — new_recipients.confirmed_by → first_sent_by.
-- O nome antigo sugeria uma confirmação que nunca existiu: a coluna só guarda o key_id que fez o primeiro envio.
ALTER TABLE new_recipients RENAME COLUMN confirmed_by TO first_sent_by;
