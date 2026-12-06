package mcpserver

import (
	"context"
	"path/filepath"
	"testing"

	"wa-mcp/internal/store/sqlite"
)

// O nome de um DM é o da pessoa (agenda > comercial > push); o nome que o histórico trouxe
// para o chat só entra se não houver nome de contacto. Grupos mantêm o nome do grupo.
func TestChatNamePrecedence(t *testing.T) {
	db, err := sqlite.OpenArchive(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := sqlite.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	ex := func(q string, a ...any) {
		t.Helper()
		if _, err := db.Exec(q, a...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	ex(`INSERT INTO identities (id, display_name, is_business, is_me, created_ts, updated_ts) VALUES (1,'Contacto Exemplo',0,0,1,1)`)
	ex(`INSERT INTO jids (jid, kind, identity_id, first_seen_ts, last_seen_ts) VALUES ('1555900000001@s.whatsapp.net','pn',1,1,1)`)
	ex(`INSERT INTO chats (id, jid, type, name, updated_ts) VALUES (1,'1555900000001@s.whatsapp.net','dm','Nome do Histórico',1)`)
	ex(`INSERT INTO contact_names (identity_id, source, name, first_seen_ts, last_seen_ts) VALUES (1,'address_book','Contacto Exemplo',1,1)`)
	ex(`INSERT INTO jids (jid, kind, first_seen_ts, last_seen_ts) VALUES ('1555900000002-1@g.us','group',1,1)`)
	ex(`INSERT INTO chats (id, jid, type, name, updated_ts) VALUES (2,'1555900000002-1@g.us','group','Grupo Exemplo',1)`)
	var dm, grp string
	if err := db.QueryRow(`SELECT ` + chatNameSQL + ` FROM chats c WHERE c.id=1`).Scan(&dm); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT ` + chatNameSQL + ` FROM chats c WHERE c.id=2`).Scan(&grp); err != nil {
		t.Fatal(err)
	}
	if dm != "Contacto Exemplo" || grp != "Grupo Exemplo" {
		t.Fatalf("dm=%q grupo=%q", dm, grp)
	}
	ex(`UPDATE identities SET display_name=NULL WHERE id=1`)
	ex(`DELETE FROM contact_names`)
	if err := db.QueryRow(`SELECT ` + chatNameSQL + ` FROM chats c WHERE c.id=1`).Scan(&dm); err != nil || dm != "Nome do Histórico" {
		t.Fatalf("sem nome de contacto: %q %v", dm, err)
	}
}
