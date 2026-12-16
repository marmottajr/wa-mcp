// Package heal recovers messages that reached the service but were not archived.
//
// Origin of the problem (07/12/2026): for a group message WhatsApp delivers two ciphertexts with the same id —
// the sender key (SKDM, "pkmsg") and the content ("skmsg"). The library emits one event per ciphertext and the raw store
// deduplicated message events only by (chat, sender, id): the key event arrived first and the content event
// was discarded. Fixed in raw.naturalKey; what was already lost remains as a «key only» event with no matching
// message — this package finds it and asks the primary phone (never third parties) for the recent history
// of that chat, anchored on the missing message. The responses come in through the normal history sync path.
//
// Each request shows up on the phone as «sincronização» ("syncing"; and, if it does not finish, «sincronização
// interrompida», "sync interrupted"), so requests are few and strictly limited (fix of 11/12/2026, DECISIONS no. 85):
//   - at most 3 requests per missing message (key chat+id, sync_state heal3-try:<hash>), checked BEFORE
//     sending; only a successfully sent request counts; after 3 the message is marked handled and never requested again;
//   - at most 3 requests per chat in 7 days (sync_state heal3-chat:<hash>), for chats that never respond;
//   - one cycle every 12 h (WA_MCP_HEAL_INTERVAL, minimum 1 h), at most 5 chats per cycle (WA_MCP_HEAL_MAX_CHATS);
//   - the time of the last cycle is kept in sync_state (heal-last-run): restarting does not cause an extra cycle.
//
// The old heal2-try:<chat> keys (per-chat counter, cumulative, which did not block sending) are no longer read or
// written; they stay in the database as they are. heal2:<chat> (last raw event handled) is still in use.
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
	// DefaultInterval between cycles (previously 1 h).
	DefaultInterval = 12 * time.Hour
	// MinInterval: below this the configured value is raised to the minimum (avoids bursts of requests to the phone).
	MinInterval = time.Hour
	// DefaultMaxChats per cycle (previously 15).
	DefaultMaxChats = 5
	// MaxMaxChats: cap on the configurable value.
	MaxMaxChats = 50

	// maxMsgTries: requests sent per missing message (chat + id).
	maxMsgTries = 3
	// maxChatRequests requests per chat in chatWindow.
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

// Orphan — a «key only» message event with no archived message with the same id.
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
	Window    time.Duration // recent events only; 14 days
	Interval  time.Duration // between cycles; 12 h (DefaultInterval)
	Startup   time.Duration // wait after startup, if the last cycle was >= Interval ago (or never); 3 min
	Gap       time.Duration // between requests; 30 s
	MaxChats  int           // requests per cycle; 5 (DefaultMaxChats)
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

// ParseInterval parses WA_MCP_HEAL_INTERVAL (time.ParseDuration). Empty → DefaultInterval without a warning.
// Invalid or ≤ 0 → DefaultInterval and a warning; below MinInterval → MinInterval and a warning. Empty warn = no warning.
func ParseInterval(v string) (d time.Duration, warn string) {
	v = strings.TrimSpace(v)
	if v == "" {
		return DefaultInterval, ""
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return DefaultInterval, fmt.Sprintf("invalid WA_MCP_HEAL_INTERVAL; using %s", DefaultInterval)
	}
	if d < MinInterval {
		return MinInterval, fmt.Sprintf("WA_MCP_HEAL_INTERVAL below the minimum; using %s", MinInterval)
	}
	return d, ""
}

// ParseMaxChats parses WA_MCP_HEAL_MAX_CHATS (integer 1..MaxMaxChats). Empty → DefaultMaxChats without a warning;
// invalid or out of range → DefaultMaxChats and a warning.
func ParseMaxChats(v string) (n int, warn string) {
	v = strings.TrimSpace(v)
	if v == "" {
		return DefaultMaxChats, ""
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > MaxMaxChats {
		return DefaultMaxChats, fmt.Sprintf("invalid WA_MCP_HEAL_MAX_CHATS (1..%d); using %d", MaxMaxChats, DefaultMaxChats)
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

// firstDelay: if the last cycle (heal-last-run) was less than Interval ago, waits for the remainder (a restart/deploy does not
// cause an extra cycle); if it never ran or Interval has already passed, only Startup.
func (w *Worker) firstDelay(ctx context.Context) time.Duration {
	w.defaults()
	last, ok := w.getInt(ctx, keyLastRun)
	if !ok {
		return w.Startup
	}
	elapsed := w.Now().Sub(time.UnixMilli(last))
	if elapsed < 0 { // clock went backwards: no way to know, wait a full interval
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

// cycle runs one cycle (if enabled) and records the time in heal-last-run.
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
		w.Log.Warn("recovery: cycle failed", "err", err)
	} else if n > 0 {
		w.Log.Info("recovery: history requested from the phone", "missing_messages", n, "chats", chats)
	}
}

// Orphans returns the «key only» events without a message, newest first, not yet handled
// (raw id above the last handled one per chat, heal2:<chat>).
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

// Once requests the history of chats with missing messages. Returns (missing messages in the requested chats, requested chats).
//
// Rules (per chat, newest to oldest, up to MaxChats requests sent):
//   - the chat's «missing message» is the newest orphan; IT is what counts towards the per-message limit, whatever
//     anchor is sent (see below) — so the limit is stable even if the anchor changes between cycles;
//   - before sending: if that message already has maxMsgTries requests → do not request, and mark all the chat's orphans as
//     handled (reason msg_limit); if the chat already has maxChatRequests requests in the 7-day window → do not request and
//     mark nothing (reason chat_limit; it is considered again when the window expires, if still within the 14 days);
//   - the counters only increment after RequestHistory returns success; there is no other path that calls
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
		// per-message limit: checked before anything else
		msgKey := "heal3-try:" + key16(g.chat+"\x00"+g.newest.WAID)
		tries, _ := w.getInt(ctx, msgKey)
		if tries >= maxMsgTries {
			w.markAll(ctx, g.chat, byChat[g.chat])
			w.Log.Info("recovery: request skipped", "reason", "msg_limit", "chat", chatH, "msg_id", msgH, "msg_attempts", tries)
			continue
		}
		// per-chat cap (7-day window counted from the window's first request)
		chatKey := "heal3-chat:" + key16(g.chat)
		winCount, winStart := w.chatWindow(ctx, chatKey)
		if winCount >= maxChatRequests {
			w.Log.Info("recovery: request skipped", "reason", "chat_limit", "chat", chatH, "msg_id", msgH,
				"chat_window_requests", winCount, "window_until", time.UnixMilli(winStart).Add(chatWindow).UTC().Format(time.RFC3339))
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
		// The phone returns the messages BEFORE the anchor: if there is already an archived message newer than the
		// newest missing one, that one is used (it catches it; «posterior» anchor); otherwise the missing one itself («em_falta»; the
		// chat's last message is only recovered when another one arrives after it — hence up to maxMsgTries attempts, one per
		// cycle). In both cases the attempt counts towards the missing message (g.newest), not towards the anchor.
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
			w.Log.Warn("recovery: request failed", "chat", chatH, "msg_id", msgH, "err", err)
			continue
		}
		// sent: only now do the attempts count
		tries++
		w.setState(ctx, msgKey, strconv.FormatInt(tries, 10))
		now := w.Now()
		if winCount == 0 {
			winStart = now.UnixMilli()
		}
		winCount++
		w.setState(ctx, chatKey, strconv.Itoa(winCount)+":"+strconv.FormatInt(winStart, 10))
		anchorKind := "missing"
		if later {
			anchorKind = "later"
		}
		w.Log.Info("recovery: history request", "chat", chatH, "msg_id", msgH, "msg_attempt", tries,
			"chat_window_requests", winCount, "count", count, "anchor", anchorKind)

		// everything older than the anchor is considered handled (with a later anchor: all the chat's orphans);
		// the newest missing one, with no later message, is retried up to maxMsgTries requests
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

// markAll marks all of the chat's current orphans as handled (heal2:<chat> = highest raw id).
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

// chatWindow returns (requests in the current window, window start in ms); expired or missing window → (0, 0).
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
		w.Log.Warn("recovery: state not saved", "err", err)
	}
}

// short: 8 hex chars of the sha256 (for logs; never the JID or the id).
func short(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:4]) }

// key16: 16 hex chars of the sha256 (sync_state keys).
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
