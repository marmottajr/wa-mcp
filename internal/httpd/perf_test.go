package httpd

import (
	"context"
	"fmt"
	"os"
	"sort"
	"testing"
	"time"
)

// TestListMessagesPerf: list_messages p95 < 100 ms in a chat with 200 thousand messages (Stage 3 criterion).
// Only runs with WA_MCP_PERF=1 (takes ~1 min to generate the data).
func TestListMessagesPerf(t *testing.T) {
	if os.Getenv("WA_MCP_PERF") != "1" {
		t.Skip("set WA_MCP_PERF=1 to run")
	}
	e := setup(t)
	seed(t, e)
	db := e.pub.DB
	tx, _ := db.Begin()
	st, _ := tx.Prepare(`INSERT INTO messages(chat_id,wa_message_id,sender_jid,from_me,ts,type,text,current_text,source,created_ts,updated_ts) VALUES(1,?,?,?,?,'text',?,?,'history_sync',0,0)`)
	for i := 0; i < 200000; i++ {
		txt := fmt.Sprintf("mensagem sintética número %d sobre o assunto %d", i, i%97)
		sender, fm := "1555999990010@s.whatsapp.net", 0
		if i%2 == 0 {
			sender, fm = "1555000000001@s.whatsapp.net", 1
		}
		st.Exec(fmt.Sprintf("P%d", i), sender, fm, int64(1600000000000)+int64(i)*60000, txt, txt)
	}
	tx.Commit()
	ctx := context.Background()
	tok, _, _ := e.keys.Create(ctx, "perf", []string{"read"}, 0)
	s, err := connect(t, e, tok)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var lat []time.Duration
	cursor := ""
	for i := 0; i < 60; i++ {
		args := map[string]any{"chat_jid": "1555999990010@s.whatsapp.net", "limit": 50}
		if i%3 == 1 {
			args["types"] = []string{"text"}
			args["from_me"] = false
		}
		if i%3 == 2 {
			args["since"] = "2021-01-01T00:00:00Z"
			args["order"] = "asc"
		}
		if cursor != "" && i%3 == 0 {
			args["cursor"] = cursor
		}
		t0 := time.Now()
		out, code := call(t, s, "list_messages", args)
		lat = append(lat, time.Since(t0))
		if code != "" {
			t.Fatal(code)
		}
		if i%3 == 0 {
			cursor, _ = out["next_cursor"].(string)
		}
	}
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	p95 := lat[len(lat)*95/100]
	t.Logf("list_messages: p50=%s p95=%s max=%s", lat[len(lat)/2], p95, lat[len(lat)-1])
	if p95 > 100*time.Millisecond {
		t.Fatalf("p95 %s > 100 ms", p95)
	}
}
