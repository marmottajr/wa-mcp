// Package sqlite opens the SQLite databases with the specification's PRAGMAs (§1.7)
// and applies the embedded migrations (forward only).
package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite" // driver "sqlite" (pure Go, FTS5 included) — see docs/SPIKES.md
	"wa-mcp/internal/store/migrations"
)

// archivePragmas follows §1.7.
var archivePragmas = []string{
	"journal_mode(WAL)",
	"synchronous(NORMAL)",
	"foreign_keys(ON)",
	"busy_timeout(5000)",
	"temp_store(MEMORY)",
	"wal_autocheckpoint(1000)",
	"mmap_size(0)",
}

func dsn(path string, pragmas []string) string {
	v := url.Values{}
	for _, p := range pragmas {
		v.Add("_pragma", p)
	}
	v.Add("_txlock", "immediate")
	return "file:" + path + "?" + v.Encode()
}

// OpenArchive opens archive.db.
func OpenArchive(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", dsn(path, archivePragmas))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(8)
	db.SetConnMaxIdleTime(5 * time.Minute)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return db, nil
}

// OpenSession opens session.db (whatsmeow). foreign_keys is mandatory.
func OpenSession(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", dsn(path, []string{"journal_mode(WAL)", "synchronous(NORMAL)", "foreign_keys(ON)", "busy_timeout(5000)", "mmap_size(0)"}))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// Migrate applies the pending migrations; returns the final version.
func Migrate(ctx context.Context, db *sql.DB) (int, error) {
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_ts INTEGER NOT NULL)`); err != nil {
		return 0, err
	}
	entries, err := migrations.FS.ReadDir(".")
	if err != nil {
		return 0, err
	}
	var names []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	cur := 0
	_ = db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version),0) FROM schema_migrations`).Scan(&cur)
	for _, n := range names {
		var v int
		if _, err := fmt.Sscanf(n, "%04d_", &v); err != nil {
			return cur, fmt.Errorf("invalid migration name %q", n)
		}
		if v <= cur {
			continue
		}
		body, err := migrations.FS.ReadFile(n)
		if err != nil {
			return cur, err
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return cur, err
		}
		if _, err := tx.ExecContext(ctx, string(body)); err != nil {
			tx.Rollback()
			return cur, fmt.Errorf("migration %s: %w", n, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version,name,applied_ts) VALUES(?,?,?)`, v, n, time.Now().UnixMilli()); err != nil {
			tx.Rollback()
			return cur, err
		}
		if err := tx.Commit(); err != nil {
			return cur, err
		}
		cur = v
	}
	return cur, nil
}
