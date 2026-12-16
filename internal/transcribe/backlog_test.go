package transcribe

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"wa-mcp/internal/store/sqlite"
)

func TestEnqueueBacklogReadyOnlyIdempotent(t *testing.T) {
	dir := t.TempDir()
	db, err := sqlite.OpenArchive(filepath.Join(dir, "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := sqlite.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	now := time.UnixMilli(1_700_000_000_000)
	for _, q := range []string{
		`INSERT INTO jids (jid, kind, first_seen_ts, last_seen_ts) VALUES ('1555911111111@s.whatsapp.net','pn',0,0)`,
		`INSERT INTO chats (id, jid, type, updated_ts) VALUES (1,'1555911111111@s.whatsapp.net','dm',0)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	add := func(id int, kind, state, sha string, ts, dur int64, hasText, hasJob bool) {
		if _, err := db.Exec(`INSERT INTO messages (id, chat_id, wa_message_id, sender_jid, from_me, ts, type, source, created_ts, updated_ts)
			VALUES (?,?,?,?,0,?,?, 'live',0,0)`, id, 1, fmt.Sprintf("W%d", id), "1555911111111@s.whatsapp.net", ts, kind); err != nil {
			t.Fatal(err)
		}
		if sha != "" {
			_, _ = db.Exec(`INSERT OR IGNORE INTO media_files (sha256, size_bytes, rel_path, stored_ts) VALUES (?,4,?,0)`, sha, "media/"+sha)
		}
		if _, err := db.Exec(`INSERT INTO message_media (message_id, kind, media_sha256, download_state, duration_s) VALUES (?,?,?,?,?)`,
			id, kind, sha, state, dur); err != nil {
			t.Fatal(err)
		}
		if hasText {
			if _, err := db.Exec(`INSERT INTO media_text (media_sha256, engine, text, created_ts) VALUES (?, 'whisper.cpp', 'já', 0)`, sha); err != nil {
				t.Fatal(err)
			}
		}
		if hasJob {
			if _, err := db.Exec(`INSERT INTO transcription_jobs (message_id, media_sha256, state, priority, next_attempt_ts, created_ts, updated_ts)
				VALUES (?,?, 'queued', 2, 0, 0, 0)`, id, sha); err != nil {
				t.Fatal(err)
			}
		}
	}
	// ready, last 60 days, no transcription
	add(1, "ptt", "done", "aa"+fmt.Sprintf("%062d", 1), now.UnixMilli()-int64(10*24*3600*1000), 12, false, false)
	add(2, "audio", "done", "aa"+fmt.Sprintf("%062d", 2), now.UnixMilli()-int64(5*24*3600*1000), 8, false, false)
	// already transcribed
	add(3, "ptt", "done", "aa"+fmt.Sprintf("%062d", 3), now.UnixMilli()-1000, 20, true, false)
	// already has a job
	add(4, "ptt", "done", "aa"+fmt.Sprintf("%062d", 4), now.UnixMilli()-2000, 9, false, true)
	// expired / failed / not_available / pending — ignored
	add(5, "ptt", "expired", "aa"+fmt.Sprintf("%062d", 5), now.UnixMilli()-1000, 7, false, false)
	add(6, "ptt", "failed", "aa"+fmt.Sprintf("%062d", 6), now.UnixMilli()-1000, 7, false, false)
	add(7, "ptt", "not_available", "aa"+fmt.Sprintf("%062d", 7), now.UnixMilli()-1000, 7, false, false)
	add(8, "ptt", "pending", "aa"+fmt.Sprintf("%062d", 8), now.UnixMilli()-1000, 7, false, false)
	// outside the window (90 days)
	add(9, "ptt", "done", "aa"+fmt.Sprintf("%062d", 9), now.UnixMilli()-int64(90*24*3600*1000), 30, false, false)
	// not audio
	add(10, "image", "done", "aa"+fmt.Sprintf("%062d", 10), now.UnixMilli()-1000, 0, false, false)

	dry, err := EnqueueBacklog(context.Background(), db, 60, now, true)
	if err != nil {
		t.Fatal(err)
	}
	if dry.Candidates != 4 || dry.AlreadyTranscribed != 1 || dry.AlreadyQueued != 1 || dry.Inserted != 2 || dry.DurationS != 20 {
		t.Fatalf("dry-run %+v", dry)
	}
	got, err := EnqueueBacklog(context.Background(), db, 60, now, false)
	if err != nil {
		t.Fatal(err)
	}
	if got.Inserted != 2 || got.DurationS != 20 {
		t.Fatalf("insert %+v", got)
	}
	var n, prio int
	_ = db.QueryRow(`SELECT count(*), min(priority) FROM transcription_jobs WHERE message_id IN (1,2)`).Scan(&n, &prio)
	if n != 2 || prio != 2 {
		t.Fatalf("jobs %d prio %d", n, prio)
	}
	again, err := EnqueueBacklog(context.Background(), db, 60, now, false)
	if err != nil {
		t.Fatal(err)
	}
	if again.Inserted != 0 || again.AlreadyQueued != 3 {
		t.Fatalf("idempotent %+v", again)
	}
}
