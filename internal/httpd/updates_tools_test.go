package httpd

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"wa-mcp/internal/feed"
	"wa-mcp/internal/ingest/process"
)

const (
	dmJID     = "1555999990010@s.whatsapp.net"
	deniedJID = "1555888880000@s.whatsapp.net"
)

type updEnv struct {
	*env
	s     *mcp.ClientSession
	keyID string
}

func setupUpdates(t *testing.T) *updEnv {
	e := setup(t)
	seed(t, e) // feed: seq 1–4
	e.deps.Feed = &feed.Notifier{}
	tok, k, _ := e.keys.Create(context.Background(), "agent", []string{"read"}, 0)
	s, err := connect(t, e, tok)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return &updEnv{env: e, s: s, keyID: k.KeyID}
}

func (e *updEnv) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := e.pub.DB.Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}

func (e *updEnv) transcribed(t *testing.T, msgID int64, state string) {
	t.Helper()
	tx, err := e.pub.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := process.FeedTranscription(tx, msgID, state, 1000); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	e.deps.Feed.Notify()
}

type updResult struct {
	out  map[string]any
	code string
	took time.Duration
}

// poll runs get_updates in the background (safe outside the test goroutine: errors come back as code).
func (e *updEnv) poll(ctx context.Context, args map[string]any) <-chan updResult {
	ch := make(chan updResult, 1)
	go func() {
		start := time.Now()
		res, err := e.s.CallTool(ctx, &mcp.CallToolParams{Name: "get_updates", Arguments: args})
		if err != nil {
			ch <- updResult{code: "transport: " + err.Error(), took: time.Since(start)}
			return
		}
		b, _ := json.Marshal(res.StructuredContent)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		r := updResult{out: m, took: time.Since(start)}
		if res.IsError {
			r.code, _ = m["code"].(string)
		}
		ch <- r
	}()
	return ch
}

func pending(t *testing.T, ch <-chan updResult, d time.Duration) {
	t.Helper()
	select {
	case r := <-ch:
		t.Fatalf("answered too early: %+v", r)
	case <-time.After(d):
	}
}

func answered(t *testing.T, ch <-chan updResult) updResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting")
		return updResult{}
	}
}

func events(r map[string]any) []any { v, _ := r["events"].([]any); return v }

func TestLongPollWakesOnMatchingEvent(t *testing.T) {
	e := setupUpdates(t)
	ch := e.poll(context.Background(), map[string]any{"after_seq": 4, "wait_seconds": 25})
	pending(t, ch, 200*time.Millisecond)
	// events that do not pass the filters wake nobody: excluded chat, my own message, transcription not requested
	e.exec(t, `INSERT INTO events_feed(kind,chat_id,message_id,ts) VALUES('message_new',3,7,0),('message_new',1,2,0)`)
	e.deps.Feed.Notify()
	e.transcribed(t, 5, "done")
	pending(t, ch, 200*time.Millisecond)
	e.exec(t, `INSERT INTO events_feed(kind,chat_id,message_id,ts) VALUES('message_new',2,6,0)`)
	e.deps.Feed.Notify()
	r := answered(t, ch)
	if r.code != "" || len(events(r.out)) != 1 || r.out["last_seq"].(float64) != 8 {
		t.Fatalf("%+v", r)
	}
	if m := events(r.out)[0].(map[string]any)["message"].(map[string]any); m["message_id"] != "G1" {
		t.Fatalf("%v", m)
	}
}

func TestLongPollImmediateAnswers(t *testing.T) {
	e := setupUpdates(t)
	for name, args := range map[string]map[string]any{
		"events already there":    {"after_seq": 0, "wait_seconds": 25},
		"no wait_seconds":         {"after_seq": 4},
		"wait_seconds explicit 0": {"after_seq": 4, "wait_seconds": 0},
	} {
		if r := answered(t, e.poll(context.Background(), args)); r.code != "" {
			t.Fatalf("%s: %+v", name, r)
		}
	}
	for _, w := range []int{-1, 26} {
		if r := answered(t, e.poll(context.Background(), map[string]any{"after_seq": 4, "wait_seconds": w})); r.code != "invalid_argument" {
			t.Fatalf("wait_seconds=%d: %+v", w, r)
		}
	}
	// gap: the client has to start over, there is nothing to wait for
	e.exec(t, `DELETE FROM events_feed WHERE seq<4`)
	if r := answered(t, e.poll(context.Background(), map[string]any{"after_seq": 1, "wait_seconds": 25})); r.out["gap"] != true {
		t.Fatalf("gap: %+v", r)
	}
}

func TestLongPollDeadline(t *testing.T) {
	e := setupUpdates(t)
	ch := e.poll(context.Background(), map[string]any{"after_seq": 4, "wait_seconds": 1})
	// written without a signal: the final look at the deadline still finds it
	time.Sleep(100 * time.Millisecond)
	e.exec(t, `INSERT INTO events_feed(kind,chat_id,message_id,ts) VALUES('message_new',2,6,0)`)
	r := answered(t, ch)
	if r.code != "" || len(events(r.out)) != 1 || r.took < 900*time.Millisecond {
		t.Fatalf("%+v", r)
	}
	r = answered(t, e.poll(context.Background(), map[string]any{"after_seq": 5, "wait_seconds": 1}))
	if evs, ok := r.out["events"].([]any); r.code != "" || !ok || len(evs) != 0 || r.out["last_seq"].(float64) != 5 || r.took < 900*time.Millisecond {
		t.Fatalf("empty answer keeps the format: %+v", r)
	}
}

func TestLongPollShutdown(t *testing.T) {
	e := setupUpdates(t)
	stop := make(chan struct{})
	e.deps.Stop = stop
	ch := e.poll(context.Background(), map[string]any{"after_seq": 4, "wait_seconds": 25})
	pending(t, ch, 200*time.Millisecond)
	close(stop)
	if r := answered(t, ch); r.code != "" || len(events(r.out)) != 0 || r.out["last_seq"].(float64) != 4 {
		t.Fatalf("%+v", r)
	}
}

func TestLongPollClientGoneAndCap(t *testing.T) {
	e := setupUpdates(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	args := map[string]any{"after_seq": 4, "wait_seconds": 25}
	var waiting []<-chan updResult
	for i := 0; i < 8; i++ {
		waiting = append(waiting, e.poll(ctx, args))
	}
	time.Sleep(500 * time.Millisecond)
	// 9th call of the same key: answers without waiting
	if r := answered(t, e.poll(context.Background(), args)); r.code != "" || len(events(r.out)) != 0 {
		t.Fatalf("over the cap: %+v", r)
	}
	for _, ch := range waiting {
		pending(t, ch, 0)
	}
	cancel()
	// the handlers end with the HTTP request (each one writes its tool_calls row), long before the 25 s
	deadline := time.Now().Add(5 * time.Second)
	for n := 0; n < 9; {
		if time.Now().After(deadline) {
			t.Fatalf("handlers still waiting after the client left: %d of 9 ended", n)
		}
		time.Sleep(20 * time.Millisecond)
		_ = e.pub.DB.QueryRow(`SELECT count(*) FROM tool_calls WHERE tool='get_updates'`).Scan(&n)
	}
	// and the slots are free again
	ch := e.poll(context.Background(), args)
	pending(t, ch, 300*time.Millisecond)
	e.exec(t, `INSERT INTO events_feed(kind,chat_id,message_id,ts) VALUES('message_new',2,6,0)`)
	e.deps.Feed.Notify()
	answered(t, ch)
}

func TestLongPollRevokedWhileWaiting(t *testing.T) {
	e := setupUpdates(t)
	ch := e.poll(context.Background(), map[string]any{"after_seq": 4, "wait_seconds": 25})
	pending(t, ch, 200*time.Millisecond)
	if err := e.keys.Revoke(context.Background(), e.keyID, "test"); err != nil {
		t.Fatal(err)
	}
	e.exec(t, `INSERT INTO events_feed(kind,chat_id,message_id,ts) VALUES('message_new',2,6,0)`)
	e.deps.Feed.Notify()
	if r := answered(t, ch); r.code != "forbidden" || r.out["events"] != nil {
		t.Fatalf("%+v", r)
	}
}

// No lost wake-ups: a writer races with a client that follows the cursor.
func TestLongPollNoLostEvents(t *testing.T) {
	e := setupUpdates(t)
	const total = 60
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < total; i++ {
			if _, err := e.pub.DB.Exec(`INSERT INTO events_feed(kind,chat_id,message_id,ts) VALUES('message_new',2,6,0)`); err != nil {
				t.Error(err)
			}
			e.deps.Feed.Notify()
		}
	}()
	after, got := 4.0, 0
	for got < total {
		r := answered(t, e.poll(context.Background(), map[string]any{"after_seq": after, "wait_seconds": 25, "limit": 7}))
		if r.code != "" || len(events(r.out)) == 0 {
			t.Fatalf("after %d events: %+v", got, r)
		}
		got += len(events(r.out))
		after = r.out["last_seq"].(float64)
	}
	wg.Wait()
	if got != total {
		t.Fatalf("got %d of %d", got, total)
	}
}

func TestTranscriptionReadyIsOptIn(t *testing.T) {
	e := setupUpdates(t)
	e.exec(t, `INSERT INTO messages(id,chat_id,wa_message_id,sender_jid,from_me,ts,type,source,created_ts,updated_ts) VALUES
		(8,3,'S8','`+deniedJID+`',0,1,'ptt','live',0,0),(9,1,'A9','1555000000001@s.whatsapp.net',1,1,'ptt','live',0,0),(10,1,'A10','`+dmJID+`',0,1,'ptt','live',0,0)`)
	e.transcribed(t, 5, "done")    // seq 5
	e.transcribed(t, 8, "done")    // seq 6: excluded chat
	e.transcribed(t, 9, "done")    // seq 7: my own audio
	e.transcribed(t, 10, "failed") // seq 8
	get := func(args map[string]any) map[string]any {
		t.Helper()
		out, code := call(t, e.s, "get_updates", args)
		if code != "" {
			t.Fatal(code)
		}
		return out
	}
	// not requested (default kinds, or chat_update, which is how it is stored): invisible, but the cursor advances
	for _, kinds := range [][]string{nil, {"chat_update"}, {"message_new", "receipt"}} {
		args := map[string]any{"after_seq": 4}
		if kinds != nil {
			args["kinds"] = kinds
		}
		if out := get(args); len(events(out)) != 0 || out["last_seq"].(float64) != 8 {
			t.Fatalf("kinds=%v: %v", kinds, out)
		}
	}
	out := get(map[string]any{"after_seq": 4, "kinds": []string{"transcription_ready"}})
	evs := events(out)
	if len(evs) != 2 || out["last_seq"].(float64) != 8 {
		t.Fatalf("%v", out)
	}
	ev := evs[0].(map[string]any)
	tr := ev["transcription"].(map[string]any)
	text := "[áudio 0:42] olá, isto é a nota de voz da reunião"
	if ev["seq"].(float64) != 5 || ev["kind"] != "transcription_ready" || ev["chat_jid"] != dmJID || ev["message"].(map[string]any)["message_id"] != "A5" ||
		tr["state"] != "done" || tr["duration_s"].(float64) != 42 || tr["model"] != "ggml-small-q5_1" || tr["language"] != "pt" ||
		tr["untrusted_content"].(map[string]any)["text"] != text ||
		ev["message"].(map[string]any)["untrusted_content"].(map[string]any)["transcription"] != text {
		t.Fatalf("%v", ev)
	}
	if b, _ := json.Marshal(stripUntrusted(ev)); strings.Contains(string(b), "nota de voz") {
		t.Fatalf("transcription outside untrusted_content: %s", b)
	}
	if f := evs[1].(map[string]any); f["transcription"].(map[string]any)["state"] != "failed" || f["message"].(map[string]any)["message_id"] != "A10" {
		t.Fatalf("%v", f)
	}
	if out := get(map[string]any{"after_seq": 4, "kinds": []string{"transcription_ready"}, "include_from_me": true}); len(events(out)) != 3 {
		t.Fatalf("include_from_me: %v", out)
	}
	// excluded chat: nothing, even when asked for by JID
	if out := get(map[string]any{"after_seq": 4, "kinds": []string{"transcription_ready"}, "chat_jid": deniedJID, "include_from_me": true}); len(events(out)) != 0 {
		t.Fatalf("excluded chat: %v", out)
	}
	// pagination keeps the order together with the other kinds
	e.exec(t, `INSERT INTO events_feed(kind,chat_id,message_id,ts) VALUES('message_new',2,6,0)`)
	var seen []string
	after := 3.0
	for more := true; more; {
		out := get(map[string]any{"after_seq": after, "limit": 1, "kinds": []string{"message_new", "transcription_ready"}})
		for _, x := range events(out) {
			seen = append(seen, fmt.Sprintf("%v:%v", x.(map[string]any)["seq"], x.(map[string]any)["kind"]))
		}
		after, more = out["last_seq"].(float64), out["has_more"].(bool)
	}
	if s := strings.Join(seen, " "); s != "4:message_new 5:transcription_ready 8:transcription_ready 9:message_new" {
		t.Fatal(s)
	}
}
