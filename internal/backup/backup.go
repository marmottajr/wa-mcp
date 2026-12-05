// Package backup: snapshot consistente do archive.db (VACUUM INTO, nunca cópia do WAL vivo), restauro e
// verificação. O restic (no anfitrião, em contentor) copia depois os ficheiros .db.zst + manifesto,
// a média (CAS) e o bruto. session.db NUNCA entra aqui (equivale à conta).
package backup

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/marmottajr/whatsapp-mcp/internal/store/sqlite"
)

type Manifest struct {
	Created       string           `json:"created_utc"`
	File          string           `json:"file"` // archive-AAAAMMDD-HHMMSS.db.zst
	SchemaVersion int              `json:"schema_version"`
	DBBytes       int64            `json:"db_bytes"`
	DBSHA256      string           `json:"db_sha256"`
	ZstBytes      int64            `json:"zst_bytes"`
	ZstSHA256     string           `json:"zst_sha256"`
	Tables        map[string]int64 `json:"tables"`
	MaxFeedSeq    int64            `json:"events_feed_max_seq"`
	IntegrityOK   bool             `json:"integrity_ok"`
}

var snapRe = regexp.MustCompile(`^archive-\d{8}-\d{6}\.db\.zst$`)

// Snapshot: VACUUM INTO (leitura consistente com o serviço a escrever) → integrity_check → contagens →
// zstd → manifesto. Só escreve em outDir. keep>0: mantém os N snapshots mais recentes (só ficheiros archive-*).
func Snapshot(ctx context.Context, live *sql.DB, outDir string, keep int, now time.Time) (*Manifest, error) {
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return nil, err
	}
	stamp := now.UTC().Format("20060102-150405")
	tmp := filepath.Join(outDir, ".tmp-archive-"+stamp+".db")
	_ = os.Remove(tmp)
	defer os.Remove(tmp)
	if _, err := live.ExecContext(ctx, `VACUUM INTO ?`, tmp); err != nil {
		return nil, fmt.Errorf("vacuum into: %w", err)
	}
	cp, err := sqlite.OpenArchive(tmp)
	if err != nil {
		return nil, err
	}
	m := &Manifest{Created: now.UTC().Format(time.RFC3339), File: "archive-" + stamp + ".db.zst", Tables: map[string]int64{}}
	if m.IntegrityOK, err = integrity(ctx, cp); err != nil || !m.IntegrityOK {
		cp.Close()
		return nil, fmt.Errorf("integrity_check falhou na cópia: %v", err)
	}
	_ = cp.QueryRowContext(ctx, `SELECT COALESCE(MAX(version),0) FROM schema_migrations`).Scan(&m.SchemaVersion)
	if m.Tables, err = TableCounts(ctx, cp); err != nil {
		cp.Close()
		return nil, err
	}
	_ = cp.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM events_feed`).Scan(&m.MaxFeedSeq)
	// fecha e faz checkpoint para o ficheiro ficar completo (VACUUM INTO já o escreve sem WAL)
	_, _ = cp.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	cp.Close()
	_ = os.Remove(tmp + "-wal")
	_ = os.Remove(tmp + "-shm")

	dst := filepath.Join(outDir, m.File)
	zst, dbHash, dbN, zHash, zN, err := compress(tmp, dst+".part")
	_ = zst
	if err != nil {
		os.Remove(dst + ".part")
		return nil, err
	}
	m.DBBytes, m.DBSHA256, m.ZstBytes, m.ZstSHA256 = dbN, dbHash, zN, zHash
	if err := os.Rename(dst+".part", dst); err != nil {
		return nil, err
	}
	mb, _ := json.MarshalIndent(m, "", "  ")
	if err := writeFileSync(strings.TrimSuffix(dst, ".db.zst")+".manifest.json", mb); err != nil {
		return nil, err
	}
	if keep > 0 {
		prune(outDir, keep)
	}
	return m, nil
}

func compress(src, dst string) (any, string, int64, string, int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return nil, "", 0, "", 0, err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, "", 0, "", 0, err
	}
	zh, dh := sha256.New(), sha256.New()
	cw := &countW{w: io.MultiWriter(out, zh)}
	enc, err := zstd.NewWriter(cw, zstd.WithEncoderLevel(zstd.SpeedDefault))
	if err != nil {
		out.Close()
		return nil, "", 0, "", 0, err
	}
	n, err := io.Copy(io.MultiWriter(enc, dh), in)
	if err == nil {
		err = enc.Close()
	}
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, "", 0, "", 0, err
	}
	return nil, hex.EncodeToString(dh.Sum(nil)), n, hex.EncodeToString(zh.Sum(nil)), cw.n, nil
}

type countW struct {
	w io.Writer
	n int64
}

func (c *countW) Write(p []byte) (int, error) { n, err := c.w.Write(p); c.n += int64(n); return n, err }

func writeFileSync(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// prune apaga só archive-*.db.zst e o manifesto correspondente, mantendo os `keep` mais recentes.
func prune(dir string, keep int) {
	es, _ := os.ReadDir(dir)
	var names []string
	for _, e := range es {
		if snapRe.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for i := 0; i < len(names)-keep; i++ {
		_ = os.Remove(filepath.Join(dir, names[i]))
		_ = os.Remove(filepath.Join(dir, strings.TrimSuffix(names[i], ".db.zst")+".manifest.json"))
	}
}

func integrity(ctx context.Context, db *sql.DB) (bool, error) {
	rows, err := db.QueryContext(ctx, `PRAGMA integrity_check`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	ok := true
	n := 0
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		n++
		if s != "ok" {
			ok = false
		}
	}
	return ok && n > 0, rows.Err()
}

// TableCounts: contagem de linhas de todas as tabelas (inclui as sombra do FTS5, que também têm de coincidir).
func TableCounts(ctx context.Context, db *sql.DB) (map[string]int64, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		names = append(names, n)
	}
	rows.Close()
	out := map[string]int64{}
	for _, n := range names {
		var c int64
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM "`+strings.ReplaceAll(n, `"`, ``)+`"`).Scan(&c); err != nil {
			return nil, fmt.Errorf("contar %s: %w", n, err)
		}
		out[n] = c
	}
	return out, nil
}

// Restore: descomprime para `to` (que não pode existir), validando sha256 (se houver manifesto) e integrity_check.
func Restore(ctx context.Context, from, to string) (*Manifest, error) {
	if _, err := os.Stat(to); err == nil {
		return nil, fmt.Errorf("o destino %s já existe: recusado (apague-o conscientemente antes)", to)
	}
	var m *Manifest
	if b, err := os.ReadFile(strings.TrimSuffix(from, ".db.zst") + ".manifest.json"); err == nil {
		m = &Manifest{}
		if err := json.Unmarshal(b, m); err != nil {
			return nil, fmt.Errorf("manifesto ilegível: %w", err)
		}
	}
	in, err := os.Open(from)
	if err != nil {
		return nil, err
	}
	defer in.Close()
	zh := sha256.New()
	dec, err := zstd.NewReader(io.TeeReader(in, zh))
	if err != nil {
		return nil, err
	}
	defer dec.Close()
	tmp := to + ".restoring"
	_ = os.Remove(tmp)
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	dh := sha256.New()
	_, err = io.Copy(io.MultiWriter(out, dh), dec)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return nil, err
	}
	if m != nil {
		if hex.EncodeToString(zh.Sum(nil)) != m.ZstSHA256 || hex.EncodeToString(dh.Sum(nil)) != m.DBSHA256 {
			os.Remove(tmp)
			return nil, errors.New("sha256 não coincide com o manifesto (backup corrompido?)")
		}
	}
	db, err := sqlite.OpenArchive(tmp)
	if err != nil {
		os.Remove(tmp)
		return nil, err
	}
	ok, err := integrity(ctx, db)
	_, _ = db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	db.Close()
	if err != nil || !ok {
		os.Remove(tmp)
		return nil, fmt.Errorf("integrity_check falhou: %v", err)
	}
	_ = os.Remove(tmp + "-wal")
	_ = os.Remove(tmp + "-shm")
	if err := os.Rename(tmp, to); err != nil {
		return nil, err
	}
	return m, nil
}

type VerifyReport struct {
	IntegrityOK    bool     `json:"integrity_ok"`
	TablesChecked  int      `json:"tables_checked"`
	TableMismatch  []string `json:"table_mismatch,omitempty"`
	FeedSeqOK      bool     `json:"events_feed_ok"`
	FTSIntegrityOK bool     `json:"fts_integrity_ok"`
	FTSQueries     int      `json:"fts_queries"`
	FTSHits        int      `json:"fts_queries_with_hits"`
	MediaSample    int      `json:"media_sample"`
	MediaOK        int      `json:"media_hash_ok"`
	MediaMissing   int      `json:"media_missing"`
	MediaBad       int      `json:"media_hash_bad"`
	OK             bool     `json:"ok"`
}

// Verify: integrity_check, contagens por tabela == manifesto, FTS (integrity-check + `fts` pesquisas com hits),
// events_feed coerente e amostra aleatória de ficheiros de média com SHA-256 == nome do CAS.
// Nunca imprime conteúdo (as pesquisas usam palavras tiradas do próprio arquivo e só contam resultados).
func Verify(ctx context.Context, dbPath, mediaDir string, m *Manifest, sample, ftsN int) (*VerifyReport, error) {
	db, err := sqlite.OpenArchive(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	r := &VerifyReport{}
	if r.IntegrityOK, err = integrity(ctx, db); err != nil {
		return nil, err
	}
	counts, err := TableCounts(ctx, db)
	if err != nil {
		return nil, err
	}
	r.TableMismatch = []string{}
	if m != nil {
		for t, c := range m.Tables {
			r.TablesChecked++
			if counts[t] != c {
				r.TableMismatch = append(r.TableMismatch, fmt.Sprintf("%s:%d!=%d", t, counts[t], c))
			}
		}
		var seq int64
		_ = db.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM events_feed`).Scan(&seq)
		r.FeedSeqOK = seq == m.MaxFeedSeq
	} else {
		r.FeedSeqOK = true
	}
	// FTS5: verificação interna + pesquisas reais
	_, ferr := db.ExecContext(ctx, `INSERT INTO messages_fts(messages_fts) VALUES('integrity-check')`)
	r.FTSIntegrityOK = ferr == nil
	r.FTSQueries, r.FTSHits = ftsProbe(ctx, db, ftsN)
	// média
	if mediaDir != "" && sample > 0 {
		rows, err := db.QueryContext(ctx, `SELECT sha256, rel_path FROM media_files ORDER BY random() LIMIT ?`, sample)
		if err != nil {
			return nil, err
		}
		type f struct{ sha, rel string }
		var fs []f
		for rows.Next() {
			var x f
			_ = rows.Scan(&x.sha, &x.rel)
			fs = append(fs, x)
		}
		rows.Close()
		for _, x := range fs {
			r.MediaSample++
			h, err := fileSHA(filepath.Join(mediaDir, strings.TrimPrefix(x.rel, "media/")))
			switch {
			case err != nil:
				r.MediaMissing++
			case h != x.sha:
				r.MediaBad++
			default:
				r.MediaOK++
			}
		}
	}
	r.OK = r.IntegrityOK && len(r.TableMismatch) == 0 && r.FeedSeqOK && r.FTSIntegrityOK && r.MediaMissing == 0 && r.MediaBad == 0 &&
		(ftsN == 0 || r.FTSHits >= r.FTSQueries*9/10)
	return r, nil
}

func fileSHA(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

var wordRe = regexp.MustCompile(`[\p{L}]{6,}`)

// ftsProbe escolhe n mensagens ao acaso e pesquisa uma palavra delas no índice FTS; deve haver ≥ 1 resultado.
func ftsProbe(ctx context.Context, db *sql.DB, n int) (queries, hits int) {
	var max int64
	_ = db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM messages`).Scan(&max)
	if max == 0 || n == 0 {
		return
	}
	for tries := 0; queries < n && tries < n*40; tries++ {
		k, _ := rand.Int(rand.Reader, big.NewInt(max))
		var text sql.NullString
		if db.QueryRowContext(ctx, `SELECT COALESCE(current_text, text, caption) FROM messages WHERE id>=? AND COALESCE(current_text, text, caption) IS NOT NULL LIMIT 1`, k.Int64()+1).Scan(&text) != nil || !text.Valid {
			continue
		}
		w := wordRe.FindString(text.String)
		if w == "" {
			continue
		}
		queries++
		var c int
		if db.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT rowid FROM messages_fts WHERE messages_fts MATCH ? LIMIT 1)`, `"`+w+`"`).Scan(&c) == nil && c > 0 {
			hits++
		}
	}
	return
}

func LoadManifest(dbZst string) (*Manifest, error) {
	b, err := os.ReadFile(strings.TrimSuffix(dbZst, ".db.zst") + ".manifest.json")
	if err != nil {
		return nil, err
	}
	var m Manifest
	return &m, json.Unmarshal(b, &m)
}
