package session

import (
	"context"
	"strings"
	"testing"
	"time"

	"wa-mcp/internal/wa"
)

func (f *fakeAdapter) countAction(a string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, x := range f.actions {
		if x == a {
			n++
		}
	}
	return n
}

func waitFor(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	t0 := time.Now()
	for time.Since(t0) < d {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timeout: %s", what)
}

func startLoop(t *testing.T, s *Supervisor) context.CancelFunc {
	s.backoff = Backoff{Min: 5 * time.Millisecond, Max: 20 * time.Millisecond, StableReset: time.Hour}
	s.PollEvery = 10 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	go s.connectLoop(ctx)
	t.Cleanup(cancel)
	return cancel
}

// Socket meio-aberto: o whatsmeow (EnableAutoReconnect=false) só avisa com KeepAliveTimeout e nunca reinicia
// a ligação. Depois de keepalives falhados há mais do que KeepAliveMaxFail o supervisor tem de reconectar sozinho.
func TestKeepAliveFailureForcesReconnect(t *testing.T) {
	s, fa, db := newSup(t)
	s.KeepAliveMaxFail = time.Minute
	startLoop(t, s)
	waitFor(t, "ligação inicial", time.Second, func() bool { return fa.IsConnected() })
	c0 := fa.countAction("connect")

	// falha curta (20 s): ainda dentro da tolerância → não mexe
	_ = s.Handle(context.Background(), wa.Event{Kind: wa.EvKeepAliveTimeout, Detail: "errors=1", LastSuccess: time.Now().Add(-20 * time.Second)})
	time.Sleep(80 * time.Millisecond)
	if fa.countAction("disconnect") != 0 || fa.countAction("connect") != c0 {
		t.Fatalf("reconectou cedo demais: %v", fa.actions)
	}
	// recuperou: o contador de falhas zera
	_ = s.Handle(context.Background(), wa.Event{Kind: wa.EvKeepAliveRestored})

	// falha longa (5 min sem resposta) → watchdog
	_ = s.Handle(context.Background(), wa.Event{Kind: wa.EvKeepAliveTimeout, Detail: "errors=9", LastSuccess: time.Now().Add(-5 * time.Minute)})
	waitFor(t, "reconexão forçada", time.Second, func() bool { return fa.countAction("connect") > c0 })
	if fa.countAction("disconnect") < 1 {
		t.Fatal("não deitou abaixo a ligação meio-aberta")
	}
	if n := count(t, db, `SELECT count(*) FROM connection_log WHERE event='watchdog_reconnect' AND detail LIKE 'keepalive_failed%'`); n != 1 {
		t.Fatalf("connection_log watchdog_reconnect=%d", n)
	}
	if !fa.IsConnected() {
		t.Fatal("devia voltar a estar ligado")
	}
}

// Falhas de keepalive que se acumulam ao longo de vários eventos (cada um com LastSuccess antigo) disparam também.
func TestKeepAliveFailureAccumulates(t *testing.T) {
	s, fa, _ := newSup(t)
	s.KeepAliveMaxFail = 50 * time.Millisecond
	startLoop(t, s)
	waitFor(t, "ligação inicial", time.Second, func() bool { return fa.IsConnected() })
	c0 := fa.countAction("connect")
	// LastSuccess zero (versão antiga do evento): conta a partir do 1.º falhanço
	_ = s.Handle(context.Background(), wa.Event{Kind: wa.EvKeepAliveTimeout, Detail: "errors=1"})
	time.Sleep(120 * time.Millisecond)
	_ = s.Handle(context.Background(), wa.Event{Kind: wa.EvKeepAliveTimeout, Detail: "errors=2"})
	waitFor(t, "reconexão", time.Second, func() bool { return fa.countAction("connect") > c0 })
}

// Ligado mas sem nenhum evento há demasiado tempo → reconecta; com eventos a chegar → não.
func TestSilenceWatchdog(t *testing.T) {
	s, fa, db := newSup(t)
	s.SilenceReconnect = 150 * time.Millisecond
	startLoop(t, s)
	waitFor(t, "ligação inicial", time.Second, func() bool { return fa.IsConnected() })
	c0 := fa.countAction("connect")
	// eventos regulares (recibos) mantêm a ligação
	for i := 0; i < 10; i++ {
		_ = s.Handle(context.Background(), wa.Event{Kind: wa.EvReceipt, ChatJID: "1555930000000@s.whatsapp.net", EventTS: time.Now(),
			Payload: []byte(`{"t":1}`), PayloadFormat: "test/json"})
		time.Sleep(40 * time.Millisecond)
	}
	if fa.countAction("connect") != c0 || fa.countAction("disconnect") != 0 {
		t.Fatalf("watchdog de silêncio disparou com eventos a chegar: %v", fa.actions)
	}
	// agora silêncio
	waitFor(t, "reconexão por silêncio", 2*time.Second, func() bool { return fa.countAction("connect") > c0 })
	if n := count(t, db, `SELECT count(*) FROM connection_log WHERE event='watchdog_reconnect' AND detail LIKE 'silent_%'`); n < 1 {
		t.Fatal("sem registo watchdog_reconnect silent")
	}
}

func TestSilenceWatchdogCanBeDisabled(t *testing.T) {
	s, fa, _ := newSup(t)
	s.SilenceReconnect = -1
	startLoop(t, s)
	waitFor(t, "ligação inicial", time.Second, func() bool { return fa.IsConnected() })
	time.Sleep(200 * time.Millisecond)
	if fa.countAction("disconnect") != 0 {
		t.Fatal("watchdog de silêncio devia estar desligado")
	}
	if r := s.watchdogReason(); r != "" {
		t.Fatalf("motivo inesperado %q", r)
	}
}

// Quedas recuperáveis: Disconnected e ConnectFailure (não logout) reconectam sozinhos e o estado volta a online.
func TestRecoverableDropsReconnect(t *testing.T) {
	for _, ev := range []wa.Event{
		{Kind: wa.EvDisconnected},
		{Kind: wa.EvConnectFailure, Detail: "503 service unavailable"},
	} {
		s, fa, db := newSup(t)
		startLoop(t, s)
		waitFor(t, "ligação inicial", time.Second, func() bool { return fa.IsConnected() })
		c0 := fa.countAction("connect")
		fa.setConn(false) // o whatsmeow fecha o socket antes de avisar
		_ = s.Handle(context.Background(), ev)
		waitFor(t, string(ev.Kind)+": reconexão", time.Second, func() bool { return fa.countAction("connect") > c0 })
		if n := count(t, db, `SELECT count(*) FROM connection_log WHERE event='`+string(ev.Kind)+`'`); n != 1 {
			t.Fatalf("%s registado %d vezes", ev.Kind, n)
		}
	}
}

// Irrecuperável: LoggedOut → alerta, halt, estado logged_out, e NENHUMA tentativa de ligar (sem loop).
func TestLoggedOutDoesNotReconnect(t *testing.T) {
	s, fa, db := newSup(t)
	startLoop(t, s)
	waitFor(t, "ligação inicial", time.Second, func() bool { return fa.IsConnected() })
	fa.setConn(false)
	_ = s.Handle(context.Background(), wa.Event{Kind: wa.EvLoggedOut, Detail: "logged out"})
	c0 := fa.countAction("connect")
	time.Sleep(300 * time.Millisecond)
	if fa.countAction("connect") != c0 {
		t.Fatalf("tentou voltar a ligar depois de logged_out: %v", fa.actions)
	}
	if s.State.Get().State != "logged_out" {
		t.Fatalf("estado %s", s.State.Get().State)
	}
	if n := count(t, db, `SELECT count(*) FROM kill_switch WHERE state='halt'`); n != 1 {
		t.Fatal("kill switch halt não ativado")
	}
}

// Backoff limitado: com o connect a falhar sempre, os atrasos nunca passam do máximo (+jitter).
func TestBackoffBounded(t *testing.T) {
	b := Backoff{Min: 2 * time.Second, Max: 5 * time.Minute, Rand: func() float64 { return 1 }}
	for i := 0; i < 30; i++ {
		if d := b.Next(); d > 6*time.Minute {
			t.Fatalf("backoff %v acima do limite", d)
		}
	}
	if s := strings.TrimSpace(""); s != "" {
		t.Fatal()
	}
}
