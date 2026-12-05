package process

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/marmottajr/whatsapp-mcp/internal/store/sqlite"
)

// Critério §3.9: pesquisa FTS p95 < 150 ms com 500k mensagens. Lento: WA_MCP_PERF=1 go test -run FTSPerf
func TestFTSPerf(t *testing.T) {
	if os.Getenv("WA_MCP_PERF") == "" {
		t.Skip("WA_MCP_PERF=1 para correr")
	}
	db, err := sqlite.OpenArchive(filepath.Join(t.TempDir(), "p.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if _, err := sqlite.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	words := strings.Fields(`amanhã reunião jantar ação contrato pagamento fatura viagem lisboa porto brasil são paulo casa escola médico
		consulta projeto cliente proposta orçamento entrega encomenda transferência banco cartão senha aniversário festa praia futebol
		obrigado bom dia boa noite tudo bem abraço beijo saudade trabalho férias avião hotel reserva carro gasolina oficina`)
	rng := rand.New(rand.NewSource(7))
	// vocabulário realista: as palavras acima + 20k tokens com distribuição de Zipf (texto real)
	zipf := rand.NewZipf(rng, 1.1, 1, 19999)
	vocab := append([]string{}, words...)
	for i := 0; i < 20000; i++ {
		vocab = append(vocab, fmt.Sprintf("pal%d", i))
	}
	_, _ = db.Exec(`INSERT INTO jids (jid, kind, first_seen_ts, last_seen_ts) VALUES ('x@s.whatsapp.net','pn',0,0)`)
	const chats = 400
	for c := 1; c <= chats; c++ {
		_, _ = db.Exec(`INSERT INTO jids (jid, kind, first_seen_ts, last_seen_ts) VALUES (?,'pn',0,0)`, fmt.Sprintf("%d@s.whatsapp.net", c))
		_, _ = db.Exec(`INSERT INTO chats (id, jid, type, updated_ts) VALUES (?,?,'dm',0)`, c, fmt.Sprintf("%d@s.whatsapp.net", c))
	}
	start := time.Now()
	const n = 500_000
	tx, _ := db.Begin()
	for i := 1; i <= n; i++ {
		k := 3 + rng.Intn(15)
		var sb strings.Builder
		for j := 0; j < k; j++ {
			if rng.Intn(4) == 0 {
				sb.WriteString(words[rng.Intn(len(words))])
			} else {
				sb.WriteString(vocab[len(words)+int(zipf.Uint64())])
			}
			sb.WriteByte(' ')
		}
		sb.WriteString(fmt.Sprintf("w%d", rng.Intn(50000)))
		txt := sb.String()
		if _, err := tx.Exec(`INSERT INTO messages (id, chat_id, wa_message_id, sender_jid, from_me, ts, type, text, current_text, source, created_ts, updated_ts)
			VALUES (?,?,?,?,0,?,'text',?,?,'history_sync',0,0)`, i, 1+rng.Intn(chats), fmt.Sprint("M", i), "x@s.whatsapp.net", int64(i)*1000, txt, txt); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO messages_fts (rowid, body, sender_name, chat_name) VALUES (?,?,?,?)`, i, txt, "Fulano", "Chat"); err != nil {
			t.Fatal(err)
		}
		if i%50000 == 0 {
			_ = tx.Commit()
			tx, _ = db.Begin()
		}
	}
	_ = tx.Commit()
	t.Logf("carregar %d: %s", n, time.Since(start).Round(time.Second))
	queries := []string{`reuniao`, `"bom dia"`, `pagam*`, `fatura AND banco`, `lisboa NOT porto`, `w123`, `orcamento`, `ferias hotel`, `transf*`, `aniversario festa`}
	var lat []time.Duration
	for r := 0; r < 20; r++ {
		for _, q := range queries {
			t0 := time.Now()
			rows, err := db.QueryContext(ctx, `SELECT m.id, m.chat_id, m.ts, snippet(messages_fts, 0, '[', ']', '…', 12) FROM messages_fts f JOIN messages m ON m.id=f.rowid
				WHERE messages_fts MATCH ? ORDER BY m.ts DESC LIMIT 20`, q)
			if err != nil {
				t.Fatal(q, err)
			}
			c := 0
			for rows.Next() {
				c++
			}
			rows.Close()
			lat = append(lat, time.Since(t0))
		}
	}
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	p95 := lat[len(lat)*95/100]
	t.Logf("FTS 500k: p50=%s p95=%s max=%s", lat[len(lat)/2], p95, lat[len(lat)-1])
	if p95 > 150*time.Millisecond {
		t.Fatalf("p95 %s > 150ms", p95)
	}
}
