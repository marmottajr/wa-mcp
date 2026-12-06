// Package session: supervisor de ligação (backoff exponencial com jitter 2 s → 5 min,
// reset após 10 min estável), tratamento dos eventos de §1.10, emparelhamento e lockfile.
package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"wa-mcp/internal/alert"

	qrcode "github.com/skip2/go-qrcode"

	"wa-mcp/internal/ingest/raw"
	"wa-mcp/internal/killswitch"
	"wa-mcp/internal/state"
	"wa-mcp/internal/wa"
)

type Backoff struct {
	Min, Max    time.Duration
	StableReset time.Duration
	attempt     int
	Rand        func() float64
}

// Next devolve o próximo atraso: min·2^n limitado a max, com jitter ±20 %.
func (b *Backoff) Next() time.Duration {
	d := b.Min << b.attempt
	if d <= 0 || d > b.Max {
		d = b.Max
	} else {
		b.attempt++
	}
	r := rand.Float64
	if b.Rand != nil {
		r = b.Rand
	}
	j := 0.8 + 0.4*r()
	return time.Duration(float64(d) * j)
}
func (b *Backoff) Reset() { b.attempt = 0 }

type Supervisor struct {
	Adapter    wa.Adapter
	DB         *sql.DB
	Raw        *raw.Store
	KS         *killswitch.KS
	State      *state.State
	Log        *slog.Logger
	ControlDir string // /data/control (PAIR_UNTIL, PAIR_PHONE, KILL)
	PairDir    string // /data/pair (qr.png, qr.json, code.txt)
	// Etapa 2: acordar a ingestão depois de gravar bruto; respostas de media retry para o worker de média.
	OnSaved      func()
	OnMediaRetry func(payload []byte)
	OnContact    func() // evento de contacto da agenda em direto (agenda um snapshot completo)

	mu           sync.Mutex
	stop         bool // não reconectar (logged_out / stream_replaced / ban)
	stopReason   string
	banUntil     time.Time
	lastRecovery map[string]time.Time
	connectedAt  time.Time
	reconnectCh  chan struct{}
	backoff      Backoff

	// Watchdog (ver connectLoop). Zero = valor por omissão em init(); SilenceReconnect < 0 desliga o de silêncio.
	KeepAliveMaxFail time.Duration // keepalives sem resposta há mais do que isto → reconexão forçada (omissão 2 min)
	SilenceReconnect time.Duration // ligado mas sem NENHUM evento há mais do que isto → reconexão forçada (omissão 90 min)
	PollEvery        time.Duration // período de verificação do ciclo de ligação (omissão 15 s)
	lastEventAt      time.Time
	kaFailSince      time.Time
	resetReason      string
}

func (s *Supervisor) init() {
	s.backoff = Backoff{Min: 2 * time.Second, Max: 5 * time.Minute, StableReset: 10 * time.Minute}
	s.reconnectCh = make(chan struct{}, 1)
	s.lastRecovery = map[string]time.Time{}
	if s.KeepAliveMaxFail == 0 {
		s.KeepAliveMaxFail = 2 * time.Minute
	}
	if s.SilenceReconnect == 0 {
		s.SilenceReconnect = 90 * time.Minute
	}
	if s.PollEvery == 0 {
		s.PollEvery = 15 * time.Second
	}
}

// requestReset pede ao ciclo de ligação que deite abaixo a ligação atual e volte a ligar (com backoff).
func (s *Supervisor) requestReset(reason string) {
	s.mu.Lock()
	if s.resetReason == "" {
		s.resetReason = reason
	}
	s.mu.Unlock()
	s.kick()
}

// watchdogReason devolve (e consome) o motivo para forçar uma reconexão, ou "".
func (s *Supervisor) watchdogReason() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.resetReason; r != "" {
		s.resetReason = ""
		return r
	}
	if s.SilenceReconnect > 0 {
		last := s.lastEventAt
		if s.connectedAt.After(last) {
			last = s.connectedAt
		}
		if !last.IsZero() && time.Since(last) > s.SilenceReconnect {
			return "silent_" + s.SilenceReconnect.String()
		}
	}
	return ""
}

// forceReconnect deita abaixo uma ligação que parece viva mas não está (socket meio-aberto): o whatsmeow está com
// EnableAutoReconnect=false (backoff é nosso), logo nada mais a reiniciava e o estado ficava "online" para sempre.
func (s *Supervisor) forceReconnect(ctx context.Context, reason string) {
	s.Log.Warn("watchdog: a forçar reconexão", "reason", reason)
	s.logConn(ctx, "watchdog_reconnect", reason)
	s.alert("AVISO", "connection_watchdog", "ligação reiniciada pelo watchdog ("+reason+"); se se repetir, ver rede/Docker do anfitrião")
	s.Adapter.Disconnect() // desligar «esperado»: o whatsmeow não emite Disconnected
	s.State.Disconnected("offline", "watchdog: "+reason)
	s.mu.Lock()
	s.kaFailSince = time.Time{}
	s.lastEventAt = time.Now()
	s.mu.Unlock()
}

func (s *Supervisor) logConn(ctx context.Context, event, detail string) {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO connection_log(ts,event,detail) VALUES(?,?,?)`, time.Now().UnixMilli(), event, nullable(detail))
	if err != nil {
		s.Log.Error("connection_log", "err", err)
	}
}

func (s *Supervisor) alert(level, code, msg string, attrs ...any) {
	alert.Raise(level, code, msg, attrs...)
}

func (s *Supervisor) halt(reason string) {
	s.mu.Lock()
	s.stop, s.stopReason = true, reason
	s.mu.Unlock()
}

// Handle trata um evento canónico. É chamado de forma síncrona pelo adapter.
// IMPORTANTE: o conteúdo das mensagens NÃO é inspecionado aqui; nenhuma mensagem recebida
// (nem do próprio número, nem do self-chat) dispara qualquer ação — só é gravada.
func (s *Supervisor) Handle(ctx context.Context, ev wa.Event) error {
	s.mu.Lock()
	s.lastEventAt = time.Now()
	s.mu.Unlock()
	if ev.Kind != wa.EvMessage && ev.Kind != wa.EvReceipt && ev.Kind != wa.EvUndecryptable { // nunca o conteúdo
		s.Log.Info("wa event", "kind", ev.Kind, "subtype", ev.Subtype, "detail", ev.Detail)
	}
	switch ev.Kind {
	case wa.EvMessage, wa.EvUndecryptable, wa.EvReceipt, wa.EvOther:
		_, err := s.Raw.SaveEvent(ctx, ev)
		if err != nil {
			s.Log.Error("raw_events", "kind", ev.Kind, "err", err)
			return err
		}
		if ev.Kind == wa.EvOther && ev.Subtype == "*events.MediaRetry" && s.OnMediaRetry != nil {
			s.OnMediaRetry(ev.Payload)
		}
		if ev.Kind == wa.EvOther && ev.Subtype == "*events.Contact" && s.OnContact != nil {
			s.OnContact()
		}
		if s.OnSaved != nil {
			s.OnSaved()
		}
		return nil
	case wa.EvHistorySync:
		s.State.Update(func(x *state.Snapshot) { x.HistoryState = "running" })
		ins, err := s.Raw.SaveHistory(ctx, ev)
		if err != nil {
			s.Log.Error("history blob", "err", err)
			return err
		}
		s.State.Update(func(x *state.Snapshot) {
			x.LastBatchTS = time.Now().UnixMilli()
			if ins {
				x.HistoryBatches++
				x.HistoryMsgs += int64(ev.HistoryMsgs)
			}
			if ev.HistoryProgress >= 100 {
				x.HistoryState = "done"
			}
		})
		if s.OnSaved != nil {
			s.OnSaved()
		}
		s.Log.Info("history sync", "type", ev.HistoryType, "chunk", ev.HistoryChunk, "progress", ev.HistoryProgress, "convs", ev.HistoryConvs, "msgs", ev.HistoryMsgs, "new", ins)
		return nil
	case wa.EvConnected:
		s.mu.Lock()
		s.connectedAt = time.Now()
		s.mu.Unlock()
		s.State.Connected(s.Adapter.OwnJID())
		for _, c := range []string{"session_ended", "stream_replaced", "temporary_ban", "client_outdated"} {
			alert.Resolve(c)
		}
		s.logConn(ctx, "connected", "")
		s.setSync(ctx, "last_connected_ts", strconv.FormatInt(time.Now().UnixMilli(), 10))
	case wa.EvDisconnected:
		s.logConn(ctx, string(ev.Kind), ev.Detail)
		s.State.Disconnected("offline", "disconnected")
		s.kick()
	case wa.EvKeepAliveTimeout:
		s.logConn(ctx, string(ev.Kind), ev.Detail)
		since := ev.LastSuccess
		if since.IsZero() {
			since = time.Now()
		}
		s.mu.Lock()
		if s.kaFailSince.IsZero() {
			s.kaFailSince = since
		}
		failing := time.Since(s.kaFailSince)
		s.mu.Unlock()
		if failing > s.KeepAliveMaxFail {
			s.requestReset("keepalive_failed_" + failing.Round(time.Second).String())
		}
	case wa.EvKeepAliveRestored:
		s.mu.Lock()
		s.kaFailSince = time.Time{}
		s.mu.Unlock()
		s.logConn(ctx, "keepalive_restored", "")
	case wa.EvOfflineSyncDone:
		s.logConn(ctx, "offline_sync_completed", ev.Detail)
	case wa.EvPairSuccess:
		s.logConn(ctx, "pair_success", ev.Detail)
		s.setSync(ctx, "paired_ts", strconv.FormatInt(time.Now().UnixMilli(), 10))
	case wa.EvLoggedOut:
		s.halt("logged_out")
		s.State.Disconnected("logged_out", ev.Detail)
		s.logConn(ctx, "logged_out", ev.Detail)
		_, _ = s.KS.Engage(ctx, "halt", "WhatsApp: sessão terminada (logged out)", "auto:logged_out")
		s.alert("CRÍTICO", "session_ended", "sessão terminada pelo WhatsApp; é preciso novo emparelhamento", "detail", ev.Detail)
	case wa.EvStreamReplaced:
		s.halt("stream_replaced")
		s.State.Disconnected("stream_replaced", "outra instância com a mesma sessão")
		s.logConn(ctx, "stream_replaced", "")
		s.alert("CRÍTICO", "stream_replaced", "outra instância ligou-se com a mesma sessão; esta instância parou (nunca duas instâncias)")
	case wa.EvTemporaryBan:
		s.mu.Lock()
		s.stop, s.stopReason = true, "temp_ban"
		if ev.BanExpire > 0 {
			s.banUntil = time.Now().Add(ev.BanExpire)
		}
		s.mu.Unlock()
		s.State.Disconnected("banned", ev.Detail)
		s.logConn(ctx, "temp_ban", ev.Detail)
		_, _ = s.KS.Engage(ctx, "halt", "WhatsApp: banimento temporário", "auto:temp_ban")
		s.alert("CRÍTICO", "temporary_ban", "banimento temporário", "detail", ev.Detail)
	case wa.EvConnectFailure:
		s.logConn(ctx, "connect_failure", ev.Detail)
		if ev.IsLogout {
			return s.Handle(ctx, wa.Event{Kind: wa.EvLoggedOut, Detail: ev.Detail})
		}
		s.kick()
	case wa.EvClientOutdated:
		s.State.Disconnected("client_outdated", "405 client outdated")
		s.logConn(ctx, "client_outdated", "")
		_, _ = s.KS.Engage(ctx, "read_only", "WhatsApp: cliente desatualizado (atualizar whatsmeow)", "auto:client_outdated")
		s.alert("ALTO", "client_outdated", "WhatsApp recusa a versão do cliente: atualizar whatsmeow (runbook)")
		s.kick() // continua a tentar com backoff máximo; não é ciclo apertado
	case wa.EvAppStateError:
		s.logConn(ctx, "app_state_sync_error", ev.AppStateName)
		s.mu.Lock()
		last := s.lastRecovery[ev.AppStateName]
		ok := time.Since(last) > time.Hour
		if ok {
			s.lastRecovery[ev.AppStateName] = time.Now()
		}
		s.mu.Unlock()
		if ok && ev.AppStateName != "" {
			if err := s.Adapter.RequestAppStateRecovery(ctx, ev.AppStateName); err != nil {
				s.Log.Warn("app state recovery", "err", err)
			}
		}
	}
	return nil
}

// Kick acorda o ciclo de ligação (ex.: kill switch 'halt' acabado de ativar → desliga já).
func (s *Supervisor) Kick() {
	if s.reconnectCh != nil {
		s.kick()
	}
}

func (s *Supervisor) kick() {
	select {
	case s.reconnectCh <- struct{}{}:
	default:
	}
}

func (s *Supervisor) setSync(ctx context.Context, k, v string) {
	_, _ = s.DB.ExecContext(ctx, `INSERT INTO sync_state(key,value,updated_ts) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_ts=excluded.updated_ts`, k, v, time.Now().UnixMilli())
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// Run: emparelha se necessário (só com janela aberta) e mantém a ligação.
func (s *Supervisor) Run(ctx context.Context) error {
	s.init()
	s.Adapter.SetHandler(s.Handle)
	for !s.Adapter.IsPaired() {
		s.State.SetState("pairing_required")
		until := s.pairingWindow()
		if until.IsZero() {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(2 * time.Second):
			}
			continue
		}
		if err := s.pair(ctx, until); err != nil && !errors.Is(err, context.Canceled) {
			s.Log.Warn("emparelhamento", "err", err)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(5 * time.Second):
			}
		}
	}
	s.clearPairArtifacts()
	return s.connectLoop(ctx)
}

func (s *Supervisor) connectLoop(ctx context.Context) error {
	attemptNow := true
	for {
		// kill switch 'halt' (ferramenta, CLI ou automático): zero tráfego até `wa-mcp killswitch off`
		if s.KS != nil {
			if ks, err := s.KS.Get(ctx); err == nil && ks.State == "halt" {
				if s.Adapter.IsConnected() {
					s.Log.Warn("kill switch halt: a desligar do WhatsApp")
					s.logConn(ctx, "halt", ks.SetBy)
					s.Adapter.Disconnect()
				}
				switch s.State.Get().State { // não esconder o motivo (logged_out, banned...) com um "offline" genérico
				case "logged_out", "banned", "stream_replaced", "client_outdated":
				default:
					s.State.SetState("offline")
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-s.reconnectCh:
				case <-time.After(5 * time.Second):
				}
				attemptNow = true
				continue
			}
		}
		s.mu.Lock()
		stop, banUntil := s.stop, s.banUntil
		connectedAt := s.connectedAt
		s.mu.Unlock()
		if stop {
			if !banUntil.IsZero() && time.Now().After(banUntil) {
				s.mu.Lock()
				s.stop, s.banUntil = false, time.Time{}
				s.mu.Unlock()
				attemptNow = true
			} else {
				select {
				case <-ctx.Done():
					s.Adapter.Disconnect()
					return ctx.Err()
				case <-time.After(10 * time.Second):
				}
				continue
			}
		}
		if s.Adapter.IsConnected() {
			if !connectedAt.IsZero() && time.Since(connectedAt) > s.backoff.StableReset {
				s.backoff.Reset()
				alert.Resolve("connection_watchdog")
			}
			if reason := s.watchdogReason(); reason != "" {
				s.forceReconnect(ctx, reason)
				attemptNow = false
				continue
			}
			select {
			case <-ctx.Done():
				s.Adapter.Disconnect()
				return ctx.Err()
			case <-s.reconnectCh:
				attemptNow = false
			case <-time.After(s.PollEvery):
			}
			continue
		}
		delay := time.Duration(0)
		if !attemptNow {
			delay = s.backoff.Next()
		}
		attemptNow = false
		s.State.SetState("connecting")
		s.logConn(ctx, "reconnect_scheduled", delay.Round(time.Millisecond).String())
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		err := s.Adapter.Connect(cctx)
		cancel()
		if err != nil && !strings.Contains(err.Error(), "already connected") {
			s.Log.Warn("connect error", "err", err)
			s.logConn(ctx, "connect_error", err.Error())
			s.State.Disconnected("offline", "connect error")
		}
	}
}

// ---------- Emparelhamento ----------

// pairingWindow lê <control>/PAIR_UNTIL (unix s) escrito por `wa-mcp pairing-window`.
func (s *Supervisor) pairingWindow() time.Time {
	b, err := os.ReadFile(filepath.Join(s.ControlDir, "PAIR_UNTIL"))
	if err != nil {
		return time.Time{}
	}
	u, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil || time.Now().Unix() >= u {
		return time.Time{}
	}
	return time.Unix(u, 0)
}

type qrMeta struct {
	GeneratedAt string `json:"generated_at"`
	ExpiresAt   string `json:"expires_at"`
	ValidForS   int    `json:"valid_for_s"`
	WindowUntil string `json:"pairing_window_until"`
	Note        string `json:"note"`
}

func writeAtomic(path string, b []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (s *Supervisor) clearPairArtifacts() {
	for _, f := range []string{"qr.png", "qr.json", "code.txt"} {
		_ = os.Remove(filepath.Join(s.PairDir, f))
	}
	_ = os.Remove(filepath.Join(s.ControlDir, "PAIR_UNTIL"))
	s.State.Update(func(x *state.Snapshot) { x.PairingOpen = false; x.QRExpiresAt = 0 })
}

// pair: mantém QR válido (renova a cada rotação) enquanto a janela estiver aberta.
func (s *Supervisor) pair(ctx context.Context, until time.Time) error {
	_ = os.MkdirAll(s.PairDir, 0o750)
	pctx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	ch, err := s.Adapter.StartPairing(pctx)
	if err != nil {
		return err
	}
	s.State.Update(func(x *state.Snapshot) { x.PairingOpen = true })
	s.logConn(ctx, "pairing_started", "")
	phoneDone := false
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-pctx.Done():
			s.Adapter.Disconnect()
			s.clearPairArtifacts()
			s.logConn(ctx, "pairing_window_closed", "")
			return pctx.Err()
		case <-tick.C:
			if !phoneDone {
				if b, err := os.ReadFile(filepath.Join(s.ControlDir, "PAIR_PHONE")); err == nil {
					phoneDone = true
					_ = os.Remove(filepath.Join(s.ControlDir, "PAIR_PHONE"))
					code, err := s.Adapter.PairPhone(pctx, strings.TrimSpace(string(b)))
					if err != nil {
						s.Log.Warn("pair phone", "err", err)
					} else {
						_ = writeAtomic(filepath.Join(s.PairDir, "code.txt"), []byte(code+"\n"), 0o640)
						s.logConn(ctx, "pairing_code_issued", "")
					}
				}
			}
			if s.pairingWindow().IsZero() {
				cancel()
			}
		case it, ok := <-ch:
			if !ok {
				if s.Adapter.IsPaired() {
					return nil
				}
				return errors.New("canal de QR fechado")
			}
			switch it.Event {
			case "code":
				png, err := qrcode.Encode(it.Code, qrcode.Medium, 512)
				if err != nil {
					return err
				}
				now := time.Now()
				exp := now.Add(it.Timeout)
				if err := writeAtomic(filepath.Join(s.PairDir, "qr.png"), png, 0o640); err != nil {
					return err
				}
				m, _ := json.MarshalIndent(qrMeta{GeneratedAt: now.Format(time.RFC3339), ExpiresAt: exp.Format(time.RFC3339),
					ValidForS: int(it.Timeout.Seconds()), WindowUntil: until.Format(time.RFC3339),
					Note: "O QR roda automaticamente; use sempre o qr.png mais recente. Abrir no telemóvel: WhatsApp > Dispositivos conectados > Conectar dispositivo."}, "", "  ")
				_ = writeAtomic(filepath.Join(s.PairDir, "qr.json"), m, 0o640)
				s.State.Update(func(x *state.Snapshot) { x.QRExpiresAt = exp.UnixMilli() })
			case "success":
				s.logConn(ctx, "paired", s.Adapter.OwnJID())
				s.clearPairArtifacts()
				return nil
			case "timeout":
				// Esgotaram os códigos desta ligação: reabre se a janela continuar aberta.
				s.Adapter.Disconnect()
				if !s.pairingWindow().IsZero() {
					s.logConn(ctx, "pairing_qr_cycle", "renovar")
					return fmt.Errorf("ciclo de QR terminou; a renovar")
				}
				s.clearPairArtifacts()
				return nil
			default:
				s.logConn(ctx, "pairing_event", it.Event)
				if it.Event != "" && it.Event != "code" {
					s.Adapter.Disconnect()
					return fmt.Errorf("evento de emparelhamento: %s", it.Event)
				}
			}
		}
	}
}

// ---------- Lockfile (nunca duas instâncias no mesmo volume) ----------

type Lock struct{ f *os.File }

func AcquireLock(path string) (*Lock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("outra instância já está a correr (lock %s)", path)
	}
	_ = f.Truncate(0)
	_, _ = f.WriteString(strconv.Itoa(os.Getpid()))
	return &Lock{f: f}, nil
}

func (l *Lock) Release() { _ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN); l.f.Close() }
