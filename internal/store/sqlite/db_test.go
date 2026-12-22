package sqlite

import (
	"context"
	"path/filepath"
	"testing"
)

func TestMigrateAndFTS(t *testing.T) {
	db, err := OpenArchive(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	v, err := Migrate(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	if v != 10 {
		t.Fatalf("versão %d", v)
	}
	// idempotente
	if v2, err := Migrate(context.Background(), db); err != nil || v2 != 10 {
		t.Fatalf("re-migrate: %v %d", err, v2)
	}
	var mode string
	db.QueryRow(`PRAGMA journal_mode`).Scan(&mode)
	if mode != "wal" {
		t.Fatalf("journal_mode=%s", mode)
	}
	var fk int
	db.QueryRow(`PRAGMA foreign_keys`).Scan(&fk)
	if fk != 1 {
		t.Fatal("foreign_keys off")
	}
	// FTS5: "acao" encontra "ação"; prefixo
	if _, err := db.Exec(`INSERT INTO messages_fts(rowid, body, sender_name, chat_name) VALUES (1, 'reunião sobre a ação judicial', 'João', 'Família')`); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"acao", "reuni*", "joao", `"acao judicial"`} {
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM messages_fts WHERE messages_fts MATCH ?`, q).Scan(&n); err != nil || n != 1 {
			t.Fatalf("FTS %q: n=%d err=%v", q, n, err)
		}
	}
	var ks string
	db.QueryRow(`SELECT state FROM kill_switch WHERE id=1`).Scan(&ks)
	if ks != "off" {
		t.Fatal(ks)
	}
}
