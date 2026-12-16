// Package contacts sincroniza os nomes da agenda do telemóvel principal.
//
// O telemóvel envia a agenda aos aparelhos ligados no app state "critical_unblock_low"; a
// biblioteca guarda-a no seu armazém de contactos (sem emitir eventos no full sync). Este
// worker lê esse armazém (só leitura, pela API da biblioteca), grava o resultado como bruto
// "other:ContactsSnapshot" — a ingestão aplica-o como qualquer outro evento, por isso
// `reprocess` reproduz tudo sem rede — e pede um full sync do app state se a agenda ainda não
// chegou (sem re-emparelhar). Alterações em direto (events.Contact) chegam pelo caminho normal;
// cada uma agenda também um novo snapshot completo, que corrige casos em que o telemóvel
// remove a forma PN e mantém a forma LID do mesmo contacto.
package contacts

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"wa-mcp/internal/wa"
)

type Source interface {
	ContactSnapshot(ctx context.Context) ([]wa.ContactEntry, error)
	SyncContactsState(ctx context.Context, full bool) error
}

type Saver interface {
	SaveEvent(ctx context.Context, ev wa.Event) (bool, error)
}

const chunkSize = 400

type Worker struct {
	DB        *sql.DB
	Src       Source
	Raw       Saver
	Connected func() bool
	OnSaved   func()
	Startup   time.Duration // espera após arrancar (history sync / app state iniciais); 60 s
	Refresh   time.Duration // verificação periódica (hash); 6 h
	Debounce  time.Duration // após um evento de contacto em direto; 15 s
	Log       *slog.Logger

	once  sync.Once
	mu    sync.Mutex
	poke  chan struct{}
	stats Stats
}

// Stats — contagens (nunca nomes) do último ciclo, para logs e diagnóstico.
type Stats struct {
	Entries, Agenda, Business, Mapped int
	FullSync                          bool
	Saved                             bool
}

func (w *Worker) init() {
	w.once.Do(func() {
		if w.Startup == 0 {
			w.Startup = 60 * time.Second
		}
		if w.Refresh == 0 {
			w.Refresh = 6 * time.Hour
		}
		if w.Debounce == 0 {
			w.Debounce = 15 * time.Second
		}
		if w.Log == nil {
			w.Log = slog.Default()
		}
		w.poke = make(chan struct{}, 1)
	})
}

// Poke agenda um snapshot completo (um evento de contacto em direto acabou de chegar).
func (w *Worker) Poke() {
	w.init()
	select {
	case w.poke <- struct{}{}:
	default:
	}
}

func (w *Worker) LastStats() Stats {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stats
}

func (w *Worker) Run(ctx context.Context) {
	w.init()
	if !sleep(ctx, w.Startup) {
		return
	}
	force := false
	first := true
	for {
		if ctx.Err() != nil {
			return
		}
		if w.Connected != nil && !w.Connected() {
			if !sleep(ctx, 10*time.Second) {
				return
			}
			continue
		}
		st, err := w.Once(ctx, first, force)
		if err != nil {
			w.Log.Warn("contactos: ciclo falhou", "err", err)
		} else {
			w.Log.Info("contactos: sincronizados", "entradas", st.Entries, "agenda", st.Agenda, "comercial", st.Business,
				"lid_mapeados", st.Mapped, "full_sync", st.FullSync, "gravado", st.Saved)
		}
		first, force = false, false
		select {
		case <-ctx.Done():
			return
		case <-time.After(w.Refresh):
		case <-w.poke:
			if !sleep(ctx, w.Debounce) {
				return
			}
			select { // juntar rajadas
			case <-w.poke:
			default:
			}
			force = true
		}
	}
}

// Once corre um ciclo. first: pede também as alterações pendentes do app state; force: grava
// o snapshot mesmo que não tenha mudado desde o último gravado.
func (w *Worker) Once(ctx context.Context, first, force bool) (Stats, error) {
	w.init()
	var st Stats
	if first {
		// alterações feitas com o serviço desligado (incremental, barato); erro não impede o resto
		if err := w.Src.SyncContactsState(ctx, false); err != nil {
			w.Log.Warn("contactos: app state incremental", "err", err)
		}
	}
	entries, err := w.Src.ContactSnapshot(ctx)
	if err != nil {
		return st, err
	}
	if countAgenda(entries) == 0 && w.fullSyncDue(ctx) {
		// a agenda nunca chegou a este aparelho: pedir o snapshot completo (sem re-emparelhar)
		st.FullSync = true
		w.markFullSync(ctx)
		if err := w.Src.SyncContactsState(ctx, true); err != nil {
			w.Log.Warn("contactos: full sync do app state", "err", err)
		} else if entries, err = w.Src.ContactSnapshot(ctx); err != nil {
			return st, err
		}
	}
	st.Entries, st.Agenda, st.Business, st.Mapped = len(entries), countAgenda(entries), 0, 0
	for _, e := range entries {
		if e.BusinessName != "" {
			st.Business++
		}
		if e.AltJID != "" {
			st.Mapped++
		}
	}
	h := hashEntries(entries)
	if !force && h == w.getState(ctx, "contacts:hash") {
		w.set(st)
		return st, nil
	}
	now := time.Now().UnixNano()
	for i := 0; i < len(entries); i += chunkSize {
		end := i + chunkSize
		if end > len(entries) {
			end = len(entries)
		}
		b, _ := json.Marshal(wa.ContactsSnapshot{TakenNS: now, Contacts: entries[i:end]})
		if _, err := w.Raw.SaveEvent(ctx, wa.Event{Kind: wa.EvOther, Subtype: "ContactsSnapshot", Payload: b, PayloadFormat: "json/v1"}); err != nil {
			return st, err
		}
	}
	w.setState(ctx, "contacts:hash", h)
	st.Saved = true
	if w.OnSaved != nil {
		w.OnSaved()
	}
	w.set(st)
	return st, nil
}

func (w *Worker) set(s Stats) { w.mu.Lock(); w.stats = s; w.mu.Unlock() }

func countAgenda(es []wa.ContactEntry) int {
	n := 0
	for _, e := range es {
		if e.AgendaName != "" || e.AgendaFirst != "" {
			n++
		}
	}
	return n
}

func hashEntries(es []wa.ContactEntry) string {
	h := sha256.New()
	b, _ := json.Marshal(es)
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

// fullSyncDue: no máximo um full sync por dia quando a agenda continua vazia.
func (w *Worker) fullSyncDue(ctx context.Context) bool {
	v := w.getState(ctx, "contacts:fullsync_ms")
	if v == "" {
		return true
	}
	ms, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return true
	}
	return time.Since(time.UnixMilli(ms)) > 24*time.Hour
}

func (w *Worker) markFullSync(ctx context.Context) {
	w.setState(ctx, "contacts:fullsync_ms", itoa(time.Now().UnixMilli()))
}

func (w *Worker) getState(ctx context.Context, key string) string {
	var v string
	_ = w.DB.QueryRowContext(ctx, `SELECT value FROM sync_state WHERE key=?`, key).Scan(&v)
	return v
}

func (w *Worker) setState(ctx context.Context, key, val string) {
	now := time.Now().UnixMilli()
	_, _ = w.DB.ExecContext(ctx, `INSERT INTO sync_state (key, value, updated_ts) VALUES (?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_ts=excluded.updated_ts`, key, val, now)
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
