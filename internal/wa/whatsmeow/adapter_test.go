package whatsmeow

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types/events"

	"wa-mcp/internal/store/sqlite"
	"wa-mcp/internal/wa"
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

// Os eventos de saúde da ligação chegam ao supervisor com o que o watchdog precisa.
func TestDispatchKeepAliveEvents(t *testing.T) {
	var got []wa.Event
	a := &Adapter{}
	a.SetHandler(func(_ context.Context, ev wa.Event) error { got = append(got, ev); return nil })
	last := time.Now().Add(-90 * time.Second)
	a.dispatch(&events.KeepAliveTimeout{ErrorCount: 3, LastSuccess: last})
	a.dispatch(&events.KeepAliveRestored{})
	a.dispatch(&events.Disconnected{})
	if len(got) != 3 || got[0].Kind != wa.EvKeepAliveTimeout || !got[0].LastSuccess.Equal(last) || got[0].Detail != "errors=3" ||
		got[1].Kind != wa.EvKeepAliveRestored || got[2].Kind != wa.EvDisconnected {
		t.Fatalf("%+v", got)
	}
}
