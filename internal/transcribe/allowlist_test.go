package transcribe

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"wa-mcp/internal/allowlist"
	"wa-mcp/internal/store/sqlite"
)

// audio_transcribed follows the allowlist at the moment the transcription ends; the transcription itself always happens.
func TestAllowlistAudioTranscribed(t *testing.T) {
	const chat = "15550000002@s.whatsapp.net"
	ctx := context.Background()
	for _, c := range []struct {
		name, level, want string
		enabled           bool
	}{
		{"read", "read", "read", true}, {"auto", "auto", "auto", true}, {"removed", "", "", true}, {"disabled", "", "-", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			db, err := sqlite.OpenArchive(filepath.Join(dir, "a.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := sqlite.Migrate(ctx, db); err != nil {
				t.Fatal(err)
			}
			sha := strings.Repeat("ab", 32)
			p := filepath.Join(dir, "media", "ab", "ab", sha+".ogg")
			_ = os.MkdirAll(filepath.Dir(p), 0o755)
			_ = os.WriteFile(p, []byte("OggS"), 0o644)
			for _, q := range []string{
				`INSERT INTO jids (jid, kind, first_seen_ts, last_seen_ts) VALUES ('` + chat + `','pn',0,0)`,
				`INSERT INTO chats (id, jid, type, updated_ts) VALUES (1,'` + chat + `','dm',0)`,
				`INSERT INTO messages (id, chat_id, wa_message_id, sender_jid, from_me, ts, type, source, created_ts, updated_ts) VALUES (1,1,'A1','` + chat + `',0,0,'ptt','live',0,0)`,
				`INSERT INTO media_files (sha256, size_bytes, rel_path, stored_ts) VALUES ('` + sha + `', 4, 'media/ab/ab/` + sha + `.ogg', 0)`,
				`INSERT INTO message_media (message_id, kind, media_sha256, download_state, duration_s) VALUES (1,'ptt','` + sha + `','done',5)`,
				`INSERT INTO transcription_jobs (message_id, media_sha256, state, next_attempt_ts, created_ts, updated_ts) VALUES (1,'` + sha + `','queued',0,0,0)`,
				`INSERT INTO webhook_outbox (event_type, message_id, chat_jid, wa_message_id, payload_json, next_attempt_ts, created_ts) VALUES ('message_new',1,'` + chat + `','A1','{}',0,0)`,
			} {
				if _, err := db.Exec(q); err != nil {
					t.Fatal(q, err)
				}
			}
			if c.level != "" {
				if _, err := allowlist.Add(ctx, db, chat, allowlist.Level(c.level), ""); err != nil {
					t.Fatal(err)
				}
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{"text":"example"}`)) }))
			defer srv.Close()
			w := &Worker{DB: db, MediaDir: filepath.Join(dir, "media"), URL: srv.URL, Webhook: true, Allow: &allowlist.Engine{DB: db, Enabled: c.enabled}}
			if ok, err := w.RunOne(ctx); !ok || err != nil {
				t.Fatal(ok, err)
			}
			var text, got string
			_ = db.QueryRow(`SELECT text FROM media_text`).Scan(&text)
			_ = db.QueryRow(`SELECT COALESCE(json_extract(payload_json,'$.allowlist_level'),'-') FROM webhook_outbox WHERE event_type='audio_transcribed'`).Scan(&got)
			if text != "example" || got != c.want {
				t.Fatalf("text=%q level=%q want %q", text, got, c.want)
			}
		})
	}
}
