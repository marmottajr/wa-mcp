package media

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"path/filepath"
	"time"
)

// StoreCAS writes bytes (e.g. media SENT by this service) to the CAS and to media_files with ref_count=0.
// Ingestion of the sent message finds the sha256 and marks the media as 'done' without downloading it again.
func StoreCAS(ctx context.Context, db *sql.DB, mediaDir string, data []byte, declared, kind string) (string, error) {
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	mt := Sniff(data, declared)
	ext := Ext(mt, kind)
	rel := filepath.Join("media", sha[:2], sha[2:4], sha+"."+ext)
	abs := filepath.Join(mediaDir, sha[:2], sha[2:4], sha+"."+ext)
	if err := writeAtomic(abs, data); err != nil {
		return "", err
	}
	now := time.Now().UnixMilli()
	_, err := db.ExecContext(ctx, `INSERT INTO media_files (sha256, size_bytes, mimetype, ext, rel_path, stored_ts, last_verified_ts, ref_count) VALUES (?,?,?,?,?,?,?,0)
		ON CONFLICT(sha256) DO NOTHING`, sha, len(data), mt, ext, rel, now, now)
	return sha, err
}
