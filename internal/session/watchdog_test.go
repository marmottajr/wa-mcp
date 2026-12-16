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

// Half-open socket: whatsmeow (EnableAutoReconnect=false) only signals with KeepAliveTimeout and never restarts
// the connection. After keepalives have been failing for longer than KeepAliveMaxFail the supervisor must reconnect on its own.
func TestKeepAliveFailureForcesReconnect(t *testing.T) {
	s, fa, db := newSup(t)
	s.KeepAliveMaxFail = time.Minute
	startLoop(t, s)
	waitFor(t, "initial connection", time.Second, func() bool { return fa.IsConnected() })
	c0 := fa.countAction("connect")

	// short failure (20 s): still within tolerance → leave it alone
	_ = s.Handle(context.Background(), wa.Event{Kind: wa.EvKeepAliveTimeout, Detail: "errors=1", LastSuccess: time.Now().Add(-20 * time.Second)})
	time.Sleep(80 * time.Millisecond)
	if fa.countAction("disconnect") != 0 || fa.countAction("connect") != c0 {
		t.Fatalf("reconnected too early: %v", fa.actions)
	}
	// recovered: the failure counter resets
	_ = s.Handle(context.Background(), wa.Event{Kind: wa.EvKeepAliveRestored})

	// long failure (5 min without response) → watchdog
	_ = s.Handle(context.Background(), wa.Event{Kind: wa.EvKeepAliveTimeout, Detail: "errors=9", LastSuccess: time.Now().Add(-5 * time.Minute)})
	waitFor(t, "forced reconnection", time.Second, func() bool { return fa.countAction("connect") > c0 })
	if fa.countAction("disconnect") < 1 {
		t.Fatal("did not tear down the half-open connection")
	}
	if n := count(t, db, `SELECT count(*) FROM connection_log WHERE event='watchdog_reconnect' AND detail LIKE 'keepalive_failed%'`); n != 1 {
		t.Fatalf("connection_log watchdog_reconnect=%d", n)
	}
	if !fa.IsConnected() {
		t.Fatal("should be connected again")
	}
}

// Keepalive failures that accumulate over several events (each with an old LastSuccess) also trigger it.
func TestKeepAliveFailureAccumulates(t *testing.T) {
	s, fa, _ := newSup(t)
	s.KeepAliveMaxFail = 50 * time.Millisecond
	startLoop(t, s)
	waitFor(t, "initial connection", time.Second, func() bool { return fa.IsConnected() })
	c0 := fa.countAction("connect")
	// zero LastSuccess (old version of the event): count from the 1st failure
	_ = s.Handle(context.Background(), wa.Event{Kind: wa.EvKeepAliveTimeout, Detail: "errors=1"})
	time.Sleep(120 * time.Millisecond)
	_ = s.Handle(context.Background(), wa.Event{Kind: wa.EvKeepAliveTimeout, Detail: "errors=2"})
	waitFor(t, "reconnection", time.Second, func() bool { return fa.countAction("connect") > c0 })
}

// Connected but with no event for too long → reconnect; with events arriving → not.
func TestSilenceWatchdog(t *testing.T) {
	s, fa, db := newSup(t)
	s.SilenceReconnect = 150 * time.Millisecond
	startLoop(t, s)
	waitFor(t, "initial connection", time.Second, func() bool { return fa.IsConnected() })
	c0 := fa.countAction("connect")
	// regular events (receipts) keep the connection
	for i := 0; i < 10; i++ {
		_ = s.Handle(context.Background(), wa.Event{Kind: wa.EvReceipt, ChatJID: "1555930000000@s.whatsapp.net", EventTS: time.Now(),
			Payload: []byte(`{"t":1}`), PayloadFormat: "test/json"})
		time.Sleep(40 * time.Millisecond)
	}
	if fa.countAction("connect") != c0 || fa.countAction("disconnect") != 0 {
		t.Fatalf("silence watchdog fired while events were arriving: %v", fa.actions)
	}
	// now silence
	waitFor(t, "reconnection due to silence", 2*time.Second, func() bool { return fa.countAction("connect") > c0 })
	if n := count(t, db, `SELECT count(*) FROM connection_log WHERE event='watchdog_reconnect' AND detail LIKE 'silent_%'`); n < 1 {
		t.Fatal("no watchdog_reconnect silent record")
	}
}

func TestSilenceWatchdogCanBeDisabled(t *testing.T) {
	s, fa, _ := newSup(t)
	s.SilenceReconnect = -1
	startLoop(t, s)
	waitFor(t, "initial connection", time.Second, func() bool { return fa.IsConnected() })
	time.Sleep(200 * time.Millisecond)
	if fa.countAction("disconnect") != 0 {
		t.Fatal("silence watchdog should be disabled")
	}
	if r := s.watchdogReason(); r != "" {
		t.Fatalf("unexpected reason %q", r)
	}
}

// Recoverable drops: Disconnected and ConnectFailure (not logout) reconnect on their own and the state returns to online.
func TestRecoverableDropsReconnect(t *testing.T) {
	for _, ev := range []wa.Event{
		{Kind: wa.EvDisconnected},
		{Kind: wa.EvConnectFailure, Detail: "503 service unavailable"},
	} {
		s, fa, db := newSup(t)
		startLoop(t, s)
		waitFor(t, "initial connection", time.Second, func() bool { return fa.IsConnected() })
		c0 := fa.countAction("connect")
		fa.setConn(false) // whatsmeow closes the socket before signalling
		_ = s.Handle(context.Background(), ev)
		waitFor(t, string(ev.Kind)+": reconnection", time.Second, func() bool { return fa.countAction("connect") > c0 })
		if n := count(t, db, `SELECT count(*) FROM connection_log WHERE event='`+string(ev.Kind)+`'`); n != 1 {
			t.Fatalf("%s recorded %d times", ev.Kind, n)
		}
	}
}

// Unrecoverable: LoggedOut → alert, halt, state logged_out, and NO attempt to connect (no loop).
func TestLoggedOutDoesNotReconnect(t *testing.T) {
	s, fa, db := newSup(t)
	startLoop(t, s)
	waitFor(t, "initial connection", time.Second, func() bool { return fa.IsConnected() })
	fa.setConn(false)
	_ = s.Handle(context.Background(), wa.Event{Kind: wa.EvLoggedOut, Detail: "logged out"})
	c0 := fa.countAction("connect")
	time.Sleep(300 * time.Millisecond)
	if fa.countAction("connect") != c0 {
		t.Fatalf("tried to reconnect after logged_out: %v", fa.actions)
	}
	if s.State.Get().State != "logged_out" {
		t.Fatalf("state %s", s.State.Get().State)
	}
	if n := count(t, db, `SELECT count(*) FROM kill_switch WHERE state='halt'`); n != 1 {
		t.Fatal("kill switch halt not engaged")
	}
}

// Bounded backoff: with connect always failing, the delays never exceed the maximum (+jitter).
func TestBackoffBounded(t *testing.T) {
	b := Backoff{Min: 2 * time.Second, Max: 5 * time.Minute, Rand: func() float64 { return 1 }}
	for i := 0; i < 30; i++ {
		if d := b.Next(); d > 6*time.Minute {
			t.Fatalf("backoff %v above the limit", d)
		}
	}
	if s := strings.TrimSpace(""); s != "" {
		t.Fatal()
	}
}
