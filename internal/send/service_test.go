package send

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"wa-mcp/internal/killswitch"
	"wa-mcp/internal/store/sqlite"
	"wa-mcp/internal/wa"
)

const (
	ownPN  = "1555900000001@s.whatsapp.net"
	ownLID = "99900000001@lid"
	group  = "120363000000000001@g.us"
)

func known(i int) string { return fmt.Sprintf("15559110000%02d@s.whatsapp.net", i) }

// fakeClient — adaptador falso: nunca toca no WhatsApp.
type fakeClient struct {
	mu        sync.Mutex
	sent      []wa.OutMessage
	reads     int
	fail      error
	connected bool
	n         int

	failTo    map[string]error // por destinatário
	lookups   []string
	lookupErr error
	absent    map[string]bool // números fora do WhatsApp
}

func (f *fakeClient) NewMessageID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	return fmt.Sprintf("3EB0%08d", f.n)
}
func (f *fakeClient) Send(ctx context.Context, m wa.OutMessage) (wa.SentMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return wa.SentMessage{}, f.fail
	}
	if err := f.failTo[m.ChatJID]; err != nil {
		return wa.SentMessage{}, err
	}
	f.sent = append(f.sent, m)
	return wa.SentMessage{ID: m.ID, TS: time.Now(), ChatJID: m.ChatJID}, nil
}
func (f *fakeClient) MarkRead(ctx context.Context, c, s string, ids []string, ts time.Time) error {
	f.mu.Lock()
	f.reads++
	f.mu.Unlock()
	return f.fail
}
func (f *fakeClient) ResolvePhone(ctx context.Context, e164 string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookups = append(f.lookups, e164)
	if f.lookupErr != nil {
		return "", false, f.lookupErr
	}
	if f.absent[e164] {
		return "", false, nil
	}
	return e164[1:] + "@s.whatsapp.net", true, nil
}
func (f *fakeClient) IsConnected() bool         { return f.connected }
func (f *fakeClient) OwnJIDs() (string, string) { return ownPN, ownLID }
func (f *fakeClient) count() int                { f.mu.Lock(); defer f.mu.Unlock(); return len(f.sent) }

type tenv struct {
	db    *sql.DB
	svc   *Service
	fc    *fakeClient
	clock time.Time
	cmu   sync.Mutex
	ks    *killswitch.KS
	dir   string
}

func (e *tenv) now() time.Time { e.cmu.Lock(); defer e.cmu.Unlock(); return e.clock }
func (e *tenv) advance(d time.Duration) {
	e.cmu.Lock()
	e.clock = e.clock.Add(d)
	e.cmu.Unlock()
}

func setup(t *testing.T) *tenv {
	t.Helper()
	dir := t.TempDir()
	db, err := sqlite.OpenArchive(filepath.Join(dir, "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sqlite.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	exec := func(q string, a ...any) {
		if _, err := db.Exec(q, a...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	addChat := func(jid, kind, typ string, withMsg bool) {
		exec(`INSERT INTO jids(jid,kind,first_seen_ts,last_seen_ts) VALUES(?,?,0,0)`, jid, kind)
		exec(`INSERT INTO chats(jid,type,updated_ts) VALUES(?,?,0)`, jid, typ)
		if withMsg {
			exec(`INSERT INTO messages(chat_id,wa_message_id,sender_jid,from_me,ts,type,source,created_ts,updated_ts) VALUES((SELECT id FROM chats WHERE jid=?),?,?,0,1,'text','live',0,0)`,
				jid, "M"+jid, jid)
		}
	}
	addChat(ownPN, "pn", "dm", false)
	for i := 0; i < 12; i++ {
		addChat(known(i), "pn", "dm", true)
	}
	addChat(group, "group", "group", false)
	addChat("1555922222222@s.whatsapp.net", "pn", "dm", true)
	exec(`UPDATE chats SET send_blocked=1 WHERE jid='1555922222222@s.whatsapp.net'`)
	e := &tenv{db: db, fc: &fakeClient{connected: true}, clock: time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC), dir: dir}
	e.ks = &killswitch.KS{DB: db, SentinelPath: filepath.Join(dir, "KILL")}
	e.svc = &Service{DB: db, KS: e.ks, Client: e.fc, Cfg: Config{Enabled: true, Limits: DefaultLimits(), ExemptSelf: true, AllowMarkRead: true},
		Now: e.now, Sleep: func(ctx context.Context, d time.Duration) error { e.advance(d); return nil }}
	return e
}

func textReq(to, text, crid string) Request {
	r := Request{Tool: "send_text", KeyID: "k_test", To: to, Kind: "text", AllowNew: true, RepeatCheck: true, ClientRequestID: crid,
		Preview: Preview(text), Hash: NormText(text), ReqHash: Hash("send_text", to, text)}
	r.Build = func(chat, id string) (wa.OutMessage, error) { return wa.OutMessage{Kind: "text", Text: text}, nil }
	return r
}

func code(e *Err) string {
	if e == nil {
		return ""
	}
	return e.Code
}

func auditCount(t *testing.T, db *sql.DB, outcome string) int {
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM send_audit WHERE outcome=?`, outcome).Scan(&n)
	return n
}

func TestIdempotency(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	r1, err := e.svc.Execute(ctx, textReq(known(0), "olá", "req-1"))
	if err != nil || r1.Duplicate || r1.Status != "sent" {
		t.Fatalf("1.º: %+v %v", r1, err)
	}
	r2, err := e.svc.Execute(ctx, textReq(known(0), "olá", "req-1"))
	if err != nil || !r2.Duplicate || r2.MessageID != r1.MessageID {
		t.Fatalf("repetido: %+v %v", r2, err)
	}
	if e.fc.count() != 1 {
		t.Fatalf("enviadas %d, esperado 1", e.fc.count())
	}
	if _, err := e.svc.Execute(ctx, textReq(known(0), "outro texto", "req-1")); code(err) != "duplicate_request" {
		t.Fatalf("esperado duplicate_request, veio %v", err)
	}
}

func TestPerChatPerMinute(t *testing.T) {
	e := setup(t)
	e.svc.Cfg.Limits.SameTextMax24h = 0
	ctx := context.Background()
	for i := 0; i < 6; i++ {
		if _, err := e.svc.Execute(ctx, textReq(known(1), fmt.Sprintf("m%d", i), "")); err != nil {
			t.Fatalf("envio %d: %v", i+1, err)
		}
	}
	_, err := e.svc.Execute(ctx, textReq(known(1), "m7", ""))
	if code(err) != "rate_limited" || err.Rule != "per_chat_per_min" || err.RetryAfter < 1 {
		t.Fatalf("7.ª: esperado rate_limited/per_chat_per_min com retry_after, veio %+v", err)
	}
	if e.fc.count() != 6 {
		t.Fatalf("enviadas %d", e.fc.count())
	}
}

func TestParallelSerialized(t *testing.T) {
	e := setup(t)
	e.svc.Cfg.Limits.MinGapMS, e.svc.Cfg.Limits.JitterMS = 0, 0
	ctx := context.Background()
	var wg sync.WaitGroup
	var mu sync.Mutex
	codes := map[string]int{}
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := e.svc.Execute(ctx, textReq(known(2), fmt.Sprintf("p%d", i), ""))
			mu.Lock()
			codes[code(err)]++
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	if codes[""] != 6 || codes["rate_limited"] != 44 || e.fc.count() != 6 {
		t.Fatalf("50 em paralelo: %v enviadas=%d (esperado 6 enviadas, 44 rate_limited)", codes, e.fc.count())
	}
	if n := auditCount(t, e.db, "sent") + auditCount(t, e.db, "blocked"); n != 50 {
		t.Fatalf("auditoria: %d linhas, esperado 50", n)
	}
}

func TestGlobalHourAndDay(t *testing.T) {
	e := setup(t)
	e.svc.Cfg.Limits.SameTextMax24h = 0
	ctx := context.Background()
	sent := 0
	for i := 0; sent < 40; i++ {
		if _, err := e.svc.Execute(ctx, textReq(known(i%10), fmt.Sprintf("g%d", i), "")); err == nil {
			sent++
		} else if err.Rule != "per_chat_per_min" {
			t.Fatalf("envio %d: %+v", i, err)
		} else {
			e.advance(time.Minute)
		}
	}
	_, err := e.svc.Execute(ctx, textReq(known(11), "41", ""))
	if code(err) != "rate_limited" || err.Rule != "global_per_hour" {
		t.Fatalf("41.ª na hora: %+v", err)
	}
	// limite diário: 250
	e.svc.Cfg.Limits.GlobalPerHour = 1000
	e.svc.Cfg.Limits.PerChatPerMin, e.svc.Cfg.Limits.PerChatPerHour = 1000, 1000
	for sent < 250 {
		if _, err := e.svc.Execute(ctx, textReq(known(sent%10), fmt.Sprintf("d%d", sent), "")); err != nil {
			t.Fatalf("dia %d: %+v", sent, err)
		}
		sent++
		e.advance(10 * time.Second)
	}
	if _, err := e.svc.Execute(ctx, textReq(known(3), "251", "")); code(err) != "rate_limited" || err.Rule != "global_per_day" {
		t.Fatalf("251.ª no dia: %+v", err)
	}
}

func TestNewRecipientQuota(t *testing.T) {
	e := setup(t)
	e.svc.Cfg.Limits.SameTextMax24h = 0
	ctx := context.Background()
	for i := 1; i <= 5; i++ {
		r, err := e.svc.Execute(ctx, textReq(fmt.Sprintf("+155593000000%d", i), "olá", ""))
		if err != nil || r.RecipientKind != "new" {
			t.Fatalf("novo %d: %+v %v", i, r, err)
		}
	}
	if _, err := e.svc.Execute(ctx, textReq("+1555930000006", "olá", "")); code(err) != "new_recipient_blocked" {
		t.Fatalf("6.º novo no dia: %v", err)
	}
	// já conhecido depois do 1.º envio → passa sem gastar quota
	if r, err := e.svc.Execute(ctx, textReq("+1555930000001", "de novo", "")); err != nil || r.RecipientKind != "known" {
		t.Fatalf("repetido: %+v %v", r, err)
	}
	// semana: 15
	n := 5
	for d := 1; n < 15; d++ {
		e.advance(25 * time.Hour)
		for k := 0; k < 5 && n < 15; k++ {
			n++
			if _, err := e.svc.Execute(ctx, textReq(fmt.Sprintf("+15559400000%02d", n), "olá", "")); err != nil {
				t.Fatalf("novo %d (dia %d): %v", n, d, err)
			}
		}
	}
	e.advance(25 * time.Hour)
	if _, err := e.svc.Execute(ctx, textReq("+1555950000016", "olá", "")); code(err) != "new_recipient_blocked" {
		t.Fatalf("16.º na semana: %v", err)
	}
}

func TestValidationAndChatTypes(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	cases := map[string]string{
		"Contacto Exemplo":                "invalid_argument",
		"1555911000000":                   "invalid_argument",
		"1555911000000:12@s.whatsapp.net": "invalid_argument",
		"status@broadcast":                "recipient_not_allowed",
		"12345678@broadcast":              "recipient_not_allowed",
		"1203630000@newsletter":           "recipient_not_allowed",
		"1555922222222@s.whatsapp.net":    "recipient_not_allowed", // send_blocked
		"120363999999999999@g.us":         "not_found",             // grupo desconhecido
	}
	for to, want := range cases {
		if _, err := e.svc.Execute(ctx, textReq(to, "x", "")); code(err) != want {
			t.Errorf("%q: esperado %s, veio %v", to, want, err)
		}
	}
	if e.fc.count() != 0 {
		t.Fatal("nada devia ter sido enviado")
	}
	if r, err := e.svc.Execute(ctx, textReq(group, "olá grupo", "")); err != nil || r.RecipientKind != "group" {
		t.Fatalf("grupo: %+v %v", r, err)
	}
}

func TestKillSwitch(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	t0 := time.Now()
	if _, err := e.ks.Engage(ctx, "read_only", "teste", "key:k_test"); err != nil {
		t.Fatal(err)
	}
	for _, to := range []string{known(0), ownPN} { // isentos também bloqueados
		if _, err := e.svc.Execute(ctx, textReq(to, "x", "")); code(err) != "kill_switch_active" {
			t.Fatalf("%s: %v", to, err)
		}
	}
	if time.Since(t0) > time.Second {
		t.Fatal("kill switch demorou > 1 s")
	}
	// a chave não consegue desativar: Engage com estado inferior não baixa
	if st, _ := e.ks.Engage(ctx, "read_only", "x", "key:k_test"); st.State != "read_only" {
		t.Fatal(st)
	}
	_ = e.ks.Off(ctx) // só a CLI local
	if _, err := e.svc.Execute(ctx, textReq(known(0), "x", "")); err != nil {
		t.Fatal(err)
	}
	// ficheiro-sentinela KILL
	os.WriteFile(filepath.Join(e.dir, "KILL"), []byte("1"), 0o600)
	if _, err := e.svc.Execute(ctx, textReq(known(0), "y", "")); code(err) != "kill_switch_active" {
		t.Fatalf("sentinela: %v", err)
	}
}

func TestExemptSelfAndAllowlist(t *testing.T) {
	e := setup(t)
	e.svc.Cfg.ExemptChats = []string{group}
	ctx := context.Background()
	for i := 0; i < 20; i++ {
		r, err := e.svc.Execute(ctx, textReq(ownPN, "[teste] resumo", ""))
		if err != nil || r.LimitExempt != "self_chat" {
			t.Fatalf("self-chat %d: %+v %v", i, r, err)
		}
		if _, err := e.svc.Execute(ctx, textReq(group, "[teste] resumo", "")); err != nil {
			t.Fatalf("allowlist %d: %v", i, err)
		}
	}
	// também por LID do próprio
	if r, err := e.svc.Execute(ctx, textReq(ownLID, "x", "")); err != nil || r.ChatJID != ownPN {
		t.Fatalf("self por LID: %+v %v", r, err)
	}
	var n int
	e.db.QueryRow(`SELECT COUNT(*) FROM send_audit WHERE outcome='sent' AND limit_exempt IN ('self_chat','allowlist')`).Scan(&n)
	if n != 41 {
		t.Fatalf("isentos auditados: %d", n)
	}
	// não consomem a quota
	if q := e.svc.quota(ctx); q.HourRemaining != 40 {
		t.Fatalf("quota consumida por isentos: %+v", q)
	}
}

func TestSameTextAntiRepeat(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if _, err := e.svc.Execute(ctx, textReq(known(i), "Promoção imperdível!", "")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.svc.Execute(ctx, textReq(known(5), "promoção   IMPERDÍVEL!", "")); code(err) != "rate_limited" || err.Rule != "same_text" {
		t.Fatalf("3.º destinatário com o mesmo texto: %+v", err)
	}
}

type fakeProfileClient struct{ *fakeClient }

func (fakeProfileClient) SetOwnProfilePhoto(context.Context, []byte) (string, error) {
	return "pic", nil
}
func (fakeProfileClient) SetOwnPushName(context.Context, string) (bool, error) { return true, nil }
func (fakeProfileClient) SetOwnStatusMessage(context.Context, string) error    { return nil }

// O nome e o recado partilham o hash com um texto igual, mas não contam como destinatário na anti-repetição.
func TestSameTextIgnoresProfileChanges(t *testing.T) {
	const text = "volto já"
	for _, kind := range []string{ProfileKindName, ProfileKindStatus} {
		t.Run(kind, func(t *testing.T) {
			e := setup(t)
			ctx := context.Background()
			p := &ProfileService{Svc: e.svc, Client: fakeProfileClient{e.fc}}
			if _, err := p.Execute(ctx, ProfileRequest{Tool: "t", KeyID: "k_test", Kind: kind, Text: text}); err != nil {
				t.Fatal(err)
			}
			var n int
			if err := e.db.QueryRow(`SELECT COUNT(*) FROM send_audit WHERE outcome='sent' AND content_kind=? AND content_sha256=?`, kind, NormText(text)).Scan(&n); err != nil || n != 1 {
				t.Fatalf("o cenário exige o mesmo hash na auditoria do perfil: n=%d err=%v", n, err)
			}
			for i := 0; i < 2; i++ {
				if _, err := e.svc.Execute(ctx, textReq(known(i), text, "")); err != nil {
					t.Fatalf("envio %d bloqueado pela alteração de perfil: %+v", i+1, err)
				}
			}
			if _, err := e.svc.Execute(ctx, textReq(known(2), text, "")); code(err) != "rate_limited" || err.Rule != "same_text" {
				t.Fatalf("3.º destinatário com o mesmo texto: %+v", err)
			}
		})
	}
}

func TestAutoKillSwitchOnFailures(t *testing.T) {
	e := setup(t)
	e.fc.fail = errors.New("server returned error 500")
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, err := e.svc.Execute(ctx, textReq(known(i), fmt.Sprintf("f%d", i), "")); code(err) != "internal" {
			t.Fatalf("falha %d: %v", i, err)
		}
	}
	st, _ := e.ks.Get(ctx)
	if st.State != "read_only" || st.SetBy != "auto:send_failures" {
		t.Fatalf("kill switch: %+v", st)
	}
	if auditCount(t, e.db, "failed") != 3 {
		t.Fatal("falhas não auditadas")
	}
}

func TestAutoKillSwitchOnBurst(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	for i := 0; i < 85; i++ {
		e.svc.Execute(ctx, textReq(known(i%10), fmt.Sprintf("b%d", i), ""))
	}
	st, _ := e.ks.Get(ctx)
	if st.State != "read_only" || st.SetBy != "auto:burst" {
		t.Fatalf("rajada: %+v", st)
	}
}

func TestDryRunAndRecover(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	r := textReq(known(0), "x", "")
	r.DryRun = true
	res, err := e.svc.Execute(ctx, r)
	if err != nil || res.Status != "would_send" || e.fc.count() != 0 {
		t.Fatalf("dry_run: %+v %v", res, err)
	}
	var n int
	e.db.QueryRow(`SELECT COUNT(*) FROM send_audit`).Scan(&n)
	if n != 0 {
		t.Fatal("dry_run não devia auditar")
	}
	// envio interrompido (kill -9 a meio) → failed, nunca reenviado
	e.db.Exec(`INSERT INTO outbox(key_id,tool,to_jid,request_sha256,state,created_ts,updated_ts) VALUES('k','send_text',?,'h','sending',0,0)`, known(0))
	e.db.Exec(`INSERT INTO send_audit(ts,key_id,tool,to_jid,recipient_kind,content_kind,outcome) VALUES(0,'k','send_text',?,'known','text','pending')`, known(0))
	if n, err := e.svc.Recover(ctx); err != nil || n != 1 {
		t.Fatalf("recover: %d %v", n, err)
	}
	if auditCount(t, e.db, "pending") != 0 || e.fc.count() != 0 {
		t.Fatal("recover")
	}
}

func TestNotConnectedAndDisabled(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.fc.connected = false
	if _, err := e.svc.Execute(ctx, textReq(known(0), "x", "")); code(err) != "not_connected" {
		t.Fatal(err)
	}
	e.svc.Cfg.Enabled = false
	if _, err := e.svc.Execute(ctx, textReq(known(0), "x", "")); code(err) != "disabled" {
		t.Fatal(err)
	}
}

func TestDefaultLimitsNewRecipientQuota(t *testing.T) {
	L := DefaultLimits()
	if L.NewPerDay != 5 || L.NewPerWeek != 15 {
		t.Fatalf("quota de novos: %d/dia %d/semana", L.NewPerDay, L.NewPerWeek)
	}
	if L.SameTextMax24h != 2 || L.GlobalPerHour != 40 || L.GlobalPerDay != 250 || L.PerChatPerMin != 6 {
		t.Fatalf("outros limites alterados por engano: %+v", L)
	}
}
