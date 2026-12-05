package media

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"github.com/marmottajr/whatsapp-mcp/internal/alert"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/marmottajr/whatsapp-mcp/internal/store/sqlite"
	"github.com/marmottajr/whatsapp-mcp/internal/wa"
)

type fakeClient struct {
	data    map[string][]byte // direct_path → bytes
	gone    map[string]bool
	retries int
}

func (f *fakeClient) DownloadMedia(_ context.Context, r wa.MediaDownloadRef) ([]byte, error) {
	if f.gone[r.DirectPath] {
		return nil, wa.ErrMediaGone
	}
	return f.data[r.DirectPath], nil
}
func (f *fakeClient) SendMediaRetry(context.Context, wa.MediaDownloadRef) error {
	f.retries++
	return nil
}
func (f *fakeClient) DecryptMediaRetry(raw, key []byte) (string, error) { return string(raw), nil }

func setup(t *testing.T) (*sql.DB, string) {
	dir := t.TempDir()
	db, err := sqlite.OpenArchive(filepath.Join(dir, "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := sqlite.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO jids (jid, kind, first_seen_ts, last_seen_ts) VALUES ('351911111111@s.whatsapp.net','pn',0,0)`,
		`INSERT INTO chats (id, jid, type, updated_ts) VALUES (1,'351911111111@s.whatsapp.net','dm',0)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return db, filepath.Join(dir, "media")
}

func addMedia(t *testing.T, db *sql.DB, id int, kind, dp string, content []byte) {
	sum := sha256.Sum256(content)
	if _, err := db.Exec(`INSERT INTO messages (id, chat_id, wa_message_id, sender_jid, from_me, ts, type, source, created_ts, updated_ts)
		VALUES (?,1,?,'351911111111@s.whatsapp.net',0,?,?, 'live',0,0)`, id, "M"+dp, time.Now().UnixMilli(), kind); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO message_media (id, message_id, kind, mimetype, file_sha256, media_key, direct_path) VALUES (?,?,?,?,?,?,?)`,
		id, id, kind, "audio/ogg; codecs=opus", hex.EncodeToString(sum[:]), []byte{1}, dp); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO download_jobs (message_media_id, state, priority, next_attempt_ts, created_ts, updated_ts) VALUES (?,'queued',1,0,0,0)`, id); err != nil {
		t.Fatal(err)
	}
}

func TestDownloadCASAndTranscriptionQueued(t *testing.T) {
	db, dir := setup(t)
	ogg := append([]byte("OggS\x00\x02"), make([]byte, 100)...)
	addMedia(t, db, 1, "ptt", "/a", ogg)
	addMedia(t, db, 2, "ptt", "/b", ogg) // mesma média reencaminhada
	_, _ = db.Exec(`INSERT INTO transcription_jobs (message_id, state, next_attempt_ts, created_ts, updated_ts) VALUES (1,'waiting_media',0,0,0)`)
	fc := &fakeClient{data: map[string][]byte{"/a": ogg, "/b": ogg}}
	w := &Worker{DB: db, MediaDir: dir, Client: fc, DiskUsage: func(string) (float64, error) { return 0.5, nil }}
	w.init()
	if ok, err := w.RunOne(context.Background()); !ok || err != nil {
		t.Fatal(ok, err)
	}
	sum := sha256.Sum256(ogg)
	sha := hex.EncodeToString(sum[:])
	p := filepath.Join(dir, sha[:2], sha[2:4], sha+".ogg")
	if b, err := os.ReadFile(p); err != nil || len(b) != len(ogg) {
		t.Fatalf("CAS: %v", err)
	}
	var rel string
	var refs int
	_ = db.QueryRow(`SELECT rel_path, ref_count FROM media_files`).Scan(&rel, &refs)
	if !strings.HasPrefix(rel, "media/") || refs != 2 {
		t.Fatalf("rel=%s refs=%d", rel, refs)
	}
	var n int
	_ = db.QueryRow(`SELECT count(*) FROM download_jobs WHERE state='done'`).Scan(&n)
	if n != 2 {
		t.Fatalf("jobs done=%d (dedupe por sha)", n)
	}
	var st string
	_ = db.QueryRow(`SELECT state FROM transcription_jobs`).Scan(&st)
	if st != "queued" {
		t.Fatalf("transcrição=%s", st)
	}
	if ok, _ := w.RunOne(context.Background()); ok {
		t.Fatal("não devia haver mais jobs")
	}
}

func TestDiskFullPauses(t *testing.T) {
	db, dir := setup(t)
	addMedia(t, db, 1, "image", "/a", []byte("x"))
	used := 0.97
	alerts := 0
	w := &Worker{DB: db, MediaDir: dir, Client: &fakeClient{}, DiskUsage: func(string) (float64, error) { return used, nil },
		Alert: func(string, string, ...any) { alerts++ }}
	w.init()
	if w.checkDisk() || !w.Paused() || alerts != 1 {
		t.Fatal("devia pausar com alerta")
	}
	if w.checkDisk() || alerts != 1 {
		t.Fatal("alerta repetido")
	}
	used = 0.94 // acima do limiar de retoma (0.93): continua em pausa
	if w.checkDisk() {
		t.Fatal("histerese")
	}
	used = 0.80
	if !w.checkDisk() || w.Paused() {
		t.Fatal("devia retomar")
	}
}

func TestMediaRetryFlow(t *testing.T) {
	db, dir := setup(t)
	img := []byte("\xff\xd8\xff\xe0 jpeg")
	addMedia(t, db, 1, "image", "/old", img)
	fc := &fakeClient{data: map[string][]byte{"/new": img}, gone: map[string]bool{"/old": true}}
	w := &Worker{DB: db, MediaDir: dir, Client: fc, DiskUsage: func(string) (float64, error) { return 0.1, nil }}
	w.init()
	w.RunOne(context.Background())
	var st string
	_ = db.QueryRow(`SELECT state FROM download_jobs`).Scan(&st)
	if st != "retry_requested" || fc.retries != 1 {
		t.Fatalf("estado=%s retries=%d", st, fc.retries)
	}
	w.HandleRetry(context.Background(), &wa.MediaRetry{MessageID: "M/old", Raw: []byte("/new")})
	w.RunOne(context.Background())
	_ = db.QueryRow(`SELECT download_state FROM message_media`).Scan(&st)
	if st != "done" {
		t.Fatalf("download_state=%s", st)
	}
}

func TestSniff(t *testing.T) {
	if Sniff([]byte("\x89PNG\r\n\x1a\n...."), "image/jpeg") != "image/png" {
		t.Fatal("png")
	}
	if Sniff([]byte("????"), "application/pdf") != "application/pdf" {
		t.Fatal("declarado")
	}
	if Ext("application/x-evil/../", "document") != "bin" {
		t.Fatal("ext")
	}
}

// Etapa 5: a pausa por disco cheio abre um alerta persistente e fecha-o ao retomar; os jobs ficam em fila (não falham).
func TestDiskFullAlertLifecycle(t *testing.T) {
	db, dir := setup(t)
	addMedia(t, db, 1, "image", "/a", []byte("x"))
	hub := &alert.Hub{DB: db}
	alert.SetDefault(hub)
	defer alert.SetDefault(nil)
	used := 0.96
	w := &Worker{DB: db, MediaDir: dir, Client: &fakeClient{data: map[string][]byte{"/a": []byte("x")}}, DiskUsage: func(string) (float64, error) { return used, nil }}
	w.init()
	if w.checkDisk() {
		t.Fatal("devia pausar")
	}
	al := hub.OpenAlerts(context.Background())
	if len(al) != 1 || al[0].Code != "media_paused_disk_full" || al[0].Level != "ALTO" {
		t.Fatalf("%+v", al)
	}
	var queued int
	_ = db.QueryRow(`SELECT count(*) FROM download_jobs WHERE state='queued'`).Scan(&queued)
	if queued != 1 {
		t.Fatalf("jobs em fila=%d", queued)
	}
	used = 0.50
	if !w.checkDisk() {
		t.Fatal("devia retomar")
	}
	if al = hub.OpenAlerts(context.Background()); len(al) != 0 {
		t.Fatalf("alerta ficou aberto: %+v", al)
	}
}
