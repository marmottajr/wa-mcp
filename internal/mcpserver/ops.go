package mcpserver

import (
	"context"
	"database/sql"
	"syscall"
	"time"

	"github.com/marmottajr/whatsapp-mcp/internal/contract"
)

func (d *Deps) backupMaxAge() int {
	if d.BackupMaxAgeH > 0 {
		return d.BackupMaxAgeH
	}
	return 30
}

// opsInfo reúne alertas abertos, espaço em disco e estado dos backups (só metadados).
func opsInfo(ctx context.Context, d *Deps) ([]AlertOut, DiskOut, BackupOut) {
	al := []AlertOut{}
	for _, a := range d.Alerts.OpenAlerts(ctx) {
		al = append(al, AlertOut{Code: a.Code, Level: a.Level, Message: a.Message, Since: contract.TS(a.Since, d.Loc), Last: contract.TS(a.Last, d.Loc), Count: a.Count})
	}
	var disk DiskOut
	disk.MediaUsedPct, disk.MediaFreeGiB = DiskUsage(d.MediaDir)
	disk.DBUsedPct, disk.DBFreeGiB = DiskUsage(d.DBDir)
	if d.MediaPaused != nil {
		disk.MediaPaused = d.MediaPaused()
	}
	bk := BackupOut{MaxAgeHours: d.backupMaxAge()}
	if d.DB != nil {
		bk.LastDB = lastRun(ctx, d, "db", false)
		bk.LastFiles = lastRun(ctx, d, "files", false)
		bk.LastCheck = lastRun(ctx, d, "check", false)
		bk.LastDrill = lastRun(ctx, d, "drill", false)
		if ok := lastRun(ctx, d, "db", true); ok != nil {
			h := float64(int(time.Since(time.UnixMilli(ok.TS.TsMS)).Hours()*10)) / 10
			bk.LastOKAgeH = &h
		}
		bk.NeverRan = bk.LastDB == nil && bk.LastFiles == nil
	}
	return al, disk, bk
}

func lastRun(ctx context.Context, d *Deps, kind string, onlyOK bool) *BackupRun {
	q := `SELECT ts, ok, COALESCE(snapshot_id,''), COALESCE(bytes,0), COALESCE(duration_ms,0), COALESCE(detail,'') FROM backup_runs WHERE kind=?`
	if onlyOK {
		q += ` AND ok=1`
	}
	var ts, ok, by, dur int64
	var id, det string
	err := d.DB.QueryRowContext(ctx, q+` ORDER BY ts DESC LIMIT 1`, kind).Scan(&ts, &ok, &id, &by, &dur, &det)
	if err == sql.ErrNoRows || err != nil {
		return nil
	}
	return &BackupRun{TS: contract.TS(ts, d.Loc), OK: ok == 1, SnapshotID: id, Bytes: by, DurationS: dur / 1000, Detail: det}
}

// DiskUsage: % usado e GiB livres do sistema de ficheiros de path ("" ou erro → 0,0).
func DiskUsage(path string) (usedPct, freeGiB float64) {
	if path == "" {
		return 0, 0
	}
	var s syscall.Statfs_t
	if syscall.Statfs(path, &s) != nil || s.Blocks == 0 {
		return 0, 0
	}
	used := 1 - float64(s.Bavail)/float64(s.Blocks)
	return float64(int(used*1000)) / 10, float64(int(float64(s.Bavail)*float64(s.Bsize)/(1<<30)*10)) / 10
}
