package alert

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marmottajr/whatsapp-mcp/internal/store/sqlite"
)

func TestRaiseResolve(t *testing.T) {
	dir := t.TempDir()
	db, err := sqlite.OpenArchive(filepath.Join(dir, "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := sqlite.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	h := &Hub{DB: db, File: filepath.Join(dir, "alerts.jsonl")}
	h.Raise("ALTO", "x", "primeiro")
	h.Raise("ALTO", "x", "segundo") // mesmo código: atualiza, não duplica
	h.Raise("CRÍTICO", "y", "outro")
	o := h.OpenAlerts(context.Background())
	if len(o) != 2 || o[0].Code != "y" || o[1].Count != 2 {
		t.Fatalf("%+v", o)
	}
	h.Resolve("x")
	h.Resolve("x")
	if o = h.OpenAlerts(context.Background()); len(o) != 1 {
		t.Fatalf("%+v", o)
	}
	h.Raise("ALTO", "x", "de novo") // reabre como novo registo
	if o = h.OpenAlerts(context.Background()); len(o) != 2 {
		t.Fatalf("%+v", o)
	}
	b, _ := os.ReadFile(h.File)
	if n := strings.Count(string(b), "\n"); n != 4 { // raised x, raised y, resolved x, raised x
		t.Fatalf("linhas=%d\n%s", n, b)
	}
	st, _ := os.Stat(h.File)
	if st.Mode().Perm() != 0o600 {
		t.Fatal("permissões")
	}
	var nilHub *Hub
	if len(nilHub.OpenAlerts(context.Background())) != 0 {
		t.Fatal("nil")
	}
}
