package raw

import (
	"context"
	"path/filepath"
	"testing"

	"wa-mcp/internal/store/sqlite"
	"wa-mcp/internal/wa"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	db, err := sqlite.OpenArchive(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := sqlite.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	s, err := New(db, t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// Regression (07/12/2026): in a group message the sender key (SKDM) and the content arrive as
// two events with the SAME id; the second was discarded as a «redelivery» and the message was lost.
func TestSameIDDifferentPayloadBothSaved(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	ev := func(payload string) wa.Event {
		suffix := payload
		return wa.Event{Kind: wa.EvMessage, WAMessageID: "ID1", ChatJID: "1555900000000-1@g.us", SenderJID: "1555911111111@s.whatsapp.net",
			Payload: []byte(payload), PayloadFormat: "test", DedupeSuffix: suffix}
	}
	for i, p := range []string{"key-only", "content"} {
		ins, err := s.SaveEvent(ctx, ev(p))
		if err != nil || !ins {
			t.Fatalf("event %d: inserted=%v err=%v", i, ins, err)
		}
	}
	// redelivery of the same event is still deduplicated, even with a slightly different payload
	re := ev("content")
	re.Payload = []byte("content-retry")
	if ins, _ := s.SaveEvent(ctx, re); ins {
		t.Fatal("redelivery should be ignored")
	}
	var n int
	_ = s.DB.QueryRow(`SELECT count(*) FROM raw_events WHERE kind='message'`).Scan(&n)
	if n != 2 {
		t.Fatalf("events=%d", n)
	}
}
