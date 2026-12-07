package heal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"wa-mcp/internal/store/sqlite"
	"wa-mcp/internal/wa"
)

type fakeDec struct{}

func (fakeDec) DecodeLive(b []byte) (*wa.Parsed, error) {
	var p wa.Parsed
	return &p, json.Unmarshal(b, &p)
}

type req struct {
	chat   string
	id     string
	count  int
	fromMe bool
}

type fakeReq struct{ got []req }

func (f *fakeReq) RequestHistory(_ context.Context, chat, id, _ string, fromMe bool, _ int64, count int) error {
	f.got = append(f.got, req{chat, id, count, fromMe})
	return nil
}

const grp = "1555900000000-1@g.us"

func setup(t *testing.T) (*Worker, *fakeReq, func(chat, id string, ignored string, fromMe bool)) {
	t.Helper()
	db, err := sqlite.OpenArchive(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := sqlite.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	enc, _ := zstd.NewWriter(nil)
	n := 0
	base := time.Now().Add(-2 * time.Hour).UnixMilli()
	add := func(chat, id, ignored string, fromMe bool) {
		n++
		p := wa.Parsed{Info: wa.MsgInfo{ChatJID: chat, WAMessageID: id, SenderJID: "1555911111111@s.whatsapp.net", FromMe: fromMe, TS: time.UnixMilli(base + int64(n)*60_000)}, Ignored: ignored}
		b, _ := json.Marshal(p)
		h := sha256.Sum256([]byte(id + ignored))
		if _, err := db.Exec(`INSERT INTO raw_events (kind, wa_message_id, chat_jid, received_ts, payload, payload_format, payload_sha256) VALUES ('message',?,?,?,?,?,?)`,
			id, chat, time.Now().Add(-time.Hour).UnixMilli(), enc.EncodeAll(b, nil), "test", hex.EncodeToString(h[:])); err != nil {
			t.Fatal(err)
		}
	}
	f := &fakeReq{}
	return &Worker{DB: db, Dec: fakeDec{}, Req: f, Gap: time.Millisecond}, f, add
}

func TestOnlyKeyEventsWithoutMessageAreRequested(t *testing.T) {
	w, f, add := setup(t)
	ctx := context.Background()
	add(grp, "A", "sender_key_distribution", false)            // perdida
	add(grp, "B", "sender_key_distribution", true)             // perdida, minha
	add(grp, "C", "protocol:HISTORY_SYNC_NOTIFICATION", false) // protocolo: não é mensagem em falta
	add(grp, "D", "sender_key_distribution", false)            // tem mensagem arquivada
	if _, err := w.DB.Exec(`INSERT INTO jids (jid, kind, first_seen_ts, last_seen_ts) VALUES (?,'group',1,1)`, grp); err != nil {
		t.Fatal(err)
	}
	if _, err := w.DB.Exec(`INSERT INTO jids (jid, kind, first_seen_ts, last_seen_ts) VALUES ('1555911111111@s.whatsapp.net','pn',1,1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.DB.Exec(`INSERT INTO chats (id, jid, type, updated_ts) VALUES (1,?,'group',1)`, grp); err != nil {
		t.Fatal(err)
	}
	if _, err := w.DB.Exec(`INSERT INTO messages (chat_id, wa_message_id, sender_jid, from_me, type, ts, source, created_ts, updated_ts)
		VALUES (1,'D','1555911111111@s.whatsapp.net',0,'text',1,'live',1,1)`); err != nil {
		t.Fatal(err)
	}
	n, chats, err := w.Once(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 || chats != 1 || len(f.got) != 1 {
		t.Fatalf("n=%d chats=%d pedidos=%d", n, chats, len(f.got))
	}
	if f.got[0].count != 2*3+10 || f.got[0].id != "B" {
		t.Fatalf("pedido=%+v (âncora = a mais recente em falta)", f.got[0])
	}
	// sem mensagem posterior, a mais recente em falta repete (a mais antiga já ficou tratada) até 3 tentativas
	for i := 2; i <= 3; i++ {
		n, _, _ = w.Once(ctx)
		if n != 1 || len(f.got) != i {
			t.Fatalf("tentativa %d: n=%d pedidos=%d", i, n, len(f.got))
		}
	}
	if n, _, _ = w.Once(ctx); n != 0 || len(f.got) != 3 {
		t.Fatalf("devia desistir ao fim de 3: n=%d pedidos=%d", n, len(f.got))
	}
	// um novo evento perdido volta a pedir; entretanto chegou uma mensagem mais recente → é a âncora e fecha tudo
	add(grp, "E", "sender_key_distribution", false)
	if _, err := w.DB.Exec(`INSERT INTO messages (chat_id, wa_message_id, sender_jid, from_me, type, ts, source, created_ts, updated_ts)
		VALUES (1,'F','1555911111111@s.whatsapp.net',0,'text',?,'live',1,1)`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if n, _, _ = w.Once(ctx); n != 1 || len(f.got) != 4 || f.got[3].id != "F" {
		t.Fatalf("novo órfão: n=%d pedidos=%d %+v", n, len(f.got), f.got[len(f.got)-1])
	}
	if n, _, _ = w.Once(ctx); n != 0 || len(f.got) != 4 {
		t.Fatalf("depois de âncora posterior fica tratado: n=%d pedidos=%d", n, len(f.got))
	}
}
