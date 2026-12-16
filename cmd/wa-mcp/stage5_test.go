package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"wa-mcp/internal/alert"
	"wa-mcp/internal/killswitch"
	"wa-mcp/internal/mcpserver"
	"wa-mcp/internal/state"
	"wa-mcp/internal/store/sqlite"
)

func TestHealthTick(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, _ := sqlite.OpenArchive(filepath.Join(dir, "a.db"))
	defer db.Close()
	if _, err := sqlite.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	hub := &alert.Hub{DB: db}
	st := state.New("t")
	ks := &killswitch.KS{DB: db}
	deps := &mcpserver.Deps{DB: db, MediaDir: dir, DBDir: dir}
	started := time.Now().Add(-48 * time.Hour)
	var off time.Time
	codes := func() map[string]bool {
		m := map[string]bool{}
		for _, a := range hub.OpenAlerts(ctx) {
			m[a.Code] = true
		}
		return m
	}
	// offline for 11 min + there has never been a backup and the service started 48 h ago
	st.SetState("connecting")
	off = time.Now().Add(-11 * time.Minute)
	healthTick(ctx, hub, st, ks, deps, started, 30, &off)
	c := codes()
	if !c["offline_10min"] || !c["backup_stale"] {
		t.Fatalf("%v", c)
	}
	// reconnects and there is a recent backup → closes
	st.SetState("online")
	_, _ = db.Exec(`INSERT INTO backup_runs (ts, kind, ok) VALUES (?, 'db', 1)`, time.Now().UnixMilli())
	healthTick(ctx, hub, st, ks, deps, started, 30, &off)
	if c = codes(); len(c) != 0 {
		t.Fatalf("%v", c)
	}
	// last run failed; restore failed; kill switch active
	_, _ = db.Exec(`INSERT INTO backup_runs (ts, kind, ok, detail) VALUES (?, 'files', 0, 'x')`, time.Now().UnixMilli()+1)
	_, _ = db.Exec(`INSERT INTO backup_runs (ts, kind, ok) VALUES (?, 'drill', 0)`, time.Now().UnixMilli()+2)
	_, _ = ks.Engage(ctx, "read_only", "teste", "cli")
	healthTick(ctx, hub, st, ks, deps, started, 30, &off)
	if c = codes(); !c["backup_failed"] || !c["restore_drill_failed"] || !c["kill_switch_on"] || c["backup_stale"] {
		t.Fatalf("%v", c)
	}
	// old backup (40 h) → stale
	_, _ = db.Exec(`DELETE FROM backup_runs`)
	_, _ = db.Exec(`INSERT INTO backup_runs (ts, kind, ok) VALUES (?, 'db', 1)`, time.Now().Add(-40*time.Hour).UnixMilli())
	healthTick(ctx, hub, st, ks, deps, time.Now(), 30, &off)
	if c = codes(); !c["backup_stale"] {
		t.Fatalf("%v", c)
	}
}
