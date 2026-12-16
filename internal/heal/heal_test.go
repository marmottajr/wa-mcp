package heal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"wa-mcp/internal/store/sqlite"
	"wa-mcp/internal/wa"
)

// Fictitious data only: groups «grupoX@g.us», sender «remetente@s.whatsapp.net», short ids.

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

type fakeReq struct {
	got  []req
	fail int // fails the next N requests
}

func (f *fakeReq) RequestHistory(_ context.Context, chat, id, _ string, fromMe bool, _ int64, count int) error {
	if f.fail > 0 {
		f.fail--
		return errors.New("not connected")
	}
	f.got = append(f.got, req{chat, id, count, fromMe})
	return nil
}

type clock struct{ t time.Time }

func (c *clock) Now() time.Time          { return c.t }
func (c *clock) Advance(d time.Duration) { c.t = c.t.Add(d) }

const (
	grp    = "grupoA@g.us"
	grpB   = "grupoB@g.us"
	sender = "remetente@s.whatsapp.net"
)

type env struct {
	t      *testing.T
	db     *sql.DB
	f      *fakeReq
	clk    *clock
	logs   *bytes.Buffer
	n      int
	base   int64
	enc    *zstd.Encoder
	chatID map[string]int64
}

func newEnv(t *testing.T) *env {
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
	if _, err := db.Exec(`INSERT INTO jids (jid, kind, first_seen_ts, last_seen_ts) VALUES (?,'pn',1,1)`, sender); err != nil {
		t.Fatal(err)
	}
	return &env{t: t, db: db, f: &fakeReq{}, clk: &clock{t: time.Now().Truncate(time.Millisecond)}, logs: &bytes.Buffer{},
		base: time.Now().Add(-2 * time.Hour).UnixMilli(), enc: enc, chatID: map[string]int64{}}
}

// worker returns a new Worker on the same database (calling it again = simulating a restart).
func (e *env) worker() *Worker {
	return &Worker{DB: e.db, Dec: fakeDec{}, Req: e.f, Gap: time.Millisecond, Now: e.clk.Now,
		Log: slog.New(slog.NewJSONHandler(e.logs, nil))}
}

// raw appends a raw message event (ignored="sender_key_distribution" = «key only»).
func (e *env) raw(chat, id, ignored string, fromMe bool) {
	e.t.Helper()
	e.n++
	p := wa.Parsed{Info: wa.MsgInfo{ChatJID: chat, WAMessageID: id, SenderJID: sender, FromMe: fromMe, TS: time.UnixMilli(e.base + int64(e.n)*60_000)}, Ignored: ignored}
	b, _ := json.Marshal(p)
	h := sha256.Sum256([]byte(chat + id + ignored))
	if _, err := e.db.Exec(`INSERT INTO raw_events (kind, wa_message_id, chat_jid, received_ts, payload, payload_format, payload_sha256) VALUES ('message',?,?,?,?,?,?)`,
		id, chat, time.Now().Add(-time.Hour).UnixMilli(), e.enc.EncodeAll(b, nil), "test", hex.EncodeToString(h[:])); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) orphan(chat, id string) { e.raw(chat, id, "sender_key_distribution", false) }

// msg archives a message (ts in ms).
func (e *env) msg(chat, id string, ts int64) {
	e.t.Helper()
	cid, ok := e.chatID[chat]
	if !ok {
		cid = int64(len(e.chatID) + 1)
		e.chatID[chat] = cid
		if _, err := e.db.Exec(`INSERT INTO jids (jid, kind, first_seen_ts, last_seen_ts) VALUES (?,'group',1,1)`, chat); err != nil {
			e.t.Fatal(err)
		}
		if _, err := e.db.Exec(`INSERT INTO chats (id, jid, type, updated_ts) VALUES (?,?,'group',1)`, cid, chat); err != nil {
			e.t.Fatal(err)
		}
	}
	if _, err := e.db.Exec(`INSERT INTO messages (chat_id, wa_message_id, sender_jid, from_me, type, ts, source, created_ts, updated_ts)
		VALUES (?,?,?,0,'text',?,'live',1,1)`, cid, id, sender, ts); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) state(key string) string {
	var v string
	_ = e.db.QueryRow(`SELECT value FROM sync_state WHERE key=?`, key).Scan(&v)
	return v
}

func once(t *testing.T, w *Worker) (int, int) {
	t.Helper()
	n, c, err := w.Once(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return n, c
}

func TestOnlyKeyEventsWithoutMessageAreRequested(t *testing.T) {
	e := newEnv(t)
	w := e.worker()
	e.orphan(grp, "A")                                           // lost
	e.raw(grp, "B", "sender_key_distribution", true)             // lost, mine
	e.raw(grp, "C", "protocol:HISTORY_SYNC_NOTIFICATION", false) // protocol: not a missing message
	e.orphan(grp, "D")                                           // has an archived message
	e.msg(grp, "D", 1)
	n, chats := once(t, w)
	if n != 2 || chats != 1 || len(e.f.got) != 1 {
		t.Fatalf("n=%d chats=%d requests=%d", n, chats, len(e.f.got))
	}
	if e.f.got[0].count != 2*3+10 || e.f.got[0].id != "B" {
		t.Fatalf("request=%+v (anchor = newest missing)", e.f.got[0])
	}
	// with no later message, the newest missing one is retried (the older one is already handled) up to 3 attempts
	for i := 2; i <= 3; i++ {
		n, _ = once(t, w)
		if n != 1 || len(e.f.got) != i {
			t.Fatalf("attempt %d: n=%d requests=%d", i, n, len(e.f.got))
		}
	}
	if n, _ = once(t, w); n != 0 || len(e.f.got) != 3 {
		t.Fatalf("should give up after 3: n=%d requests=%d", n, len(e.f.got))
	}
	// a new lost event, and meanwhile a newer message arrived → it is the anchor and closes everything;
	// but the chat has already made 3 requests in the last 7 days: it only requests again after the window
	e.orphan(grp, "E")
	e.msg(grp, "F", time.Now().UnixMilli())
	if n, _ = once(t, w); n != 0 || len(e.f.got) != 3 {
		t.Fatalf("chat cap: n=%d requests=%d", n, len(e.f.got))
	}
	e.clk.Advance(7*24*time.Hour + time.Minute)
	if n, _ = once(t, w); n != 1 || len(e.f.got) != 4 || e.f.got[3].id != "F" {
		t.Fatalf("new orphan after the window: n=%d requests=%d %+v", n, len(e.f.got), e.f.got[len(e.f.got)-1])
	}
	if n, _ = once(t, w); n != 0 || len(e.f.got) != 4 {
		t.Fatalf("handled after a later anchor: n=%d requests=%d", n, len(e.f.got))
	}
}

// (a)+(b) 3 attempts per message, across cycles and across Workers (restart), and never again after that.
func TestPerMessageLimitStrictAcrossRestarts(t *testing.T) {
	e := newEnv(t)
	e.orphan(grp, "A1")
	// a send failure does not count
	e.f.fail = 1
	if _, c := once(t, e.worker()); c != 0 || len(e.f.got) != 0 {
		t.Fatalf("failure counted: chats=%d requests=%d", c, len(e.f.got))
	}
	if v := e.state("heal3-try:" + key16(grp+"\x00A1")); v != "" {
		t.Fatalf("counter incremented without sending: %q", v)
	}
	for i := 1; i <= 3; i++ {
		once(t, e.worker()) // new Worker each cycle = restart on the same database
		if len(e.f.got) != i || e.f.got[i-1].id != "A1" {
			t.Fatalf("cycle %d: requests=%+v", i, e.f.got)
		}
		e.clk.Advance(12 * time.Hour)
	}
	if v := e.state("heal3-try:" + key16(grp+"\x00A1")); v != "3" {
		t.Fatalf("counter=%q", v)
	}
	// never again: not in another cycle, not after the chat window expires, not even if the handled marker is lost
	for i := 0; i < 3; i++ {
		e.clk.Advance(8 * 24 * time.Hour)
		if _, err := e.db.Exec(`DELETE FROM sync_state WHERE key=?`, "heal2:"+grp); err != nil {
			t.Fatal(err)
		}
		once(t, e.worker())
		if len(e.f.got) != 3 {
			t.Fatalf("requested a message with 3 attempts again: %+v", e.f.got)
		}
	}
	out := e.logs.String()
	if !strings.Contains(out, `"reason":"msg_limit"`) || !strings.Contains(out, "recovery: history request") {
		t.Fatalf("missing logs: %s", out)
	}
	if !strings.Contains(out, `"msg_attempt":3`) || !strings.Contains(out, `"anchor":"missing"`) || !strings.Contains(out, `"chat":"`+short(grp)+`"`) {
		t.Fatalf("log fields: %s", out)
	}
	if strings.Contains(out, "grupoA") || strings.Contains(out, `"A1"`) {
		t.Fatalf("log with plaintext JID or id: %s", out)
	}
}

// The old heal2-try:<chat> keys decide nothing (they neither block nor allow), and are not deleted.
func TestLegacyTryKeysIgnored(t *testing.T) {
	e := newEnv(t)
	if _, err := e.db.Exec(`INSERT INTO sync_state (key, value, updated_ts) VALUES (?, '22', 1)`, "heal2-try:"+grp); err != nil {
		t.Fatal(err)
	}
	e.orphan(grp, "A1")
	once(t, e.worker())
	if len(e.f.got) != 1 {
		t.Fatalf("requests=%d", len(e.f.got))
	}
	if v := e.state("heal2-try:" + grp); v != "22" {
		t.Fatalf("old key changed: %q", v)
	}
}

// (c) cap of 3 requests per chat in 7 days (persisted; new Worker) and release after the window.
func TestChatCapSevenDays(t *testing.T) {
	e := newEnv(t)
	// each cycle: a new missing message, with a later archived message («later» anchor, handles everything)
	for i, id := range []string{"A1", "A2", "A3"} {
		e.orphan(grp, id)
		e.msg(grp, "M"+id, time.Now().UnixMilli()+int64(i))
		once(t, e.worker())
		if len(e.f.got) != i+1 || e.f.got[i].id != "M"+id {
			t.Fatalf("request %d: %+v", i+1, e.f.got)
		}
		e.clk.Advance(24 * time.Hour)
	}
	e.orphan(grp, "A4")
	e.msg(grp, "MA4", time.Now().UnixMilli()+10)
	e.orphan(grpB, "B1") // another chat is not affected
	n, c := once(t, e.worker())
	if c != 1 || n != 1 || len(e.f.got) != 4 || e.f.got[3].chat != grpB {
		t.Fatalf("cap: n=%d chats=%d %+v", n, c, e.f.got)
	}
	if !strings.Contains(e.logs.String(), `"reason":"chat_limit"`) {
		t.Fatalf("no chat_limit log: %s", e.logs.String())
	}
	// the message skipped by chat_limit remains unhandled
	os, _ := e.worker().Orphans(context.Background())
	found := false
	for _, o := range os {
		found = found || o.WAID == "A4"
	}
	if !found {
		t.Fatal("A4 should not be handled without a request")
	}
	// the window started at the 1st request (3 days ago); 4 days later still blocked, then released
	e.clk.Advance(3*24*time.Hour + 23*time.Hour)
	once(t, e.worker())
	if len(e.f.got) != 5 || e.f.got[4].chat != grpB {
		t.Fatalf("still within the window, should request only grupoB: %+v", e.f.got)
	}
	e.clk.Advance(2 * time.Hour)
	once(t, e.worker())
	if len(e.f.got) != 7 {
		t.Fatalf("after the window: %+v", e.f.got)
	}
	got := map[string]bool{}
	for _, r := range e.f.got[5:] {
		got[r.chat+"/"+r.id] = true
	}
	if !got[grp+"/MA4"] {
		t.Fatalf("after the window should request A4 (anchor MA4): %+v", e.f.got)
	}
}

// MaxChats counts sent requests; chats skipped due to a limit do not take a slot.
func TestMaxChatsPerCycle(t *testing.T) {
	e := newEnv(t)
	for _, c := range []string{"grupo1@g.us", "grupo2@g.us", "grupo3@g.us", "grupo4@g.us", "grupo5@g.us", "grupo6@g.us", "grupo7@g.us"} {
		e.orphan(c, "X1")
	}
	if _, c := once(t, e.worker()); c != DefaultMaxChats || len(e.f.got) != DefaultMaxChats {
		t.Fatalf("chats=%d requests=%d", c, len(e.f.got))
	}
}

// (d) default values.
func TestDefaults(t *testing.T) {
	w := &Worker{}
	w.defaults()
	if w.Interval != 12*time.Hour || DefaultInterval != 12*time.Hour {
		t.Fatalf("Interval=%s", w.Interval)
	}
	if w.MaxChats != 5 {
		t.Fatalf("MaxChats=%d", w.MaxChats)
	}
	if w.Startup != 3*time.Minute || w.Gap != 30*time.Second || w.Window != 14*24*time.Hour || w.Now == nil {
		t.Fatalf("others: %+v", w)
	}
}

// (e) WA_MCP_HEAL_INTERVAL and WA_MCP_HEAL_MAX_CHATS.
func TestParseEnv(t *testing.T) {
	for _, c := range []struct {
		in   string
		want time.Duration
		warn bool
	}{
		{"", 12 * time.Hour, false},
		{"  ", 12 * time.Hour, false},
		{"6h", 6 * time.Hour, false},
		{"24h", 24 * time.Hour, false},
		{"1h", time.Hour, false},
		{"90m", 90 * time.Minute, false},
		{"abc", 12 * time.Hour, true},
		{"12", 12 * time.Hour, true}, // no unit
		{"-3h", 12 * time.Hour, true},
		{"0s", 12 * time.Hour, true},
		{"30m", time.Hour, true}, // below the minimum → minimum
		{"1s", time.Hour, true},
	} {
		d, warn := ParseInterval(c.in)
		if d != c.want || (warn != "") != c.warn {
			t.Errorf("ParseInterval(%q) = %s, %q; want %s warn=%v", c.in, d, warn, c.want, c.warn)
		}
	}
	for _, c := range []struct {
		in   string
		want int
		warn bool
	}{
		{"", 5, false}, {"3", 3, false}, {"50", 50, false}, {"0", 5, true}, {"-1", 5, true}, {"51", 5, true}, {"x", 5, true},
	} {
		n, warn := ParseMaxChats(c.in)
		if n != c.want || (warn != "") != c.warn {
			t.Errorf("ParseMaxChats(%q) = %d, %q; want %d warn=%v", c.in, n, warn, c.want, c.warn)
		}
	}
}

// (f) startup does not run an extra cycle if the last one was less than Interval ago.
func TestFirstDelayAfterRestart(t *testing.T) {
	e := newEnv(t)
	w := e.worker()
	w.Startup = time.Minute
	if d := w.firstDelay(context.Background()); d != time.Minute {
		t.Fatalf("never ran: %s", d)
	}
	// disabled: the cycle does not run and is not recorded
	w.Connected = func() bool { return false }
	w.cycle(context.Background())
	if e.state(keyLastRun) != "" {
		t.Fatal("cycle without connection recorded")
	}
	w.Connected = nil
	w.cycle(context.Background())
	w2 := e.worker() // restart
	w2.Startup = time.Minute
	if d := w2.firstDelay(context.Background()); d != 12*time.Hour {
		t.Fatalf("right after: %s", d)
	}
	e.clk.Advance(5 * time.Hour)
	if d := w2.firstDelay(context.Background()); d != 7*time.Hour {
		t.Fatalf("5 h later: %s", d)
	}
	e.clk.Advance(7*time.Hour - 30*time.Second)
	if d := w2.firstDelay(context.Background()); d != time.Minute {
		t.Fatalf("almost at the interval, never below Startup: %s", d)
	}
	e.clk.Advance(time.Minute)
	if d := w2.firstDelay(context.Background()); d != time.Minute {
		t.Fatalf("interval elapsed: %s", d)
	}
}

// (f) end to end: with a recent cycle recorded, Run requests nothing at startup; without a record, it does.
func TestRunDoesNotRequestOnRestartWithinInterval(t *testing.T) {
	e := newEnv(t)
	e.orphan(grp, "A1")
	w := e.worker()
	w.Startup = time.Millisecond
	w.setState(context.Background(), keyLastRun, "x") // invalid value = never ran
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	w.Run(ctx)
	if len(e.f.got) != 1 {
		t.Fatalf("first startup should request: %+v", e.f.got)
	}
	e.clk.Advance(time.Hour)
	e.orphan(grpB, "B1")
	w2 := e.worker()
	w2.Startup = time.Millisecond
	ctx2, cancel2 := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel2()
	w2.Run(ctx2)
	if len(e.f.got) != 1 {
		t.Fatalf("restart 1 h after the last cycle should not request: %+v", e.f.got)
	}
}
