package whatsmeow

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/marmottajr/whatsapp-mcp/internal/store/sqlite"
)

// Spike (b): sqlstore do whatsmeow sobre modernc.org/sqlite (dialeto "sqlite") com FK ligadas.
func TestSessionStoreOnModernc(t *testing.T) {
	db, err := sqlite.OpenSession(filepath.Join(t.TempDir(), "session.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a, err := New(context.Background(), db, Options{DeviceName: "Teste", PlatformType: "DESKTOP", RequireFullSync: true})
	if err != nil {
		t.Fatal(err)
	}
	if a.IsPaired() {
		t.Fatal("dispositivo novo não devia estar emparelhado")
	}
	var fk int
	db.QueryRow(`PRAGMA foreign_keys`).Scan(&fk)
	if fk != 1 {
		t.Fatal("foreign_keys off no session.db")
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name LIKE 'whatsmeow_%'`).Scan(&n); err != nil || n < 5 {
		t.Fatalf("tabelas whatsmeow: %d %v", n, err)
	}
	if a.Version() == "" {
		t.Fatal()
	}
}
