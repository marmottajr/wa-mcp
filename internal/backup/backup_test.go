package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/marmottajr/whatsapp-mcp/internal/store/sqlite"
)

func seed(t *testing.T, dir string) (media string, live string) {
	t.Helper()
	live = filepath.Join(dir, "live.db")
	db, err := sqlite.OpenArchive(live)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := sqlite.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	must := func(q string, a ...any) {
		if _, err := db.Exec(q, a...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	must(`INSERT INTO jids (jid, kind, first_seen_ts, last_seen_ts) VALUES ('1@s.whatsapp.net','pn',1,1)`)
	must(`INSERT INTO chats (jid, type, updated_ts) VALUES ('1@s.whatsapp.net','dm',1)`)
	media = filepath.Join(dir, "media")
	for i := 1; i <= 30; i++ {
		must(`INSERT INTO messages (chat_id, wa_message_id, sender_jid, from_me, ts, type, text, current_text, source, created_ts, updated_ts) VALUES (1, ?, '1@s.whatsapp.net', 0, ?, 'text', ?, ?, 'live', 1, 1)`,
			fmt.Sprint("M", i), 1000+i, fmt.Sprintf("conversa importante número%d sobre faturação", i), fmt.Sprintf("conversa importante número%d sobre faturação", i))
		must(`INSERT INTO messages_fts(rowid, body, sender_name, chat_name) VALUES (?, ?, 'x', 'y')`, i, fmt.Sprintf("conversa importante número%d sobre faturação", i))
	}
	for i := 0; i < 12; i++ {
		data := []byte(fmt.Sprint("ficheiro de média ", i))
		h := sha256.Sum256(data)
		sha := hex.EncodeToString(h[:])
		rel := fmt.Sprintf("media/%s/%s/%s.bin", sha[:2], sha[2:4], sha)
		p := filepath.Join(media, strings.TrimPrefix(rel, "media/"))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
		must(`INSERT INTO media_files (sha256, size_bytes, mimetype, ext, rel_path, stored_ts) VALUES (?,?,?,?,?,1)`, sha, len(data), "application/octet-stream", "bin", rel)
	}
	return media, live
}

func TestSnapshotRestoreVerify(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	media, live := seed(t, dir)
	db, _ := sqlite.OpenArchive(live)
	defer db.Close()
	out := filepath.Join(dir, "snaps")
	// escrita concorrente durante o snapshot não pode estragá-lo
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			_, _ = db.Exec(`INSERT INTO connection_log (ts, event) VALUES (?, 'x')`, i)
		}
	}()
	m, err := Snapshot(ctx, db, out, 2, time.Unix(1_800_000_000, 0))
	<-done
	if err != nil {
		t.Fatal(err)
	}
	if !m.IntegrityOK || m.Tables["messages"] != 30 || m.ZstBytes == 0 {
		t.Fatalf("%+v", m)
	}
	// retenção: 3 snapshots, ficam 2; ficheiros alheios intactos
	_ = os.WriteFile(filepath.Join(out, "reprocess.db"), []byte("x"), 0o600)
	for i := 1; i <= 2; i++ {
		if _, err := Snapshot(ctx, db, out, 2, time.Unix(1_800_000_000+int64(i)*60, 0)); err != nil {
			t.Fatal(err)
		}
	}
	es, _ := os.ReadDir(out)
	var zst, other int
	for _, e := range es {
		switch {
		case strings.HasSuffix(e.Name(), ".db.zst"):
			zst++
		case e.Name() == "reprocess.db":
			other++
		case strings.HasPrefix(e.Name(), ".tmp-"):
			t.Fatal("tmp esquecido")
		}
	}
	if zst != 2 || other != 1 {
		t.Fatalf("zst=%d other=%d %v", zst, other, es)
	}

	// restauro do snapshot mais recente (manifesto próprio) para um sítio novo
	latest := filepath.Join(out, "archive-"+time.Unix(1_800_000_120, 0).UTC().Format("20060102-150405")+".db.zst")
	to := filepath.Join(dir, "restored", "archive.db")
	_ = os.MkdirAll(filepath.Dir(to), 0o755)
	mm, err := LoadManifest(latest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(ctx, latest, to); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(ctx, latest, to); err == nil {
		t.Fatal("devia recusar sobrescrever")
	}
	r, err := Verify(ctx, to, media, mm, 200, 20)
	if err != nil {
		t.Fatal(err)
	}
	if !r.OK || r.MediaSample != 12 || r.MediaOK != 12 || r.FTSQueries != 20 || r.FTSHits != 20 || !r.FTSIntegrityOK {
		t.Fatalf("%+v", r)
	}
	// corrupção do backup é detetada
	b, _ := os.ReadFile(latest)
	b[len(b)/2] ^= 0xff
	bad := filepath.Join(out, "archive-20990101-000000.db.zst")
	_ = os.WriteFile(bad, b, 0o600)
	mb, _ := os.ReadFile(strings.TrimSuffix(latest, ".db.zst") + ".manifest.json")
	_ = os.WriteFile(strings.TrimSuffix(bad, ".db.zst")+".manifest.json", mb, 0o600)
	if _, err := Restore(ctx, bad, filepath.Join(dir, "restored", "bad.db")); err == nil {
		t.Fatal("backup corrompido aceite")
	}
	// média em falta/adulterada é detetada
	for _, e := range mustGlob(t, media) {
		_ = os.WriteFile(e, []byte("adulterado"), 0o644)
		break
	}
	r, _ = Verify(ctx, to, media, mm, 200, 0)
	if r.OK || r.MediaBad != 1 {
		t.Fatalf("%+v", r)
	}
}

func mustGlob(t *testing.T, root string) []string {
	var out []string
	_ = filepath.Walk(root, func(p string, i os.FileInfo, _ error) error {
		if i != nil && !i.IsDir() {
			out = append(out, p)
		}
		return nil
	})
	return out
}
