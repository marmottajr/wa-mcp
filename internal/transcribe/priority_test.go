package transcribe

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"wa-mcp/internal/store/sqlite"
)

type prioEnv struct {
	db    *sql.DB
	w     *Worker
	mu    sync.Mutex
	order []string // etiquetas pela ordem em que o whisper recebeu os áudios
	label map[string]string
	next  int
}

func newPrioEnv(t *testing.T) *prioEnv {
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
		`INSERT INTO jids (jid, kind, first_seen_ts, last_seen_ts) VALUES ('1555911111111@s.whatsapp.net','pn',0,0)`,
		`INSERT INTO chats (id, jid, type, updated_ts) VALUES (1,'1555911111111@s.whatsapp.net','dm',0)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	e := &prioEnv{db: db, label: map[string]string{}}
	mediaDir := filepath.Join(dir, "media")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(1 << 20)
		name := strings.TrimSuffix(r.MultipartForm.File["file"][0].Filename, ".ogg")
		e.mu.Lock()
		e.order = append(e.order, e.label[name])
		e.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "texto"})
	}))
	t.Cleanup(srv.Close)
	e.w = &Worker{DB: db, MediaDir: mediaDir, URL: srv.URL, Model: "m", Language: "pt", Webhook: true}
	return e
}

// add cria uma mensagem de áudio com ts (ms) e um job em fila com a prioridade dada.
func (e *prioEnv) add(t *testing.T, label string, ts int64, prio int) int64 {
	e.next++
	id := int64(e.next)
	sha := fmt.Sprintf("%064x", id)
	mediaDir := e.w.MediaDir
	_ = os.MkdirAll(filepath.Join(mediaDir, sha[:2], sha[2:4]), 0o755)
	_ = os.WriteFile(filepath.Join(mediaDir, sha[:2], sha[2:4], sha+".ogg"), []byte("OggS"), 0o644)
	e.label[sha] = label
	for _, q := range []string{
		fmt.Sprintf(`INSERT INTO messages (id, chat_id, wa_message_id, sender_jid, from_me, ts, type, source, created_ts, updated_ts) VALUES (%d,1,'W%d','1555911111111@s.whatsapp.net',0,%d,'ptt','live',0,0)`, id, id, ts),
		fmt.Sprintf(`INSERT INTO media_files (sha256, size_bytes, rel_path, stored_ts) VALUES ('%s', 4, 'media/%s/%s/%s.ogg', 0)`, sha, sha[:2], sha[2:4], sha),
		fmt.Sprintf(`INSERT INTO message_media (message_id, kind, media_sha256, download_state, duration_s) VALUES (%d,'ptt','%s','done',5)`, id, sha),
		fmt.Sprintf(`INSERT INTO transcription_jobs (message_id, media_sha256, state, priority, next_attempt_ts, created_ts, updated_ts) VALUES (%d,'%s','queued',%d,0,%d,0)`, id, sha, prio, id),
		fmt.Sprintf(`INSERT INTO webhook_outbox (event_type, message_id, chat_jid, wa_message_id, payload_json, next_attempt_ts, created_ts) VALUES ('message_new',%d,'1555911111111@s.whatsapp.net','W%d','{}',0,0)`, id, id),
	} {
		if _, err := e.db.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	return id
}

func (e *prioEnv) drain(t *testing.T) []string {
	for i := 0; i < 100; i++ {
		ok, err := e.w.RunOne(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
	}
	return e.order
}

// O caso reportado: áudios antigos (backfill) na fila e chega um áudio novo → o novo passa à frente.
func TestLiveAudioJumpsAheadOfBackfill(t *testing.T) {
	e := newPrioEnv(t)
	for i := 1; i <= 5; i++ {
		e.add(t, fmt.Sprintf("old%d", i), int64(i)*1000, 2)
	}
	e.add(t, "LIVE", 9_000_000, 0)
	got := strings.Join(e.drain(t), ",")
	// o live primeiro; depois o backfill com as mensagens mais recentes primeiro
	if want := "LIVE,old5,old4,old3,old2,old1"; got != want {
		t.Fatalf("ordem %s, esperava %s", got, want)
	}
}

// Sem starvation total: com muitos live em fila, o backfill avança 1 em cada 5.
func TestBackfillNotStarved(t *testing.T) {
	e := newPrioEnv(t)
	e.add(t, "B1", 1000, 2)
	e.add(t, "B2", 2000, 2)
	for i := 1; i <= 10; i++ {
		e.add(t, fmt.Sprintf("L%d", i), 9_000_000+int64(i), 0)
	}
	got := strings.Join(e.drain(t), ",")
	if want := "L1,L2,L3,L4,B2,L5,L6,L7,L8,B1,L9,L10"; got != want {
		t.Fatalf("ordem %s, esperava %s", got, want)
	}
}

// Pedido a pedido (get_transcription) fica entre o tempo real e o backfill.
func TestOnDemandBetweenLiveAndBackfill(t *testing.T) {
	e := newPrioEnv(t)
	e.add(t, "B", 1000, 2)
	e.add(t, "OD", 500, 1)
	e.add(t, "L", 9_000_000, 0)
	if got, want := strings.Join(e.drain(t), ","), "L,OD,B"; got != want {
		t.Fatalf("ordem %s, esperava %s", got, want)
	}
}

// Só backfill na fila: é servido normalmente (o contador de live não bloqueia nada) e gera o webhook.
func TestBackfillOnlyIsServedAndWebhooked(t *testing.T) {
	e := newPrioEnv(t)
	e.add(t, "B", 1000, 2)
	if got := strings.Join(e.drain(t), ","); got != "B" {
		t.Fatal(got)
	}
	var n int
	_ = e.db.QueryRow(`SELECT count(*) FROM webhook_outbox WHERE event_type='audio_transcribed'`).Scan(&n)
	if n != 1 {
		t.Fatalf("audio_transcribed = %d", n)
	}
}

func TestJobTimeout(t *testing.T) {
	cases := []struct {
		dur  sql.NullInt64
		want time.Duration
	}{
		{sql.NullInt64{}, 20 * time.Minute},                           // sem duração
		{sql.NullInt64{Int64: 0, Valid: true}, 20 * time.Minute},      // duração inválida = desconhecida
		{sql.NullInt64{Int64: 5, Valid: true}, 5 * time.Minute},       // nota curta: mínimo
		{sql.NullInt64{Int64: 300, Valid: true}, 12 * time.Minute},    // 5 min: 2 min + 2×300 s
		{sql.NullInt64{Int64: 1200, Valid: true}, 42 * time.Minute},   // 20 min
		{sql.NullInt64{Int64: 1800, Valid: true}, 60 * time.Minute},   // 30 min (MaxSeconds): teto
		{sql.NullInt64{Int64: 100000, Valid: true}, 60 * time.Minute}, // teto
	}
	for _, c := range cases {
		if got := jobTimeout(c.dur); got != c.want {
			t.Errorf("jobTimeout(%v) = %v, esperado %v", c.dur, got, c.want)
		}
	}
	// o cliente HTTP por omissão não pode cortar antes do teto
	w := &Worker{}
	w.init()
	if w.HTTP.Timeout < whisperMaxTimeout {
		t.Fatalf("http timeout %v < teto %v", w.HTTP.Timeout, whisperMaxTimeout)
	}
}
