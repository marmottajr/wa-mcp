// Package process transforma o BRUTO (raw_events + blobs de history sync) nas tabelas derivadas
// (§3.4): classify → upsert → mutações → events_feed/FTS/chats na mesma transação → filas de média,
// transcrição e webhook.
//
// Anti prompt-injection: o conteúdo das mensagens é apenas GRAVADO. Nenhuma decisão deste pacote
// depende do texto (só de metadados do protocolo: tipo, JIDs, flags, timestamps).
//
// Determinismo: os tempos gravados (created_ts/updated_ts) vêm do received_ts do bruto, e a ordem de
// processamento é a ordem de receção → `reprocess` reproduz exatamente as tabelas derivadas.
package process

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"

	"wa-mcp/internal/allowlist"
	"wa-mcp/internal/logredact"
	"wa-mcp/internal/wa"
)

const ParserVersion = 2

// Decoder é implementado pelo adaptador (internal/wa/whatsmeow).
type Decoder interface {
	DecodeLive(payload []byte) (*wa.Parsed, error)
	DecodeHistory(blob []byte) (*wa.HistoryBatch, error)
}

type Options struct {
	WebhookEnabled       bool
	WebhookTypes         []string
	WebhookIncludeFromMe bool
	TranscribeEnabled    bool
	Newsletters          bool
	Allow                *allowlist.Engine // chat allowlist: only filters webhooks, never the archive
}

type Processor struct {
	DB            *sql.DB
	RawDir        string
	Dec           Decoder
	DecodeReceipt func([]byte) (*wa.Receipt, error)
	DecodeOther   func(subtype string, payload []byte) (*wa.OtherInfo, error)
	OwnPN, OwnLID string
	Opt           Options
	Log           *slog.Logger
	// OnWork: acordar workers de média/transcrição/webhook depois de cada commit (opcional).
	OnWork func()
	// Ident devolve o decodificador e os meus JIDs quando ainda não eram conhecidos no arranque
	// (antes de emparelhar). Enquanto não houver número, a ingestão espera.
	Ident func() (Decoder, string, string)
	// Replay: reprocessamento (sem webhooks novos).
	Replay bool

	wake    chan struct{}
	once    sync.Once
	zdec    *zstd.Decoder
	replay  bool
	Metrics Metrics
}

type Metrics struct {
	mu                                          sync.Mutex
	RawProcessed, BatchesProcessed, MsgInserted int64
	MsgUpdated, Mutations, Pending, Errors      int64
	LastRunTS                                   int64
}

func (m *Metrics) add(f func(m *Metrics)) { m.mu.Lock(); f(m); m.mu.Unlock() }

func (m *Metrics) Snapshot() map[string]int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return map[string]int64{"raw_processed": m.RawProcessed, "batches_processed": m.BatchesProcessed, "messages_inserted": m.MsgInserted,
		"messages_updated": m.MsgUpdated, "mutations": m.Mutations, "pending_mutations": m.Pending, "errors": m.Errors, "last_run_ts": m.LastRunTS}
}

func (p *Processor) init() {
	p.once.Do(func() {
		p.wake = make(chan struct{}, 1)
		p.zdec, _ = zstd.NewReader(nil)
		if p.Log == nil {
			p.Log = slog.New(logredact.NewHandler(slog.NewTextHandler(os.Stderr, nil)))
		}
	})
}

// Wake acorda o processador (chamado depois de gravar bruto novo).
func (p *Processor) Wake() {
	p.init()
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// Run processa continuamente até ctx terminar.
func (p *Processor) Run(ctx context.Context) {
	p.init()
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		for {
			n, err := p.ProcessPending(ctx, 2000)
			if err != nil {
				p.Log.Error("ingestão", "err", err)
				break
			}
			if n == 0 || ctx.Err() != nil {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-p.wake:
		case <-t.C:
		}
	}
}

// ProcessPending processa até `limit` itens brutos pendentes, por ordem de receção.
// Devolve quantos itens processou.
func (p *Processor) ProcessPending(ctx context.Context, limit int) (int, error) {
	p.init()
	p.replay = p.Replay
	if p.OwnPN == "" && p.Ident != nil {
		if d, pn, lid := p.Ident(); pn != "" {
			p.Dec, p.OwnPN, p.OwnLID = d, pn, lid
		}
	}
	if p.OwnPN == "" {
		return 0, nil
	}
	done := 0
	for done < limit && ctx.Err() == nil {
		var rawID, rawTS, hID, hTS sql.NullInt64
		_ = p.DB.QueryRowContext(ctx, `SELECT id, received_ts FROM raw_events WHERE processed_ts IS NULL ORDER BY received_ts, id LIMIT 1`).Scan(&rawID, &rawTS)
		_ = p.DB.QueryRowContext(ctx, `SELECT id, received_ts FROM history_sync_batches WHERE processed_ts IS NULL ORDER BY received_ts, id LIMIT 1`).Scan(&hID, &hTS)
		if !rawID.Valid && !hID.Valid {
			break
		}
		if hID.Valid && (!rawID.Valid || hTS.Int64 <= rawTS.Int64) {
			if err := p.processBatch(ctx, hID.Int64); err != nil {
				return done, err
			}
			done++
			continue
		}
		// bloco de raw_events até ao próximo lote de histórico (mantém a ordem global)
		maxTS := int64(1<<62 - 1)
		if hID.Valid {
			maxTS = hTS.Int64
		}
		n, err := p.processRawBlock(ctx, maxTS, 100)
		if err != nil {
			return done, err
		}
		done += n
		if n == 0 {
			break
		}
	}
	p.Metrics.add(func(m *Metrics) { m.LastRunTS = time.Now().UnixMilli() })
	return done, nil
}

type rawRow struct {
	id, receivedTS int64
	kind, format   string
	payload        []byte
	procErr        sql.NullString
}

func (p *Processor) processRawBlock(ctx context.Context, maxTS int64, n int) (int, error) {
	rows, err := p.DB.QueryContext(ctx, `SELECT id, received_ts, kind, payload_format, payload, process_error FROM raw_events
		WHERE processed_ts IS NULL AND received_ts < ? ORDER BY received_ts, id LIMIT ?`, maxTS, n)
	if err != nil {
		return 0, err
	}
	var list []rawRow
	for rows.Next() {
		var r rawRow
		if err := rows.Scan(&r.id, &r.receivedTS, &r.kind, &r.format, &r.payload, &r.procErr); err != nil {
			rows.Close()
			return 0, err
		}
		list = append(list, r)
	}
	rows.Close()
	if len(list) == 0 {
		// pendentes com received_ts == maxTS: processar 1 para não bloquear
		return 0, nil
	}
	tx, err := p.begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.rollback()
	for _, r := range list {
		if _, err := tx.Exec(`SAVEPOINT raw`); err != nil {
			return 0, err
		}
		perr := p.applyRaw(tx, r)
		if perr != nil {
			if _, err := tx.Exec(`ROLLBACK TO raw`); err != nil {
				return 0, err
			}
		}
		if _, err := tx.Exec(`RELEASE raw`); err != nil {
			return 0, err
		}
		var errStr any
		if perr != nil {
			errStr = truncate(perr.Error(), 200)
			p.Metrics.add(func(m *Metrics) { m.Errors++ })
		} else if r.procErr.Valid {
			errStr = r.procErr.String
		}
		if _, err := tx.Exec(`UPDATE raw_events SET processed_ts=?, parser_version=?, process_error=? WHERE id=?`, r.receivedTS, ParserVersion, errStr, r.id); err != nil {
			return 0, err
		}
	}
	if err := tx.commit(); err != nil {
		return 0, err
	}
	p.Metrics.add(func(m *Metrics) { m.RawProcessed += int64(len(list)) })
	p.notify()
	return len(list), nil
}

func (p *Processor) applyRaw(tx *txn, r rawRow) error {
	tx.now = r.receivedTS
	tx.rawID = r.id
	payload, err := p.zdec.DecodeAll(r.payload, nil)
	if err != nil {
		return fmt.Errorf("zstd: %w", err)
	}
	switch {
	case r.kind == "message":
		pm, err := p.Dec.DecodeLive(payload)
		if err != nil {
			return err
		}
		src := "live"
		if !pm.Info.TS.IsZero() && r.receivedTS-pm.Info.TS.UnixMilli() > 120_000 {
			src = "offline" // entregue depois de estarmos desligados (fila do servidor)
		}
		if pm.Info.SentVia == "wa-mcp" {
			src = "sent"
		}
		return tx.applyParsed(pm, src)
	case r.kind == "receipt":
		rc, err := p.DecodeReceipt(payload)
		if err != nil {
			return err
		}
		return tx.applyReceipt(rc)
	case strings.HasPrefix(r.kind, "other:"):
		sub := strings.TrimPrefix(r.kind, "other:")
		if sub == "GroupMeta" {
			return tx.applyGroupMetaJSON(payload)
		}
		if sub == "ContactsSnapshot" {
			return tx.applyContactsSnapshotJSON(payload)
		}
		o, err := p.DecodeOther(sub, payload)
		if err != nil || o == nil {
			return err
		}
		return tx.applyOther(o)
	}
	return nil // undecryptable etc.: ficam só no bruto (a biblioteca volta a pedir ao telemóvel)
}

func (p *Processor) processBatch(ctx context.Context, id int64) error {
	var rel, typ string
	var recv int64
	if err := p.DB.QueryRowContext(ctx, `SELECT blob_path, sync_type, received_ts FROM history_sync_batches WHERE id=?`, id).Scan(&rel, &typ, &recv); err != nil {
		return err
	}
	mark := func(errStr string) error {
		_, err := p.DB.ExecContext(ctx, `UPDATE history_sync_batches SET processed_ts=? WHERE id=?`, recv, id)
		if errStr != "" {
			p.Log.Warn("lote de histórico com erro", "id", id, "err", errStr)
		}
		return err
	}
	if typ == "INITIAL_STATUS_V3" { // status/stories: nunca arquivados
		return mark("")
	}
	b, err := os.ReadFile(filepath.Join(p.RawDir, rel))
	if err != nil {
		return mark("blob: " + err.Error())
	}
	raw, err := p.zdec.DecodeAll(b, nil)
	if err != nil {
		return mark("zstd: " + err.Error())
	}
	hb, err := p.Dec.DecodeHistory(raw)
	if err != nil {
		return mark("pb: " + err.Error())
	}
	// Transações curtas (~500 mensagens) para não prender o escritor do SQLite: o bruto ao vivo
	// tem de conseguir gravar sempre. Se o processo morrer a meio, o lote volta a ser aplicado do
	// início — idempotente (upsert pela chave natural).
	chunks := chunkConversations(hb, 500)
	for i, ch := range chunks {
		tx, err := p.begin(ctx)
		if err != nil {
			return err
		}
		tx.now = recv
		t0 := time.Now()
		if err := tx.applyHistory(ch); err != nil {
			tx.rollback()
			return err
		}
		if i == len(chunks)-1 {
			if _, err := tx.Exec(`UPDATE history_sync_batches SET processed_ts=? WHERE id=?`, recv, id); err != nil {
				tx.rollback()
				return err
			}
		}
		if err := tx.commit(); err != nil {
			return err
		}
		if d := time.Since(t0); d > 2*time.Second {
			p.Log.Warn("transação de histórico lenta", "ms", d.Milliseconds(), "conversas", len(ch.Conversations))
		}
	}
	p.Metrics.add(func(m *Metrics) { m.BatchesProcessed++ })
	p.notify()
	return nil
}

func (p *Processor) notify() {
	if p.OnWork != nil {
		p.OnWork()
	}
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// chunkConversations parte o lote em pedaços com ~max mensagens (mapeamentos e nomes no primeiro).
func chunkConversations(hb *wa.HistoryBatch, max int) []*wa.HistoryBatch {
	cur := &wa.HistoryBatch{SyncType: hb.SyncType, PushNames: hb.PushNames, LIDMappings: hb.LIDMappings}
	out := []*wa.HistoryBatch{cur}
	n := 0
	for _, c := range hb.Conversations {
		if n > 0 && n+len(c.Messages) > max {
			cur = &wa.HistoryBatch{SyncType: hb.SyncType}
			out = append(out, cur)
			n = 0
		}
		cur.Conversations = append(cur.Conversations, c)
		n += len(c.Messages)
	}
	return out
}
