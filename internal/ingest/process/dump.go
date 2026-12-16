package process

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
)

// dumpSpec: colunas comparáveis (exclui o que os workers mudam depois: estado de download,
// transcrição, entregas de webhook) e tempos de processamento.
var DumpSpec = []struct{ table, cols, order string }{
	{"identities", "id, display_name, is_business, is_me", "id"},
	{"jids", "jid, identity_id, kind, phone_e164", "jid"},
	{"lid_pn_map", "lid_jid, pn_jid", "lid_jid, pn_jid"},
	{"contact_names", "identity_id, source, name", "identity_id, source, name"},
	{"chats", "id, jid, type, name, description, ephemeral_seconds, is_archived, is_pinned, last_message_ts", "id"},
	{"chat_participants", "chat_id, jid, role, joined_ts, left_ts", "chat_id, jid, joined_ts"},
	{"messages", "id, chat_id, wa_message_id, sender_jid, from_me, ts, type, text, current_text, caption, quoted_wa_id, quoted_message_id, is_forwarded, is_view_once, ephemeral_seconds, status, edited_ts, revoked_ts, starred, source", "id"},
	{"message_revisions", "message_id, rev_no, text, caption, edited_ts", "message_id, rev_no"},
	{"reactions", "message_id, reactor_jid, emoji, ts", "message_id, reactor_jid"},
	{"receipts", "message_id, jid, type, ts", "message_id, jid, type"},
	{"message_media", "message_id, kind, mimetype, file_name, file_length, file_sha256", "message_id"},
	{"message_mentions", "message_id, jid", "message_id, jid"},
	{"message_locations", "message_id, latitude, longitude, name", "message_id"},
	{"message_contacts", "message_id, display_name, vcard", "message_id, id"},
	{"polls", "message_id, question, options_json", "message_id"},
	{"pending_mutations", "target_chat_jid, target_wa_id, mutation_json", "id"},
}

type DumpRow struct {
	Table string
	Rows  int
	SHA   string
}

// Dump: contagem + sha256 (16 hex) por tabela derivada, para comparar vivo vs reprocess.
func Dump(ctx context.Context, db *sql.DB) ([]DumpRow, error) {
	var out []DumpRow
	for _, s := range DumpSpec {
		rows, err := db.QueryContext(ctx, `SELECT `+s.cols+` FROM `+s.table+` ORDER BY `+s.order)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", s.table, err)
		}
		cols, _ := rows.Columns()
		h := sha256.New()
		n := 0
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		for rows.Next() {
			if err := rows.Scan(ptrs...); err != nil {
				rows.Close()
				return nil, err
			}
			for _, v := range vals {
				if b, ok := v.([]byte); ok {
					v = string(b)
				}
				fmt.Fprintf(h, "%v\x1f", v)
			}
			h.Write([]byte{'\n'})
			n++
		}
		rows.Close()
		out = append(out, DumpRow{s.table, n, hex.EncodeToString(h.Sum(nil))[:16]})
	}
	return out, nil
}

// derivedTables: tudo o que a ingestão reconstrói a partir do bruto.
var derivedTables = []string{
	"messages_fts", "events_feed", "webhook_outbox", "transcription_jobs", "download_jobs", "message_media", "message_mentions", "message_revisions",
	"reactions", "receipts", "message_locations", "message_contacts", "poll_votes", "polls", "pending_mutations", "messages",
	"chat_participants", "chats", "contact_names", "lid_pn_map", "jids", "identities",
}

// ResetDerived apaga as tabelas derivadas e marca o bruto como por processar (SÓ para cópias:
// `reprocess` usa-o sobre um VACUUM INTO, nunca sobre o arquivo vivo).
func ResetDerived(ctx context.Context, db *sql.DB) error {
	// Numa cópia, as verificações de chaves estrangeiras não servem de nada e são quadráticas aqui
	// (messages.quoted_message_id não tem índice: cada linha apagada varria a tabela inteira).
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys=OFF`); err != nil {
		return err
	}
	defer conn.ExecContext(context.Background(), `PRAGMA foreign_keys=ON`)
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, t := range derivedTables {
		q := `DELETE FROM ` + t
		if t == "messages_fts" {
			q = `INSERT INTO messages_fts(messages_fts) VALUES('delete-all')`
		}
		if _, err := tx.Exec(q); err != nil {
			return fmt.Errorf("limpar %s: %w", t, err)
		}
	}
	for _, q := range []string{`UPDATE raw_events SET processed_ts=NULL`, `UPDATE history_sync_batches SET processed_ts=NULL`, `UPDATE media_files SET ref_count=0`,
		`DELETE FROM sqlite_sequence WHERE name='events_feed'`} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return tx.Commit()
}
