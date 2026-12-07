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

// Regressão (07/12/2026): numa mensagem de grupo a chave de remetente (SKDM) e o conteúdo chegam como
// dois eventos com o MESMO id; o segundo era descartado como «reentrega» e a mensagem perdia-se.
func TestSameIDDifferentPayloadBothSaved(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	ev := func(payload string) wa.Event {
		suffix := payload
		return wa.Event{Kind: wa.EvMessage, WAMessageID: "ID1", ChatJID: "1555900000000-1@g.us", SenderJID: "1555911111111@s.whatsapp.net",
			Payload: []byte(payload), PayloadFormat: "test", DedupeSuffix: suffix}
	}
	for i, p := range []string{"so-chave", "conteudo"} {
		ins, err := s.SaveEvent(ctx, ev(p))
		if err != nil || !ins {
			t.Fatalf("evento %d: inserido=%v err=%v", i, ins, err)
		}
	}
	// reentrega do mesmo evento continua deduplicada, mesmo com o payload ligeiramente diferente
	re := ev("conteudo")
	re.Payload = []byte("conteudo-retry")
	if ins, _ := s.SaveEvent(ctx, re); ins {
		t.Fatal("reentrega devia ser ignorada")
	}
	var n int
	_ = s.DB.QueryRow(`SELECT count(*) FROM raw_events WHERE kind='message'`).Scan(&n)
	if n != 2 {
		t.Fatalf("eventos=%d", n)
	}
}
