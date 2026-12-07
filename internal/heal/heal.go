// Package heal recupera mensagens que chegaram ao serviço mas não foram arquivadas.
//
// Origem do problema (07/12/2026): numa mensagem de grupo o WhatsApp entrega duas cifras com o mesmo id —
// a chave de remetente (SKDM, "pkmsg") e o conteúdo ("skmsg"). A biblioteca emite um evento por cifra e o bruto
// deduplicava eventos de mensagem só por (chat, remetente, id): o evento da chave chegava primeiro e o do conteúdo
// era descartado. Corrigido em raw.naturalKey; o que já se perdeu fica como evento «só chave» sem mensagem
// correspondente — este pacote encontra-o e pede ao telemóvel principal (nunca a terceiros) o histórico recente
// desse chat, ancorado na mensagem em falta. As respostas entram pelo caminho normal do history sync.
package heal

import (
	"context"
	"database/sql"
	"log/slog"
	"sort"
	"strconv"
	"time"

	"github.com/klauspost/compress/zstd"

	"wa-mcp/internal/wa"
)

type Decoder interface {
	DecodeLive(b []byte) (*wa.Parsed, error)
}

type Requester interface {
	RequestHistory(ctx context.Context, chatJID, anchorID, anchorSender string, anchorFromMe bool, anchorTS int64, count int) error
}

// Orphan — evento de mensagem «só chave» sem mensagem arquivada com o mesmo id.
type Orphan struct {
	RawID    int64
	ChatJID  string
	WAID     string
	Sender   string
	FromMe   bool
	TSMillis int64
}

type Worker struct {
	DB        *sql.DB
	Dec       Decoder
	Req       Requester
	Connected func() bool
	Window    time.Duration // só eventos recentes; 14 dias
	Interval  time.Duration // entre ciclos; 1 h
	Startup   time.Duration // espera após arrancar; 3 min
	Gap       time.Duration // entre pedidos; 30 s
	MaxChats  int           // por ciclo; 15
	Log       *slog.Logger
}

func (w *Worker) defaults() {
	if w.Window == 0 {
		w.Window = 14 * 24 * time.Hour
	}
	if w.Interval == 0 {
		w.Interval = time.Hour
	}
	if w.Startup == 0 {
		w.Startup = 3 * time.Minute
	}
	if w.Gap == 0 {
		w.Gap = 30 * time.Second
	}
	if w.MaxChats == 0 {
		w.MaxChats = 15
	}
	if w.Log == nil {
		w.Log = slog.Default()
	}
}

func (w *Worker) Run(ctx context.Context) {
	w.defaults()
	if !sleep(ctx, w.Startup) {
		return
	}
	for {
		if w.Connected == nil || w.Connected() {
			n, chats, err := w.Once(ctx)
			if err != nil {
				w.Log.Warn("recuperação: ciclo falhou", "err", err)
			} else if n > 0 {
				w.Log.Info("recuperação: histórico pedido ao telemóvel", "mensagens_em_falta", n, "chats", chats)
			}
		}
		if !sleep(ctx, w.Interval) {
			return
		}
	}
}

// Orphans devolve os eventos «só chave» sem mensagem, mais recentes primeiro, ainda não tratados
// (raw id acima do último pedido por chat).
func (w *Worker) Orphans(ctx context.Context) ([]Orphan, error) {
	w.defaults()
	zd, err := zstd.NewReader(nil)
	if err != nil {
		return nil, err
	}
	defer zd.Close()
	since := time.Now().Add(-w.Window).UnixMilli()
	rows, err := w.DB.QueryContext(ctx, `SELECT r.id, r.chat_jid, r.payload FROM raw_events r
		WHERE r.kind='message' AND r.received_ts>=? AND r.chat_jid IS NOT NULL AND r.wa_message_id IS NOT NULL
		AND r.id > COALESCE((SELECT CAST(value AS INTEGER) FROM sync_state WHERE key='heal2:'||r.chat_jid),0)
		AND NOT EXISTS (SELECT 1 FROM messages m JOIN chats c ON c.id=m.chat_id WHERE c.jid=r.chat_jid AND m.wa_message_id=r.wa_message_id)
		ORDER BY r.id DESC`, since)
	if err != nil {
		return nil, err
	}
	type cand struct {
		id   int64
		chat string
		blob []byte
	}
	var cands []cand
	for rows.Next() {
		var c cand
		if rows.Scan(&c.id, &c.chat, &c.blob) == nil {
			cands = append(cands, c)
		}
	}
	rows.Close()
	var out []Orphan
	for _, c := range cands {
		b, err := zd.DecodeAll(c.blob, nil)
		if err != nil {
			continue
		}
		p, err := w.Dec.DecodeLive(b)
		if err != nil || p == nil || p.Ignored != "sender_key_distribution" {
			continue
		}
		out = append(out, Orphan{RawID: c.id, ChatJID: c.chat, WAID: p.Info.WAMessageID, Sender: p.Info.SenderJID, FromMe: p.Info.FromMe, TSMillis: p.Info.TS.UnixMilli()})
	}
	return out, nil
}

// Once pede o histórico dos chats com mensagens em falta. Devolve (mensagens em falta, chats pedidos).
func (w *Worker) Once(ctx context.Context) (int, int, error) {
	w.defaults()
	orphans, err := w.Orphans(ctx)
	if err != nil {
		return 0, 0, err
	}
	byChat := map[string][]Orphan{}
	for _, o := range orphans {
		byChat[o.ChatJID] = append(byChat[o.ChatJID], o)
	}
	type group struct {
		chat   string
		newest Orphan
		n      int
	}
	var gs []group
	for chat, os := range byChat {
		g := group{chat: chat, n: len(os), newest: os[0]}
		for _, o := range os {
			if o.TSMillis > g.newest.TSMillis {
				g.newest = o
			}
		}
		gs = append(gs, g)
	}
	sort.Slice(gs, func(i, k int) bool { return gs[i].newest.TSMillis > gs[k].newest.TSMillis })
	if len(gs) > w.MaxChats {
		gs = gs[:w.MaxChats]
	}
	total, chats := 0, 0
	for i, g := range gs {
		if i > 0 && !sleep(ctx, w.Gap) {
			return total, chats, ctx.Err()
		}
		if w.Connected != nil && !w.Connected() {
			break
		}
		count := g.n*3 + 10
		if count > 100 {
			count = 100
		}
		// O telemóvel devolve as mensagens ANTERIORES à âncora: se já há uma mensagem arquivada mais recente que a
		// mais recente em falta, usa-se essa (apanha-a); senão a própria em falta (a última do chat só se recupera
		// quando chegar outra depois — por isso há até 3 tentativas, uma por ciclo).
		anchor := Orphan{ChatJID: g.chat, WAID: g.newest.WAID, Sender: g.newest.Sender, FromMe: g.newest.FromMe, TSMillis: g.newest.TSMillis}
		later := false
		var wid, snd string
		var fm int
		var ts int64
		if err := w.DB.QueryRowContext(ctx, `SELECT m.wa_message_id, m.sender_jid, m.from_me, m.ts FROM messages m JOIN chats c ON c.id=m.chat_id
			WHERE c.jid=? AND m.ts>? ORDER BY m.ts DESC, m.id DESC LIMIT 1`, g.chat, g.newest.TSMillis).Scan(&wid, &snd, &fm, &ts); err == nil {
			anchor = Orphan{ChatJID: g.chat, WAID: wid, Sender: snd, FromMe: fm == 1, TSMillis: ts}
			later = true
		}
		if err := w.Req.RequestHistory(ctx, g.chat, anchor.WAID, anchor.Sender, anchor.FromMe, anchor.TSMillis, count); err != nil {
			w.Log.Warn("recuperação: pedido falhou", "err", err)
			continue
		}
		// dá-se por tratado tudo o que é mais antigo que a âncora; o topo (sem mensagem posterior) repete até 3 vezes
		var maxID int64
		for _, o := range byChat[g.chat] {
			if o.TSMillis < anchor.TSMillis && o.RawID > maxID {
				maxID = o.RawID
			}
		}
		tries := 0
		if !later {
			tries = w.bumpTries(ctx, g.chat)
			if tries >= maxTopTries {
				for _, o := range byChat[g.chat] {
					if o.RawID > maxID {
						maxID = o.RawID
					}
				}
			}
		}
		if maxID > 0 {
			w.setState(ctx, "heal2:"+g.chat, strconv.FormatInt(maxID, 10))
		}
		total += g.n
		chats++
	}
	return total, chats, nil
}

const maxTopTries = 3

func (w *Worker) setState(ctx context.Context, key, val string) {
	now := time.Now().UnixMilli()
	_, _ = w.DB.ExecContext(ctx, `INSERT INTO sync_state (key, value, updated_ts) VALUES (?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_ts=excluded.updated_ts`, key, val, now)
}

// bumpTries conta os pedidos feitos sem mensagem posterior à última em falta.
func (w *Worker) bumpTries(ctx context.Context, chat string) int {
	var v string
	_ = w.DB.QueryRowContext(ctx, `SELECT value FROM sync_state WHERE key=?`, "heal2-try:"+chat).Scan(&v)
	n, _ := strconv.Atoi(v)
	n++
	w.setState(ctx, "heal2-try:"+chat, strconv.Itoa(n))
	return n
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
