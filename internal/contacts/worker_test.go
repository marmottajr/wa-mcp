package contacts

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"wa-mcp/internal/store/sqlite"
	"wa-mcp/internal/wa"
)

type fakeSrc struct {
	entries   []wa.ContactEntry
	afterFull []wa.ContactEntry
	syncs     []bool
	err       error
}

func (f *fakeSrc) ContactSnapshot(context.Context) ([]wa.ContactEntry, error) {
	return f.entries, f.err
}
func (f *fakeSrc) SyncContactsState(_ context.Context, full bool) error {
	f.syncs = append(f.syncs, full)
	if full && f.afterFull != nil {
		f.entries = f.afterFull
	}
	return nil
}

type fakeRaw struct{ evs []wa.Event }

func (f *fakeRaw) SaveEvent(_ context.Context, ev wa.Event) (bool, error) {
	f.evs = append(f.evs, ev)
	return true, nil
}

func newWorker(t *testing.T, src Source) (*Worker, *fakeRaw) {
	t.Helper()
	db, err := sqlite.OpenArchive(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := sqlite.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	r := &fakeRaw{}
	return &Worker{DB: db, Src: src, Raw: r, Debounce: time.Millisecond}, r
}

func TestFullSyncOnlyWhenAgendaMissing(t *testing.T) {
	src := &fakeSrc{entries: []wa.ContactEntry{{JID: "1555900000001@s.whatsapp.net", PushName: "Push Exemplo"}},
		afterFull: []wa.ContactEntry{{JID: "1555900000001@s.whatsapp.net", AgendaName: "Contacto Exemplo", AltJID: "44444444@lid"}}}
	w, raw := newWorker(t, src)
	st, err := w.Once(context.Background(), true, false)
	if err != nil {
		t.Fatal(err)
	}
	if !st.FullSync || st.Agenda != 1 || st.Mapped != 1 || !st.Saved {
		t.Fatalf("stats=%+v", st)
	}
	if len(src.syncs) != 2 || src.syncs[0] || !src.syncs[1] { // incremental e depois full
		t.Fatalf("syncs=%v", src.syncs)
	}
	if len(raw.evs) != 1 || raw.evs[0].Subtype != "ContactsSnapshot" {
		t.Fatalf("eventos=%d", len(raw.evs))
	}
	// agenda já presente: nada de full sync; sem alterações → nada gravado
	st, _ = w.Once(context.Background(), false, false)
	if st.FullSync || st.Saved || len(src.syncs) != 2 || len(raw.evs) != 1 {
		t.Fatalf("segundo ciclo: %+v syncs=%v", st, src.syncs)
	}
	// forçado (evento em direto) grava de novo, mesmo sem mudanças
	st, _ = w.Once(context.Background(), false, true)
	if !st.Saved || len(raw.evs) != 2 {
		t.Fatalf("forçado: %+v", st)
	}
	// o bruto de dois lotes iguais tem de ser distinto (o bruto deduplica por conteúdo)
	if string(raw.evs[0].Payload) == string(raw.evs[1].Payload) {
		t.Fatal("lotes repetidos têm de ter payload distinto")
	}
}

func TestFullSyncAtMostOncePerDay(t *testing.T) {
	src := &fakeSrc{entries: []wa.ContactEntry{{JID: "1555900000001@s.whatsapp.net", PushName: "Push Exemplo"}}}
	w, _ := newWorker(t, src)
	for i := 0; i < 3; i++ {
		if _, err := w.Once(context.Background(), false, true); err != nil {
			t.Fatal(err)
		}
	}
	n := 0
	for _, f := range src.syncs {
		if f {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("full syncs=%d", n)
	}
}

func TestChunksAndError(t *testing.T) {
	var es []wa.ContactEntry
	for i := 0; i < chunkSize*2+1; i++ {
		es = append(es, wa.ContactEntry{JID: "1555900000001@s.whatsapp.net", AgendaName: "Contacto Exemplo"})
	}
	w, raw := newWorker(t, &fakeSrc{entries: es})
	if _, err := w.Once(context.Background(), false, false); err != nil {
		t.Fatal(err)
	}
	if len(raw.evs) != 3 {
		t.Fatalf("lotes=%d", len(raw.evs))
	}
	w2, _ := newWorker(t, &fakeSrc{err: errors.New("x")})
	if _, err := w2.Once(context.Background(), false, false); err == nil {
		t.Fatal("erro da biblioteca devia propagar")
	}
}
