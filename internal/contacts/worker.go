// Package contacts syncs the address-book names from the primary phone.
//
// The phone sends the address book to linked devices in the "critical_unblock_low" app state; the
// library keeps it in its contact store (without emitting events on full sync). This
// worker reads that store (read-only, through the library API), writes the result as raw
// "other:ContactsSnapshot" — ingestion applies it like any other event, so
// `reprocess` reproduces everything without network access — and requests a full app-state sync if the address book
// has not arrived yet (without re-pairing). Live changes (events.Contact) arrive through the normal path;
// each one also schedules a new full snapshot, which fixes cases where the phone
// removes the PN form and keeps the LID form of the same contact.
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
	Startup   time.Duration // wait after startup (initial history sync / app state); 60 s
	Refresh   time.Duration // periodic check (hash); 6 h
	Debounce  time.Duration // after a live contact event; 15 s
	Log       *slog.Logger

	once  sync.Once
	mu    sync.Mutex
	poke  chan struct{}
	stats Stats
}

// Stats — counts (never names) from the last cycle, for logs and diagnostics.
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

// Poke schedules a full snapshot (a live contact event has just arrived).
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
			w.Log.Warn("contacts: cycle failed", "err", err)
		} else {
			w.Log.Info("contacts: synced", "entries", st.Entries, "address_book", st.Agenda, "business", st.Business,
				"lid_mapped", st.Mapped, "full_sync", st.FullSync, "saved", st.Saved)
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
			select { // coalesce bursts
			case <-w.poke:
			default:
			}
			force = true
		}
	}
}

// Once runs one cycle. first: also requests the pending app-state changes; force: writes
// the snapshot even if it has not changed since the last one written.
func (w *Worker) Once(ctx context.Context, first, force bool) (Stats, error) {
	w.init()
	var st Stats
	if first {
		// changes made while the service was down (incremental, cheap); an error does not block the rest
		if err := w.Src.SyncContactsState(ctx, false); err != nil {
			w.Log.Warn("contacts: incremental app state", "err", err)
		}
	}
	entries, err := w.Src.ContactSnapshot(ctx)
	if err != nil {
		return st, err
	}
	if countAgenda(entries) == 0 && w.fullSyncDue(ctx) {
		// the address book never reached this device: request the full snapshot (without re-pairing)
		st.FullSync = true
		w.markFullSync(ctx)
		if err := w.Src.SyncContactsState(ctx, true); err != nil {
			w.Log.Warn("contacts: app state full sync", "err", err)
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

// fullSyncDue: at most one full sync per day while the address book remains empty.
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
