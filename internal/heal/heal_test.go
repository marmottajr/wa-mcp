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

// Só dados fictícios: grupos «grupoX@g.us», remetente «remetente@s.whatsapp.net», ids curtos.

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
	fail int // falha os próximos N pedidos
}

func (f *fakeReq) RequestHistory(_ context.Context, chat, id, _ string, fromMe bool, _ int64, count int) error {
	if f.fail > 0 {
		f.fail--
		return errors.New("sem ligação")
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

// worker devolve um Worker novo sobre o mesmo banco (chamar de novo = simular um restart).
func (e *env) worker() *Worker {
	return &Worker{DB: e.db, Dec: fakeDec{}, Req: e.f, Gap: time.Millisecond, Now: e.clk.Now,
		Log: slog.New(slog.NewJSONHandler(e.logs, nil))}
}

// raw acrescenta um evento bruto de mensagem (ignored="sender_key_distribution" = «só chave»).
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

// msg arquiva uma mensagem (ts em ms).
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
	e.orphan(grp, "A")                                           // perdida
	e.raw(grp, "B", "sender_key_distribution", true)             // perdida, minha
	e.raw(grp, "C", "protocol:HISTORY_SYNC_NOTIFICATION", false) // protocolo: não é mensagem em falta
	e.orphan(grp, "D")                                           // tem mensagem arquivada
	e.msg(grp, "D", 1)
	n, chats := once(t, w)
	if n != 2 || chats != 1 || len(e.f.got) != 1 {
		t.Fatalf("n=%d chats=%d pedidos=%d", n, chats, len(e.f.got))
	}
	if e.f.got[0].count != 2*3+10 || e.f.got[0].id != "B" {
		t.Fatalf("pedido=%+v (âncora = a mais recente em falta)", e.f.got[0])
	}
	// sem mensagem posterior, a mais recente em falta repete (a mais antiga já ficou tratada) até 3 tentativas
	for i := 2; i <= 3; i++ {
		n, _ = once(t, w)
		if n != 1 || len(e.f.got) != i {
			t.Fatalf("tentativa %d: n=%d pedidos=%d", i, n, len(e.f.got))
		}
	}
	if n, _ = once(t, w); n != 0 || len(e.f.got) != 3 {
		t.Fatalf("devia desistir ao fim de 3: n=%d pedidos=%d", n, len(e.f.got))
	}
	// um novo evento perdido, entretanto chegou uma mensagem mais recente → é a âncora e fecha tudo;
	// mas o chat já fez 3 pedidos nos últimos 7 dias: só volta a pedir depois da janela
	e.orphan(grp, "E")
	e.msg(grp, "F", time.Now().UnixMilli())
	if n, _ = once(t, w); n != 0 || len(e.f.got) != 3 {
		t.Fatalf("teto do chat: n=%d pedidos=%d", n, len(e.f.got))
	}
	e.clk.Advance(7*24*time.Hour + time.Minute)
	if n, _ = once(t, w); n != 1 || len(e.f.got) != 4 || e.f.got[3].id != "F" {
		t.Fatalf("novo órfão depois da janela: n=%d pedidos=%d %+v", n, len(e.f.got), e.f.got[len(e.f.got)-1])
	}
	if n, _ = once(t, w); n != 0 || len(e.f.got) != 4 {
		t.Fatalf("depois de âncora posterior fica tratado: n=%d pedidos=%d", n, len(e.f.got))
	}
}

// (a)+(b) 3 tentativas por mensagem, entre ciclos e entre Workers (restart), e nunca mais depois disso.
func TestPerMessageLimitStrictAcrossRestarts(t *testing.T) {
	e := newEnv(t)
	e.orphan(grp, "A1")
	// uma falha de envio não conta
	e.f.fail = 1
	if _, c := once(t, e.worker()); c != 0 || len(e.f.got) != 0 {
		t.Fatalf("falha contou: chats=%d pedidos=%d", c, len(e.f.got))
	}
	if v := e.state("heal3-try:" + key16(grp+"\x00A1")); v != "" {
		t.Fatalf("contador incrementado sem envio: %q", v)
	}
	for i := 1; i <= 3; i++ {
		once(t, e.worker()) // Worker novo a cada ciclo = restart sobre o mesmo banco
		if len(e.f.got) != i || e.f.got[i-1].id != "A1" {
			t.Fatalf("ciclo %d: pedidos=%+v", i, e.f.got)
		}
		e.clk.Advance(12 * time.Hour)
	}
	if v := e.state("heal3-try:" + key16(grp+"\x00A1")); v != "3" {
		t.Fatalf("contador=%q", v)
	}
	// nunca mais: nem noutro ciclo, nem depois de a janela do chat expirar, nem se o marcador de tratado se perder
	for i := 0; i < 3; i++ {
		e.clk.Advance(8 * 24 * time.Hour)
		if _, err := e.db.Exec(`DELETE FROM sync_state WHERE key=?`, "heal2:"+grp); err != nil {
			t.Fatal(err)
		}
		once(t, e.worker())
		if len(e.f.got) != 3 {
			t.Fatalf("pediu de novo uma mensagem com 3 tentativas: %+v", e.f.got)
		}
	}
	out := e.logs.String()
	if !strings.Contains(out, `"motivo":"limite_msg"`) || !strings.Contains(out, "recuperação: pedido de histórico") {
		t.Fatalf("logs em falta: %s", out)
	}
	if !strings.Contains(out, `"tentativa_msg":3`) || !strings.Contains(out, `"ancora":"em_falta"`) || !strings.Contains(out, `"chat":"`+short(grp)+`"`) {
		t.Fatalf("campos do log: %s", out)
	}
	if strings.Contains(out, "grupoA") || strings.Contains(out, `"A1"`) {
		t.Fatalf("log com JID ou id em claro: %s", out)
	}
}

// As chaves antigas heal2-try:<chat> não decidem nada (nem impedem nem permitem), e não são apagadas.
func TestLegacyTryKeysIgnored(t *testing.T) {
	e := newEnv(t)
	if _, err := e.db.Exec(`INSERT INTO sync_state (key, value, updated_ts) VALUES (?, '22', 1)`, "heal2-try:"+grp); err != nil {
		t.Fatal(err)
	}
	e.orphan(grp, "A1")
	once(t, e.worker())
	if len(e.f.got) != 1 {
		t.Fatalf("pedidos=%d", len(e.f.got))
	}
	if v := e.state("heal2-try:" + grp); v != "22" {
		t.Fatalf("chave antiga alterada: %q", v)
	}
}

// (c) teto de 3 pedidos por chat em 7 dias (persistido; Worker novo) e libertação depois da janela.
func TestChatCapSevenDays(t *testing.T) {
	e := newEnv(t)
	// cada ciclo: uma mensagem em falta nova, com uma mensagem arquivada posterior (âncora «posterior», trata tudo)
	for i, id := range []string{"A1", "A2", "A3"} {
		e.orphan(grp, id)
		e.msg(grp, "M"+id, time.Now().UnixMilli()+int64(i))
		once(t, e.worker())
		if len(e.f.got) != i+1 || e.f.got[i].id != "M"+id {
			t.Fatalf("pedido %d: %+v", i+1, e.f.got)
		}
		e.clk.Advance(24 * time.Hour)
	}
	e.orphan(grp, "A4")
	e.msg(grp, "MA4", time.Now().UnixMilli()+10)
	e.orphan(grpB, "B1") // outro chat não é afetado
	n, c := once(t, e.worker())
	if c != 1 || n != 1 || len(e.f.got) != 4 || e.f.got[3].chat != grpB {
		t.Fatalf("teto: n=%d chats=%d %+v", n, c, e.f.got)
	}
	if !strings.Contains(e.logs.String(), `"motivo":"limite_chat"`) {
		t.Fatalf("sem log limite_chat: %s", e.logs.String())
	}
	// a mensagem saltada por limite_chat continua por tratar
	os, _ := e.worker().Orphans(context.Background())
	found := false
	for _, o := range os {
		found = found || o.WAID == "A4"
	}
	if !found {
		t.Fatal("A4 não devia ficar tratada sem pedido")
	}
	// a janela começou no 1.º pedido (há 3 dias); 4 dias depois ainda bloqueado, depois liberta
	e.clk.Advance(3*24*time.Hour + 23*time.Hour)
	once(t, e.worker())
	if len(e.f.got) != 5 || e.f.got[4].chat != grpB {
		t.Fatalf("ainda dentro da janela devia pedir só o grupoB: %+v", e.f.got)
	}
	e.clk.Advance(2 * time.Hour)
	once(t, e.worker())
	if len(e.f.got) != 7 {
		t.Fatalf("depois da janela: %+v", e.f.got)
	}
	got := map[string]bool{}
	for _, r := range e.f.got[5:] {
		got[r.chat+"/"+r.id] = true
	}
	if !got[grp+"/MA4"] {
		t.Fatalf("depois da janela devia pedir A4 (âncora MA4): %+v", e.f.got)
	}
}

// MaxChats conta pedidos enviados; os chats saltados por limite não ocupam lugar.
func TestMaxChatsPerCycle(t *testing.T) {
	e := newEnv(t)
	for _, c := range []string{"grupo1@g.us", "grupo2@g.us", "grupo3@g.us", "grupo4@g.us", "grupo5@g.us", "grupo6@g.us", "grupo7@g.us"} {
		e.orphan(c, "X1")
	}
	if _, c := once(t, e.worker()); c != DefaultMaxChats || len(e.f.got) != DefaultMaxChats {
		t.Fatalf("chats=%d pedidos=%d", c, len(e.f.got))
	}
}

// (d) valores por defeito.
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
		t.Fatalf("outros: %+v", w)
	}
}

// (e) WA_MCP_HEAL_INTERVAL e WA_MCP_HEAL_MAX_CHATS.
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
		{"12", 12 * time.Hour, true}, // sem unidade
		{"-3h", 12 * time.Hour, true},
		{"0s", 12 * time.Hour, true},
		{"30m", time.Hour, true}, // abaixo do mínimo → mínimo
		{"1s", time.Hour, true},
	} {
		d, warn := ParseInterval(c.in)
		if d != c.want || (warn != "") != c.warn {
			t.Errorf("ParseInterval(%q) = %s, %q; quer %s aviso=%v", c.in, d, warn, c.want, c.warn)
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
			t.Errorf("ParseMaxChats(%q) = %d, %q; quer %d aviso=%v", c.in, n, warn, c.want, c.warn)
		}
	}
}

// (f) o arranque não corre um ciclo extra se o último foi há menos de Interval.
func TestFirstDelayAfterRestart(t *testing.T) {
	e := newEnv(t)
	w := e.worker()
	w.Startup = time.Minute
	if d := w.firstDelay(context.Background()); d != time.Minute {
		t.Fatalf("nunca correu: %s", d)
	}
	// desligado: o ciclo não corre e não é registado
	w.Connected = func() bool { return false }
	w.cycle(context.Background())
	if e.state(keyLastRun) != "" {
		t.Fatal("ciclo sem ligação registado")
	}
	w.Connected = nil
	w.cycle(context.Background())
	w2 := e.worker() // restart
	w2.Startup = time.Minute
	if d := w2.firstDelay(context.Background()); d != 12*time.Hour {
		t.Fatalf("logo depois: %s", d)
	}
	e.clk.Advance(5 * time.Hour)
	if d := w2.firstDelay(context.Background()); d != 7*time.Hour {
		t.Fatalf("5 h depois: %s", d)
	}
	e.clk.Advance(7*time.Hour - 30*time.Second)
	if d := w2.firstDelay(context.Background()); d != time.Minute {
		t.Fatalf("quase no intervalo, nunca abaixo do Startup: %s", d)
	}
	e.clk.Advance(time.Minute)
	if d := w2.firstDelay(context.Background()); d != time.Minute {
		t.Fatalf("intervalo cumprido: %s", d)
	}
}

// (f) ponta a ponta: com um ciclo recente registado, Run não pede nada no arranque; sem registo, pede.
func TestRunDoesNotRequestOnRestartWithinInterval(t *testing.T) {
	e := newEnv(t)
	e.orphan(grp, "A1")
	w := e.worker()
	w.Startup = time.Millisecond
	w.setState(context.Background(), keyLastRun, "x") // valor inválido = nunca correu
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	w.Run(ctx)
	if len(e.f.got) != 1 {
		t.Fatalf("primeiro arranque devia pedir: %+v", e.f.got)
	}
	e.clk.Advance(time.Hour)
	e.orphan(grpB, "B1")
	w2 := e.worker()
	w2.Startup = time.Millisecond
	ctx2, cancel2 := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel2()
	w2.Run(ctx2)
	if len(e.f.got) != 1 {
		t.Fatalf("restart 1 h depois do último ciclo não devia pedir: %+v", e.f.got)
	}
}
