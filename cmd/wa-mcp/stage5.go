package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"wa-mcp/internal/alert"
	"wa-mcp/internal/backup"
	"wa-mcp/internal/config"
	"wa-mcp/internal/killswitch"
	"wa-mcp/internal/mcpserver"
	"wa-mcp/internal/state"
)

func envInt(name string, def, min, max int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v >= min && v <= max {
		return v
	}
	return def
}

// startHealth (Stage 5): 60 s health monitor. Opens/closes alerts (alerts table + control/alerts.jsonl) that
// the agent reads via get_connection_status (alerts/warnings) and get_archive_stats. Never acts on WhatsApp.
func startHealth(ctx context.Context, cfg *config.Config, hub *alert.Hub, st *state.State, ks *killswitch.KS, deps *mcpserver.Deps, log *slog.Logger) {
	started := time.Now()
	maxAge := deps.BackupMaxAgeH
	var offlineSince time.Time
	go func() {
		t := time.NewTicker(60 * time.Second)
		defer t.Stop()
		for {
			healthTick(ctx, hub, st, ks, deps, started, maxAge, &offlineSince)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	log.Info("health monitor active", "backup_alert_after_h", maxAge)
}

func healthTick(ctx context.Context, hub *alert.Hub, st *state.State, ks *killswitch.KS, deps *mcpserver.Deps, started time.Time, maxAgeH int, offlineSince *time.Time) {
	// 1) connection: offline > 10 min
	snap := st.Get()
	if snap.State == "online" || snap.State == "stub" {
		*offlineSince = time.Time{}
		hub.Resolve("offline_10min")
	} else {
		if offlineSince.IsZero() {
			*offlineSince = time.Now()
		}
		if time.Since(*offlineSince) > 10*time.Minute {
			hub.Raise("ALTO", "offline_10min", "no connection to WhatsApp for more than 10 minutes (state: "+snap.State+")")
		}
	}
	// 2) kill switch active
	if ks != nil {
		if s, err := ks.Get(ctx); err == nil {
			if s.State != "off" {
				hub.Raise("ALTO", "kill_switch_on", "kill switch active ("+s.State+"; by "+s.SetBy+"): sending blocked until `killswitch off` on the machine")
			} else {
				hub.Resolve("kill_switch_on")
				hub.Resolve("kill_switch_auto")
			}
		}
	}
	// 3) disk
	diskAlert := func(name, path string, warn, high float64) {
		used, free := mcpserver.DiskUsage(path)
		if used == 0 && free == 0 {
			return
		}
		switch {
		case used >= high:
			hub.Raise("CRÍTICO", "disk_"+name+"_full", fmt.Sprintf("%s disk almost full (%.0f%% used, %.1f GiB free)", name, used, free))
			hub.Resolve("disk_" + name + "_high")
		case used >= warn:
			hub.Raise("AVISO", "disk_"+name+"_high", fmt.Sprintf("%s disk at %.0f%% (%.1f GiB free)", name, used, free))
			if used < high-2 {
				hub.Resolve("disk_" + name + "_full")
			}
		case used < warn-2:
			hub.Resolve("disk_" + name + "_high")
			hub.Resolve("disk_" + name + "_full")
		}
	}
	diskAlert("media", deps.MediaDir, 90, 95)
	diskAlert("db", deps.DBDir, 90, 97)
	if deps.MediaPaused != nil && !deps.MediaPaused() {
		hub.Resolve("media_paused_disk_full")
	}
	// 4) backups: the last one failed, or the last successful one is old
	if deps.DB != nil {
		var lastOK, lastTS, lastAny int64
		var lastFailed int
		_ = deps.DB.QueryRowContext(ctx, `SELECT COALESCE(MAX(ts),0) FROM backup_runs WHERE kind='db' AND ok=1`).Scan(&lastOK)
		_ = deps.DB.QueryRowContext(ctx, `SELECT COALESCE(ts,0), 1-ok FROM backup_runs WHERE kind IN ('db','files') ORDER BY ts DESC LIMIT 1`).Scan(&lastTS, &lastFailed)
		_ = deps.DB.QueryRowContext(ctx, `SELECT COALESCE(MAX(ts),0) FROM backup_runs`).Scan(&lastAny)
		ref := time.UnixMilli(lastOK)
		if lastOK == 0 {
			ref = started // there has never been a backup: grace period counted from service startup
		}
		if time.Since(ref) > time.Duration(maxAgeH)*time.Hour {
			hub.Raise("ALTO", "backup_stale", fmt.Sprintf("no completed database backup for more than %d h (see docs/RUNBOOK.md)", maxAgeH))
		} else {
			hub.Resolve("backup_stale")
		}
		if lastTS > 0 && lastFailed == 1 {
			hub.Raise("ALTO", "backup_failed", "the last backup run failed (see ~/Library/Logs/wa-mcp-backup.log on the host)")
		} else {
			hub.Resolve("backup_failed")
		}
		// failed drill/check
		var okDrill int
		if deps.DB.QueryRowContext(ctx, `SELECT ok FROM backup_runs WHERE kind='drill' ORDER BY ts DESC LIMIT 1`).Scan(&okDrill) == nil && okDrill == 0 {
			hub.Raise("ALTO", "restore_drill_failed", "the last restore drill failed")
		} else {
			hub.Resolve("restore_drill_failed")
		}
		// 5) phone inactive for ≥ 10 days (WhatsApp unlinks linked devices at 14)
		var lastEv int64
		_ = deps.DB.QueryRowContext(ctx, `SELECT COALESCE(MAX(received_ts),0) FROM raw_events`).Scan(&lastEv)
		if lastEv > 0 && time.Since(time.UnixMilli(lastEv)) > 10*24*time.Hour {
			hub.Raise("AVISO", "no_events_10d", "no WhatsApp events for more than 10 days: use the primary phone (after 14 days WhatsApp unlinks linked devices)")
		} else {
			hub.Resolve("no_events_10d")
		}
		// 6) webhook with failed deliveries
		if deps.WebhookEnabled {
			var n int
			_ = deps.DB.QueryRowContext(ctx, `SELECT count(*) FROM webhook_outbox WHERE state='failed'`).Scan(&n)
			if n > 0 {
				hub.Raise("AVISO", "webhook_failed", fmt.Sprintf("%d webhook deliveries exhausted their retries", n))
			} else {
				hub.Resolve("webhook_failed")
			}
		}
	}
}

// ---------- CLI ----------

func cmdSnapshot(ctx context.Context, cfg *config.Config, args []string) {
	fs := flag.NewFlagSet("snapshot", flag.ExitOnError)
	out := fs.String("out", cfg.Paths.SnapDir, "destination folder")
	keep := fs.Int("keep", 14, "snapshots to keep (archive-*.db.zst only)")
	fs.Parse(args)
	db := openArchive(ctx, cfg)
	defer db.Close()
	t0 := time.Now()
	m, err := backup.Snapshot(ctx, db, *out, *keep, time.Now())
	if err != nil {
		die("snapshot: %v", err)
	}
	b, _ := json.Marshal(map[string]any{"ok": true, "file": m.File, "schema_version": m.SchemaVersion, "db_bytes": m.DBBytes, "zst_bytes": m.ZstBytes,
		"messages": m.Tables["messages"], "tables": len(m.Tables), "integrity_ok": m.IntegrityOK, "seconds": int(time.Since(t0).Seconds())})
	fmt.Println(string(b))
}

// cmdRestore: decompresses a snapshot into a NEW file (refuses to overwrite). Does not touch the live archive.
func cmdRestore(ctx context.Context, cfg *config.Config, args []string) {
	fs := flag.NewFlagSet("restore", flag.ExitOnError)
	from := fs.String("from", "", "archive-YYYYMMDD-HHMMSS.db.zst")
	to := fs.String("to", filepath.Join(cfg.Paths.DBDir, "archive.db"), "destination (must not exist)")
	fs.Parse(args)
	if *from == "" {
		die("usage: wa-mcp restore --from <snapshot.db.zst> [--to /data/db/archive.db]")
	}
	m, err := backup.Restore(ctx, *from, *to)
	if err != nil {
		die("restore: %v", err)
	}
	fmt.Println(`{"ok":true,"manifest_checked":` + strconv.FormatBool(m != nil) + `}`)
}

func cmdVerifyRestore(ctx context.Context, cfg *config.Config, args []string) {
	fs := flag.NewFlagSet("verify-restore", flag.ExitOnError)
	db := fs.String("db", filepath.Join(cfg.Paths.DBDir, "archive.db"), "restored archive.db")
	mediaDir := fs.String("media", "", "restored media/ folder (optional)")
	manifest := fs.String("snapshot", "", "snapshot .db.zst whose manifest is the reference (counts)")
	sample := fs.Int("sample", 200, "media files to verify by SHA-256")
	ftsN := fs.Int("fts", 20, "FTS searches")
	fs.Parse(args)
	var m *backup.Manifest
	if *manifest != "" {
		var err error
		if m, err = backup.LoadManifest(*manifest); err != nil {
			die("manifesto: %v", err)
		}
	}
	r, err := backup.Verify(ctx, *db, *mediaDir, m, *sample, *ftsN)
	if err != nil {
		die("verify-restore: %v", err)
	}
	b, _ := json.Marshal(r)
	fmt.Println(string(b))
	if !r.OK {
		os.Exit(1)
	}
}

// cmdBackupReport: the host scripts record each run here (read by get_connection_status).
func cmdBackupReport(ctx context.Context, cfg *config.Config, args []string) {
	fs := flag.NewFlagSet("backup-report", flag.ExitOnError)
	kind := fs.String("kind", "", "snapshot|db|files|check|drill")
	ok := fs.Bool("ok", false, "successful run")
	detail := fs.String("detail", "", "short text (≤ 200)")
	bytes := fs.Int64("bytes", 0, "bytes added/processed")
	snap := fs.String("snapshot", "", "restic snapshot id")
	dur := fs.Int64("duration-ms", 0, "duration")
	fs.Parse(args)
	switch *kind {
	case "snapshot", "db", "files", "check", "drill":
	default:
		die("invalid --kind")
	}
	if len(*detail) > 200 {
		*detail = (*detail)[:200]
	}
	db := openArchive(ctx, cfg)
	defer db.Close()
	o := 0
	if *ok {
		o = 1
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO backup_runs (ts, kind, ok, duration_ms, bytes, snapshot_id, detail) VALUES (?,?,?,?,?,?,?)`,
		time.Now().UnixMilli(), *kind, o, *dur, *bytes, *snap, *detail); err != nil {
		die("%v", err)
	}
	// when a success is recorded, the corresponding alert closes immediately (without waiting for the monitor)
	h := &alert.Hub{DB: db}
	if *ok && (*kind == "db" || *kind == "files") {
		h.Resolve("backup_failed")
	}
	fmt.Println(`{"ok":true}`)
}

func cmdAlerts(ctx context.Context, cfg *config.Config, args []string) {
	db := openArchive(ctx, cfg)
	defer db.Close()
	h := &alert.Hub{DB: db}
	if len(args) >= 2 && args[0] == "resolve" {
		h.Resolve(args[1])
		fmt.Println("resolved:", args[1])
		return
	}
	for _, a := range h.OpenAlerts(ctx) {
		fmt.Printf("%-8s %-24s since %s  x%d  %s\n", a.Level, a.Code, time.UnixMilli(a.Since).Format("2006-01-02 15:04"), a.Count, a.Message)
	}
}
