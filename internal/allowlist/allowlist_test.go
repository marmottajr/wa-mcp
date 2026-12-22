package allowlist

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"wa-mcp/internal/store/sqlite"
)

const (
	own    = "15550000001@s.whatsapp.net"
	ownLID = "900000000000001@lid"
	alice  = "15550000002@s.whatsapp.net"
	lidA   = "900000000000002@lid"
	group  = "120363000000000001@g.us"
	// fictional Brazilian numbers: 55 + area code + [9] + 8 digits
	brLong   = "5511960000001@s.whatsapp.net"
	brShort  = "551160000001@s.whatsapp.net"
	brLand12 = "551130000001@s.whatsapp.net"
	brLand13 = "5511930000001@s.whatsapp.net"
)

func newDB(t *testing.T) (*sql.DB, *Engine) {
	t.Helper()
	db, err := sqlite.OpenArchive(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := sqlite.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	return db, &Engine{DB: db, Enabled: true, Own: func() (string, string) { return own, ownLID }}
}

func add(t *testing.T, db *sql.DB, target string, l Level) {
	t.Helper()
	if _, err := Add(context.Background(), db, target, l, ""); err != nil {
		t.Fatal(err)
	}
}

func mapLID(t *testing.T, db *sql.DB, lid, pn string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO lid_pn_map(lid_jid,pn_jid,source,observed_ts) VALUES(?,?,'message',0)`, lid, pn); err != nil {
		t.Fatal(err)
	}
}

func want(t *testing.T, e *Engine, jid string, l Level) {
	t.Helper()
	if d := e.Check(context.Background(), nil, jid); d.Level != l {
		t.Errorf("%s: want %s, got %+v", jid, l, d)
	}
}

func TestVariants(t *testing.T) {
	for _, c := range []struct{ in, alt string }{
		{brLong, brShort}, {brShort, brLong},
		{"5599999999999@s.whatsapp.net", "559999999999@s.whatsapp.net"},
		{brLand12, ""},                       // landline
		{brLand13, ""},                       // 9 + landline-like digits is not a ninth digit
		{"5510960000001@s.whatsapp.net", ""}, // area codes start at 11
		{"551010000001@s.whatsapp.net", ""},
		{"15511960000001@s.whatsapp.net", ""}, // not country code 55
		{"3511960000001@s.whatsapp.net", ""},
		{"55119600000012@s.whatsapp.net", ""}, // wrong length
		{alice, ""},
	} {
		got := Variants(c.in)
		if c.alt == "" && (len(got) != 1 || got[0] != c.in) {
			t.Errorf("%s: unexpected variants %v", c.in, got)
		}
		if c.alt != "" && (len(got) != 2 || got[1] != c.alt) {
			t.Errorf("%s: want %s, got %v", c.in, c.alt, got)
		}
	}
	if Variants("abc") != nil || Variants(group) != nil {
		t.Error("variants of something that is not a phone JID")
	}
}

func TestStrictest(t *testing.T) {
	for _, c := range [][3]Level{{Auto, Auto, Auto}, {Auto, Read, Read}, {Read, None, None}, {None, Auto, None}, {Auto, "bogus", None}} {
		if g := Strictest(c[0], c[1]); g != c[2] {
			t.Errorf("%v: %s", c, g)
		}
	}
}

func TestEngineOnOff(t *testing.T) {
	var nilEngine *Engine
	if nilEngine.On() || (&Engine{}).On() || !(&Engine{Enabled: true}).On() {
		t.Fatal("On")
	}
}

func TestEmptyListAndUnknownForms(t *testing.T) {
	_, e := newDB(t)
	for _, j := range []string{alice, lidA, group, "", "status@broadcast", "1@newsletter", "Example Name", "15550000002:3@s.whatsapp.net", "x' OR 1=1 --@s.whatsapp.net"} {
		want(t, e, j, None)
	}
}

func TestMatching(t *testing.T) {
	db, e := newDB(t)
	add(t, db, "+1 (555) 000-0002", Read)
	add(t, db, group, Auto)
	want(t, e, alice, Read)
	want(t, e, group, Auto)
	want(t, e, "120363000000000002@g.us", None)
	want(t, e, "15550000003@s.whatsapp.net", None)
	// changes are visible at once
	if _, err := Set(context.Background(), db, alice, Auto, nil); err != nil {
		t.Fatal(err)
	}
	want(t, e, alice, Auto)
	if _, err := Remove(context.Background(), db, alice); err != nil {
		t.Fatal(err)
	}
	want(t, e, alice, None)
}

func TestSelfChat(t *testing.T) {
	db, e := newDB(t)
	want(t, e, own, Auto)
	want(t, e, ownLID, Auto)
	const other = "900000000000009@lid"
	mapLID(t, db, other, own)
	want(t, e, other, Auto)
	e.Own = func() (string, string) { return brLong, "" }
	want(t, e, brShort, Auto)
	want(t, e, brLand12, None)
	// adapter not ready: the number stored by the ingestion
	e.Own = nil
	want(t, e, own, None)
	if _, err := db.Exec(`INSERT INTO sync_state(key,value,updated_ts) VALUES('own_pn',?,0),('own_lid',?,0)`, own, ownLID); err != nil {
		t.Fatal(err)
	}
	want(t, e, own, Auto)
	want(t, e, ownLID, Auto)
}

func TestLID(t *testing.T) {
	db, e := newDB(t)
	add(t, db, alice, Auto)
	want(t, e, lidA, None) // unresolved: fail-closed
	mapLID(t, db, lidA, alice)
	want(t, e, lidA, Auto)
	// the same LID seen with another person's number: every number has to be authorized
	mapLID(t, db, lidA, "15550000003@s.whatsapp.net")
	want(t, e, lidA, None)
	add(t, db, "+15550000003", Read)
	want(t, e, lidA, Read)
	// LID → number → ninth digit
	const br = "900000000000003@lid"
	add(t, db, brLong, Read)
	mapLID(t, db, br, brShort)
	want(t, e, br, Read)
}

func TestStoredLIDEntry(t *testing.T) {
	db, e := newDB(t)
	if _, err := db.Exec(`INSERT INTO chat_allowlist(jid,kind,level,created_ts,updated_ts) VALUES(?,'dm','read',0,0)`, lidA); err != nil {
		t.Fatal(err)
	}
	want(t, e, lidA, None) // still unresolved
	mapLID(t, db, lidA, alice)
	want(t, e, alice, Read)
	want(t, e, lidA, Read)
	mapLID(t, db, lidA, "15550000003@s.whatsapp.net") // ambiguous
	want(t, e, alice, None)
}

func TestBrazilianNinthDigit(t *testing.T) {
	db, e := newDB(t)
	add(t, db, brLong, Read)
	want(t, e, brShort, Read)
	want(t, e, "5521960000001@s.whatsapp.net", None) // other area code
	want(t, e, "551160000002@s.whatsapp.net", None)  // other number
	add(t, db, "+551130000001", Auto)
	want(t, e, brLand12, Auto)
	want(t, e, brLand13, None)
	// adding the other form is refused, and removing either form removes the person
	if _, err := Add(context.Background(), db, brShort, Auto, ""); err == nil {
		t.Fatal("the same person twice")
	}
	if _, err := Remove(context.Background(), db, brShort); err != nil {
		t.Fatal(err)
	}
	want(t, e, brLong, None)
	// both forms present (written by hand): the strictest wins
	for j, l := range map[string]Level{brLong: Auto, brShort: Read} {
		if _, err := db.Exec(`INSERT INTO chat_allowlist(jid,kind,level,created_ts,updated_ts) VALUES(?,'dm',?,0,0)`, j, string(l)); err != nil {
			t.Fatal(err)
		}
	}
	want(t, e, brLong, Read)
}

func TestDatabaseErrorIsNone(t *testing.T) {
	db, e := newDB(t)
	add(t, db, alice, Auto)
	for _, table := range []string{"lid_pn_map", "chat_allowlist"} {
		if _, err := db.Exec(`ALTER TABLE ` + table + ` RENAME TO broken`); err != nil {
			t.Fatal(err)
		}
		if d := e.Check(context.Background(), nil, alice); d.Level != None || d.Err == nil {
			t.Fatalf("%s: %+v", table, d)
		}
		if _, err := db.Exec(`ALTER TABLE broken RENAME TO ` + table); err != nil {
			t.Fatal(err)
		}
	}
	want(t, e, alice, Auto)
	db.Close()
	if d := e.Check(context.Background(), nil, alice); d.Level != None || d.Err == nil {
		t.Fatalf("closed: %+v", d)
	}
	if d := (&Engine{Enabled: true}).Check(context.Background(), nil, alice); d.Level != None || d.Err == nil {
		t.Fatalf("no database: %+v", d)
	}
}

func TestNormalize(t *testing.T) {
	for in, exp := range map[string]string{
		"+55 11 96000-0001": brLong, "+1.555.000.0002": alice, alice: alice, " " + group + " ": group, "120363000000000001-1600000000@g.us": "120363000000000001-1600000000@g.us",
	} {
		if j, _, err := Normalize(in); err != nil || j != exp {
			t.Errorf("%q: %q %v", in, j, err)
		}
	}
	for _, in := range []string{"", "15550000002", "+0123456789", "+123", "+1555000000212345", "Example", lidA, "status@broadcast", "1@newsletter", "15550000002:1@s.whatsapp.net", "x@g.us"} {
		if j, _, err := Normalize(in); err == nil {
			t.Errorf("%q accepted as %q", in, j)
		}
	}
}

func TestStoreAudit(t *testing.T) {
	db, _ := newDB(t)
	ctx := context.Background()
	if _, err := Add(ctx, db, alice, Read, "Example"); err != nil {
		t.Fatal(err)
	}
	if es, err := Set(ctx, db, alice, Auto, nil); err != nil || es[0].Label != "Example" {
		t.Fatalf("label lost: %v %v", es, err)
	}
	empty := ""
	if es, err := Set(ctx, db, alice, Auto, &empty); err != nil || es[0].Label != "" {
		t.Fatalf("label not cleared: %v %v", es, err)
	}
	if _, err := Remove(ctx, db, alice); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := db.QueryRow(`SELECT group_concat(action||':'||level) FROM (SELECT * FROM allowlist_audit ORDER BY id)`).Scan(&got); err != nil || got != "add:read,set:auto,set:auto,remove:auto" {
		t.Fatalf("audit: %q %v", got, err)
	}
	// failures leave no trace
	for _, err := range []error{
		func() error { _, err := Remove(ctx, db, alice); return err }(),
		func() error { _, err := Set(ctx, db, alice, Read, nil); return err }(),
		func() error { _, err := Add(ctx, db, alice, None, ""); return err }(),
		func() error { _, err := Add(ctx, db, alice, Read, "two\nlines"); return err }(),
		func() error { _, err := Add(ctx, db, alice, Read, strings.Repeat("x", 101)); return err }(),
	} {
		if err == nil {
			t.Error("expected an error")
		}
	}
	var n int
	_ = db.QueryRow(`SELECT COUNT(*) FROM allowlist_audit`).Scan(&n)
	if n != 4 {
		t.Fatalf("audit rows: %d", n)
	}
}

func TestApprovalStates(t *testing.T) {
	db, _ := newDB(t)
	ctx := context.Background()
	stage := func(id string, exp int64) {
		t.Helper()
		if err := Stage(ctx, db, Pending{ID: id, Tool: "send_text", Payload: []byte(`{}`), Summary: "s", CreatedTS: 10, ExpiresTS: exp}); err != nil {
			t.Fatal(err)
		}
	}
	stage("a", 100)
	if err := Claim(ctx, db, "a", 100); !errors.Is(err, ErrNotPending) {
		t.Fatal("claimed at its deadline")
	}
	if err := Claim(ctx, db, "a", 50); err != nil {
		t.Fatal(err)
	}
	if err := Claim(ctx, db, "a", 50); !errors.Is(err, ErrNotPending) {
		t.Fatal("claimed twice")
	}
	if err := Cancel(ctx, db, "a", 50); !errors.Is(err, ErrNotPending) {
		t.Fatal("cancelled while running")
	}
	if err := Release(ctx, db, "a", "rate_limited"); err != nil {
		t.Fatal(err)
	}
	if err := ExpireStale(ctx, db, 200); err != nil {
		t.Fatal(err)
	}
	if p, err := Get(ctx, db, "a", 200); err != nil || p.State != "expired" {
		t.Fatalf("%+v %v", p, err)
	}
	if _, err := Get(ctx, db, "zzz", 1); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	for i := range MaxPending {
		stage("p"+strings.Repeat("x", i+1), 1000)
	}
	if err := Stage(ctx, db, Pending{ID: "over", Payload: []byte(`{}`), CreatedTS: 10, ExpiresTS: 1000}); !errors.Is(err, ErrTooMany) {
		t.Fatalf("no cap: %v", err)
	}
}
