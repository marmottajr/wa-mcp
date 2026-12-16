// Package heal recupera mensagens que chegaram ao serviço mas não foram arquivadas.
//
// Origem do problema (07/12/2026): numa mensagem de grupo o WhatsApp entrega duas cifras com o mesmo id —
// a chave de remetente (SKDM, "pkmsg") e o conteúdo ("skmsg"). A biblioteca emite um evento por cifra e o bruto
// deduplicava eventos de mensagem só por (chat, remetente, id): o evento da chave chegava primeiro e o do conteúdo
// era descartado. Corrigido em raw.naturalKey; o que já se perdeu fica como evento «só chave» sem mensagem
// correspondente — este pacote encontra-o e pede ao telemóvel principal (nunca a terceiros) o histórico recente
// desse chat, ancorado na mensagem em falta. As respostas entram pelo caminho normal do history sync.
//
// Cada pedido aparece no iPhone como «sincronização» (e, se não terminar, «sincronização interrompida»), por isso
// os pedidos são poucos e estritamente limitados (correção de 11/12/2026, DECISIONS n.º 85):
//   - no máximo 3 pedidos por mensagem em falta (chave chat+id, sync_state heal3-try:<hash>), verificado ANTES de
//     enviar; só conta um pedido enviado com sucesso; ao fim de 3 a mensagem fica tratada e nunca mais é pedida;
//   - no máximo 3 pedidos por chat em 7 dias (sync_state heal3-chat:<hash>), para chats que nunca respondem;
//   - um ciclo a cada 12 h (WA_MCP_HEAL_INTERVAL, mínimo 1 h), no máximo 5 chats por ciclo (WA_MCP_HEAL_MAX_CHATS);
//   - o instante do último ciclo fica em sync_state (heal-last-run): reiniciar não provoca um ciclo extra.
//
// As chaves antigas heal2-try:<chat> (contador por chat, cumulativo, que não impedia o envio) já não são lidas nem
// escritas; ficam no banco tal como estão. heal2:<chat> (último evento bruto tratado) continua em uso.
package heal

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"wa-mcp/internal/wa"
)

const (
	// DefaultInterval entre ciclos (antes 1 h).
	DefaultInterval = 12 * time.Hour
	// MinInterval: abaixo disto o valor configurado é subido para o mínimo (evita rajadas de pedidos ao telemóvel).
	MinInterval = time.Hour
	// DefaultMaxChats por ciclo (antes 15).
	DefaultMaxChats = 5
	// MaxMaxChats: teto do valor configurável.
	MaxMaxChats = 50

	// maxMsgTries: pedidos enviados por mensagem em falta (chat + id).
	maxMsgTries = 3
	// maxChatRequests pedidos por chat em chatWindow.
	maxChatRequests = 3
	chatWindow      = 7 * 24 * time.Hour

	keyLastRun = "heal-last-run"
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
	Interval  time.Duration // entre ciclos; 12 h (DefaultInterval)
	Startup   time.Duration // espera após arrancar, se o último ciclo foi há >= Interval (ou nunca); 3 min
	Gap       time.Duration // entre pedidos; 30 s
	MaxChats  int           // pedidos por ciclo; 5 (DefaultMaxChats)
	Now       func() time.Time
	Log       *slog.Logger
}

func (w *Worker) defaults() {
	if w.Window == 0 {
		w.Window = 14 * 24 * time.Hour
	}
	if w.Interval == 0 {
		w.Interval = DefaultInterval
	}
	if w.Startup == 0 {
		w.Startup = 3 * time.Minute
	}
	if w.Gap == 0 {
		w.Gap = 30 * time.Second
	}
	if w.MaxChats == 0 {
		w.MaxChats = DefaultMaxChats
	}
	if w.Now == nil {
		w.Now = time.Now
	}
	if w.Log == nil {
		w.Log = slog.Default()
	}
}

// ParseInterval interpreta WA_MCP_HEAL_INTERVAL (time.ParseDuration). Vazio → DefaultInterval sem aviso.
// Inválido ou ≤ 0 → DefaultInterval e aviso; abaixo de MinInterval → MinInterval e aviso. warn vazio = sem aviso.
func ParseInterval(v string) (d time.Duration, warn string) {
	v = strings.TrimSpace(v)
	if v == "" {
		return DefaultInterval, ""
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return DefaultInterval, fmt.Sprintf("WA_MCP_HEAL_INTERVAL inválido; a usar %s", DefaultInterval)
	}
	if d < MinInterval {
		return MinInterval, fmt.Sprintf("WA_MCP_HEAL_INTERVAL abaixo do mínimo; a usar %s", MinInterval)
	}
	return d, ""
}

// ParseMaxChats interpreta WA_MCP_HEAL_MAX_CHATS (inteiro 1..MaxMaxChats). Vazio → DefaultMaxChats sem aviso;
// inválido ou fora do intervalo → DefaultMaxChats e aviso.
func ParseMaxChats(v string) (n int, warn string) {
	v = strings.TrimSpace(v)
	if v == "" {
		return DefaultMaxChats, ""
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > MaxMaxChats {
		return DefaultMaxChats, fmt.Sprintf("WA_MCP_HEAL_MAX_CHATS inválido (1..%d); a usar %d", MaxMaxChats, DefaultMaxChats)
	}
	return n, ""
}

func (w *Worker) Run(ctx context.Context) {
	w.defaults()
	if !sleep(ctx, w.firstDelay(ctx)) {
		return
	}
	for {
		w.cycle(ctx)
		if !sleep(ctx, w.Interval) {
			return
		}
	}
}

// firstDelay: se o último ciclo (heal-last-run) foi há menos de Interval, espera o que falta (um restart/deploy não
// provoca um ciclo extra); se nunca correu ou já passou o Interval, só o Startup.
func (w *Worker) firstDelay(ctx context.Context) time.Duration {
	w.defaults()
	last, ok := w.getInt(ctx, keyLastRun)
	if !ok {
		return w.Startup
	}
	elapsed := w.Now().Sub(time.UnixMilli(last))
	if elapsed < 0 { // relógio andou para trás: não há como saber, espera um intervalo inteiro
		return w.Interval
	}
	if elapsed >= w.Interval {
		return w.Startup
	}
	if rest := w.Interval - elapsed; rest > w.Startup {
		return rest
	}
	return w.Startup
}

// cycle corre um ciclo (se ligado) e regista o instante em heal-last-run.
func (w *Worker) cycle(ctx context.Context) {
	w.defaults()
	if w.Connected != nil && !w.Connected() {
		return
	}
	n, chats, err := w.Once(ctx)
	if ctx.Err() == nil {
		w.setState(ctx, keyLastRun, strconv.FormatInt(w.Now().UnixMilli(), 10))
	}
	if err != nil {
		w.Log.Warn("recuperação: ciclo falhou", "err", err)
	} else if n > 0 {
		w.Log.Info("recuperação: histórico pedido ao telemóvel", "mensagens_em_falta", n, "chats", chats)
	}
}

// Orphans devolve os eventos «só chave» sem mensagem, mais recentes primeiro, ainda não tratados
// (raw id acima do último tratado por chat, heal2:<chat>).
func (w *Worker) Orphans(ctx context.Context) ([]Orphan, error) {
	w.defaults()
	zd, err := zstd.NewReader(nil)
	if err != nil {
		return nil, err
	}
	defer zd.Close()
	since := w.Now().Add(-w.Window).UnixMilli()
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

// Once pede o histórico dos chats com mensagens em falta. Devolve (mensagens em falta nos chats pedidos, chats pedidos).
//
// Regras (por chat, do mais recente para o mais antigo, até MaxChats pedidos enviados):
//   - a «mensagem em falta» do chat é a órfã mais recente; é ELA que conta para o limite por mensagem, seja qual for
//     a âncora enviada (ver abaixo) — assim o limite é estável mesmo que a âncora mude entre ciclos;
//   - antes de enviar: se essa mensagem já tem maxMsgTries pedidos → não pede e marca todas as órfãs do chat como
//     tratadas (motivo limite_msg); se o chat já tem maxChatRequests pedidos na janela de 7 dias → não pede e não
//     marca nada (motivo limite_chat; volta a ser considerado quando a janela expirar, se ainda estiver nos 14 dias);
//   - os contadores só incrementam depois de RequestHistory devolver sucesso; não há outro caminho que chame
//     RequestHistory.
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
	total, chats := 0, 0
	for _, g := range gs {
		if chats >= w.MaxChats {
			break
		}
		if ctx.Err() != nil {
			return total, chats, ctx.Err()
		}
		chatH, msgH := short(g.chat), short(g.newest.WAID)
		// limite por mensagem: verificado antes de tudo
		msgKey := "heal3-try:" + key16(g.chat+"\x00"+g.newest.WAID)
		tries, _ := w.getInt(ctx, msgKey)
		if tries >= maxMsgTries {
			w.markAll(ctx, g.chat, byChat[g.chat])
			w.Log.Info("recuperação: pedido saltado", "motivo", "limite_msg", "chat", chatH, "msg_id", msgH, "tentativas_msg", tries)
			continue
		}
		// teto por chat (janela de 7 dias a contar do primeiro pedido da janela)
		chatKey := "heal3-chat:" + key16(g.chat)
		winCount, winStart := w.chatWindow(ctx, chatKey)
		if winCount >= maxChatRequests {
			w.Log.Info("recuperação: pedido saltado", "motivo", "limite_chat", "chat", chatH, "msg_id", msgH,
				"pedidos_chat_janela", winCount, "janela_ate", time.UnixMilli(winStart).Add(chatWindow).UTC().Format(time.RFC3339))
			continue
		}

		if chats > 0 && !sleep(ctx, w.Gap) {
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
		// mais recente em falta, usa-se essa (apanha-a; âncora «posterior»); senão a própria em falta («em_falta»; a
		// última do chat só se recupera quando chegar outra depois — por isso até maxMsgTries tentativas, uma por
		// ciclo). Em ambos os casos a tentativa conta para a mensagem em falta (g.newest), não para a âncora.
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
			w.Log.Warn("recuperação: pedido falhou", "chat", chatH, "msg_id", msgH, "err", err)
			continue
		}
		// enviado: só agora contam as tentativas
		tries++
		w.setState(ctx, msgKey, strconv.FormatInt(tries, 10))
		now := w.Now()
		if winCount == 0 {
			winStart = now.UnixMilli()
		}
		winCount++
		w.setState(ctx, chatKey, strconv.Itoa(winCount)+":"+strconv.FormatInt(winStart, 10))
		ancora := "em_falta"
		if later {
			ancora = "posterior"
		}
		w.Log.Info("recuperação: pedido de histórico", "chat", chatH, "msg_id", msgH, "tentativa_msg", tries,
			"pedidos_chat_janela", winCount, "count", count, "ancora", ancora)

		// dá-se por tratado tudo o que é mais antigo que a âncora (com âncora posterior: todas as órfãs do chat);
		// a mais recente em falta, sem mensagem posterior, repete até maxMsgTries pedidos
		var maxID int64
		for _, o := range byChat[g.chat] {
			if o.TSMillis < anchor.TSMillis && o.RawID > maxID {
				maxID = o.RawID
			}
		}
		if maxID > 0 {
			w.setState(ctx, "heal2:"+g.chat, strconv.FormatInt(maxID, 10))
		}
		if tries >= maxMsgTries {
			w.markAll(ctx, g.chat, byChat[g.chat])
		}
		total += g.n
		chats++
	}
	return total, chats, nil
}

// markAll dá por tratadas todas as órfãs atuais do chat (heal2:<chat> = maior raw id).
func (w *Worker) markAll(ctx context.Context, chat string, os []Orphan) {
	var maxID int64
	for _, o := range os {
		if o.RawID > maxID {
			maxID = o.RawID
		}
	}
	if maxID > 0 {
		w.setState(ctx, "heal2:"+chat, strconv.FormatInt(maxID, 10))
	}
}

// chatWindow devolve (pedidos na janela atual, início da janela em ms); janela expirada ou ausente → (0, 0).
func (w *Worker) chatWindow(ctx context.Context, key string) (int, int64) {
	var v string
	if w.DB.QueryRowContext(ctx, `SELECT value FROM sync_state WHERE key=?`, key).Scan(&v) != nil {
		return 0, 0
	}
	c, s, ok := strings.Cut(v, ":")
	if !ok {
		return 0, 0
	}
	n, err1 := strconv.Atoi(c)
	start, err2 := strconv.ParseInt(s, 10, 64)
	if err1 != nil || err2 != nil {
		return 0, 0
	}
	if w.Now().Sub(time.UnixMilli(start)) >= chatWindow {
		return 0, 0
	}
	return n, start
}

func (w *Worker) getInt(ctx context.Context, key string) (int64, bool) {
	var v string
	if w.DB.QueryRowContext(ctx, `SELECT value FROM sync_state WHERE key=?`, key).Scan(&v) != nil {
		return 0, false
	}
	n, err := strconv.ParseInt(v, 10, 64)
	return n, err == nil
}

func (w *Worker) setState(ctx context.Context, key, val string) {
	_, err := w.DB.ExecContext(ctx, `INSERT INTO sync_state (key, value, updated_ts) VALUES (?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_ts=excluded.updated_ts`, key, val, w.Now().UnixMilli())
	if err != nil {
		w.Log.Warn("recuperação: estado não gravado", "err", err)
	}
}

// short: 8 hex do sha256 (para logs; nunca o JID nem o id).
func short(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:4]) }

// key16: 16 hex do sha256 (chaves de sync_state).
func key16(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:8]) }

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
