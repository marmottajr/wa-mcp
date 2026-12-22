package main

import (
	"path/filepath"

	"context"
	"database/sql"
	"flag"
	"fmt"
	"github.com/klauspost/compress/zstd"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"wa-mcp/internal/config"
	"wa-mcp/internal/contacts"
	"wa-mcp/internal/groups"
	"wa-mcp/internal/heal"
	"wa-mcp/internal/httpd"
	"wa-mcp/internal/ingest/process"
	"wa-mcp/internal/ingest/raw"
	"wa-mcp/internal/logredact"
	"wa-mcp/internal/mcpserver"
	"wa-mcp/internal/media"
	"wa-mcp/internal/session"
	"wa-mcp/internal/state"
	"wa-mcp/internal/store/sqlite"
	"wa-mcp/internal/transcribe"
	wm "wa-mcp/internal/wa/whatsmeow"
	"wa-mcp/internal/webhook"
)

// startStage2 liga a ingestão e os workers (média, transcrição, webhook, grupos).
func startStage2(ctx context.Context, cfg *config.Config, db *sql.DB, ad *wm.Adapter, rs *raw.Store, sup *session.Supervisor, st *state.State, deps *mcpserver.Deps, log *slog.Logger) {
	online := func() bool { return st.Get().State == "online" }

	// webhook: só com URL e segredo válidos
	var whk *webhook.Worker
	if cfg.Webhook.Enabled && cfg.Webhook.URL != "" {
		sec, err := cfg.ReadSecret(cfg.Webhook.SecretFile)
		if err != nil {
			log.Error("webhook desligado: segredo indisponível", "err", err)
		} else if !strings.HasPrefix(cfg.Webhook.URL, "https://") && !strings.HasPrefix(cfg.Webhook.URL, "http://") {
			log.Error("webhook desligado: URL inválido")
		} else {
			whk = newWebhookWorker(cfg, sec, log)
			whk.DB, whk.Allow = db, deps.Allow
		}
	}
	deps.WebhookEnabled = whk != nil

	var tr *transcribe.Worker
	if cfg.Transcribe.Enabled {
		tr = &transcribe.Worker{DB: db, MediaDir: cfg.Paths.MediaDir, URL: cfg.Transcribe.URL, Model: cfg.Transcribe.Model, Language: cfg.Transcribe.Language,
			MaxAttempts: cfg.Transcribe.MaxAttempts, MaxSeconds: 1800, Concurrency: cfg.Transcribe.Concurrency, Webhook: whk != nil, Log: log, Allow: deps.Allow}
		if whk != nil {
			tr.OnOutbox = whk.Wake
		}
		tr.Primary = transcribePrimary(cfg, log)
	}

	pause := 0.95
	if v, err := strconv.Atoi(os.Getenv("WA_MCP_MEDIA_PAUSE_PCT")); err == nil && v >= 50 && v <= 99 {
		pause = float64(v) / 100
	}
	// Media retry = pedido ao telemóvel para voltar a carregar a média. Para não incomodar o telemóvel:
	// só média recente (7 dias por defeito) e no máximo 1 pedido / 2 min. 0 dias = desligado.
	retryDays := 7
	if v, err := strconv.Atoi(os.Getenv("WA_MCP_MEDIA_RETRY_MAX_AGE_DAYS")); err == nil && v >= 0 && v <= 90 {
		retryDays = v
	}
	mw := &media.Worker{DB: db, MediaDir: cfg.Paths.MediaDir, Client: ad, Log: log, Connected: online, PauseAt: pause, Workers: 2,
		RetryMaxAge: time.Duration(retryDays) * 24 * time.Hour, RetryInterval: 2 * time.Minute}
	if retryDays == 0 {
		mw.RetryMaxAge = time.Nanosecond
	}
	if tr != nil {
		mw.OnDone = tr.Wake
		deps.Transcribe = tr.Wake
	}
	deps.MediaPaused = mw.Paused
	deps.Media = &mcpserver.MediaDeps{Signer: signer(cfg), PublicBaseURL: cfg.Server.PublicBaseURL, InlineMax: cfg.MCP.InlineMaxBytes, MaxDownload: 100 << 20,
		CASPath: func(sha string) string { return httpd.CASPath(cfg.Paths.MediaDir, sha) },
		Requeue: func(ctx context.Context, id int64) (string, error) { return media.Requeue(ctx, db, id) }, Wake: mw.Wake}
	// request_history_backfill: pede histórico ao telemóvel → desligada por defeito (notificações no telemóvel)
	if os.Getenv("WA_MCP_BACKFILL_ENABLED") == "true" {
		deps.Backfill = func(ctx context.Context, chatJID string, count int) (string, string) {
			if !online() {
				return "", "not_connected"
			}
			var id, ts int64
			var waID, sender string
			var fromMe int
			err := db.QueryRowContext(ctx, `SELECT m.id, m.wa_message_id, m.sender_jid, m.from_me, m.ts FROM messages m JOIN chats c ON c.id=m.chat_id
				WHERE c.jid=? ORDER BY m.ts, m.id LIMIT 1`, chatJID).Scan(&id, &waID, &sender, &fromMe, &ts)
			if err != nil {
				return "", "not_found"
			}
			if err := ad.RequestHistory(ctx, chatJID, waID, sender, fromMe == 1, ts, count); err != nil {
				return "", "internal"
			}
			return fmt.Sprintf("m_%d", id), ""
		}
	}

	proc := &process.Processor{DB: db, RawDir: cfg.Paths.RawDir, DecodeReceipt: wm.DecodeReceipt, DecodeOther: wm.DecodeOther, Log: log,
		Opt: process.Options{WebhookEnabled: whk != nil, WebhookTypes: cfg.Webhook.Types, WebhookIncludeFromMe: cfg.Webhook.IncludeFromMe,
			TranscribeEnabled: tr != nil, Newsletters: cfg.Archive.Newsletters, Allow: deps.Allow}}
	proc.Ident = func() (process.Decoder, string, string) {
		d := ad.Decoder()
		if d.OwnPN != "" {
			setSync(ctx, db, "own_pn", d.OwnPN)
			setSync(ctx, db, "own_lid", d.OwnLID)
		}
		return d, d.OwnPN, d.OwnLID
	}
	proc.OnWork = func() {
		mw.Wake()
		if tr != nil {
			tr.Wake()
		}
		if whk != nil {
			whk.Wake()
		}
	}
	sup.OnSaved = proc.Wake
	sup.OnMediaRetry = func(payload []byte) {
		o, err := wm.DecodeOther("MediaRetry", payload)
		if err == nil && o != nil {
			go mw.HandleRetry(ctx, o.MediaRetry)
		}
	}
	// recuperação de mensagens «só chave» já perdidas (pede histórico ao telemóvel principal; desligar: WA_MCP_HEAL_ENABLED=false).
	// Ciclo: WA_MCP_HEAL_INTERVAL (12h por defeito, mínimo 1h); chats por ciclo: WA_MCP_HEAL_MAX_CHATS (5 por defeito).
	if os.Getenv("WA_MCP_HEAL_ENABLED") != "false" {
		interval, warn := heal.ParseInterval(os.Getenv("WA_MCP_HEAL_INTERVAL"))
		if warn != "" {
			log.Warn("recuperação: " + warn)
		}
		maxChats, warn := heal.ParseMaxChats(os.Getenv("WA_MCP_HEAL_MAX_CHATS"))
		if warn != "" {
			log.Warn("recuperação: " + warn)
		}
		hw := &heal.Worker{DB: db, Dec: ad.Decoder(), Req: ad, Connected: online, Log: log, Interval: interval, MaxChats: maxChats}
		go hw.Run(ctx)
	}
	cw := &contacts.Worker{DB: db, Src: ad, Raw: rs, Connected: online, OnSaved: proc.Wake, Log: log}
	sup.OnContact = cw.Poke
	go cw.Run(ctx)
	gw := &groups.Worker{DB: db, Fetch: ad, Raw: rs, Connected: online, OnSaved: proc.Wake, Log: log}

	go func() {
		// mutações pendentes antigas com a regra de alvo atual (idempotente), depois o ciclo normal
		for i := 0; i < 60 && ctx.Err() == nil; i++ {
			if n, err := proc.RetryPending(ctx); err != nil {
				log.Warn("pendentes", "err", err)
			} else if proc.OwnPN != "" {
				log.Info("mutações pendentes reaplicadas", "aplicadas", n)
				break
			}
			time.Sleep(5 * time.Second)
		}
		proc.Run(ctx)
	}()
	if n, err := media.RequeueStoreFailures(ctx, db); err == nil && n > 0 {
		log.Info("média: falhas de gravação de novo na fila", "n", n)
	}
	go mw.Run(ctx)
	go func() {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				mw.ExpireStaleRetries(ctx)
			}
		}
	}()
	if tr != nil {
		go tr.Run(ctx)
	}
	if whk != nil {
		go whk.Run(ctx)
	}
	go gw.Run(ctx)
	log.Info("etapa 2 ativa", "webhook", whk != nil, "transcribe", tr != nil, "media_pause_pct", int(pause*100))
}

func setSync(ctx context.Context, db *sql.DB, k, v string) {
	_, _ = db.ExecContext(ctx, `INSERT INTO sync_state (key, value, updated_ts) VALUES (?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_ts=excluded.updated_ts`,
		k, v, time.Now().UnixMilli())
}

// cmdReprocess: cópia consistente do arquivo (VACUUM INTO) → apaga as tabelas derivadas → reaplica
// todo o bruto. Nunca toca no arquivo vivo. Uso: wa-mcp reprocess --out /data/snapshots/reprocess.db
func cmdReprocess(ctx context.Context, cfg *config.Config, args []string) {
	fs := flag.NewFlagSet("reprocess", flag.ExitOnError)
	out := fs.String("out", "/data/snapshots/reprocess.db", "ficheiro de destino (não pode existir)")
	fs.Parse(args)
	if _, err := os.Stat(*out); err == nil {
		die("%s já existe", *out)
	}
	live := openArchive(ctx, cfg)
	if _, err := live.ExecContext(ctx, `VACUUM INTO ?`, *out); err != nil {
		die("vacuum into: %v", err)
	}
	live.Close()
	db, err := sqlite.OpenArchive(*out)
	if err != nil {
		die("%v", err)
	}
	defer db.Close()
	var pn, lid string
	_ = db.QueryRowContext(ctx, `SELECT value FROM sync_state WHERE key='own_pn'`).Scan(&pn)
	_ = db.QueryRowContext(ctx, `SELECT value FROM sync_state WHERE key='own_lid'`).Scan(&lid)
	if pn == "" {
		die("own_pn desconhecido (o serviço ainda não registou o número)")
	}
	fmt.Fprintln(os.Stderr, "dump natural antes do reprocessamento…")
	before, beforeLines, err := process.NaturalDump(ctx, db)
	if err != nil {
		die("dump antes: %v", err)
	}
	fmt.Fprintln(os.Stderr, "a limpar as tabelas derivadas…")
	if err := process.ResetDerived(ctx, db); err != nil {
		die("%v", err)
	}
	p := &process.Processor{DB: db, RawDir: cfg.Paths.RawDir, Dec: &wm.Decoder{OwnPN: pn, OwnLID: lid}, DecodeReceipt: wm.DecodeReceipt, DecodeOther: wm.DecodeOther,
		OwnPN: pn, OwnLID: lid, Replay: true, Opt: process.Options{TranscribeEnabled: cfg.Transcribe.Enabled, Newsletters: cfg.Archive.Newsletters},
		Log: slog.New(logredact.NewHandler(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))}
	fmt.Fprintln(os.Stderr, "a reprocessar o bruto…")
	start := time.Now()
	total := 0
	for {
		n, err := p.ProcessPending(ctx, 5000)
		if err != nil {
			die("reprocess: %v", err)
		}
		total += n
		if n == 0 {
			break
		}
		fmt.Fprintf(os.Stderr, "… %d itens\n", total)
	}
	fmt.Printf("reprocess: %d itens em %s → %s\n", total, time.Since(start).Round(time.Second), *out)
	for k, v := range p.Metrics.Snapshot() {
		fmt.Printf("  %s=%d\n", k, v)
	}
	after, afterLines, err := process.NaturalDump(ctx, db)
	if err != nil {
		die("dump depois: %v", err)
	}
	fmt.Printf("\n%-20s %10s %10s %8s %8s %s\n", "tabela", "antes", "depois", "só_antes", "só_depois", "igual")
	diffs := 0
	for i := range before {
		a, b := before[i], after[i]
		oa, ob := process.DiffCounts(beforeLines[a.Table], afterLines[b.Table])
		eq := a.SHA == b.SHA
		if !eq {
			diffs++
		}
		fmt.Printf("%-20s %10d %10d %8d %8d %v\n", a.Table, a.Rows, b.Rows, oa, ob, eq)
	}
	fmt.Printf("tabelas diferentes: %d\n", diffs)
}

// cmdDump: dump lógico (contagem + sha256 por tabela) para comparar arquivo vivo vs reprocess.
// Uso: wa-mcp dump [--db caminho]
func cmdDump(ctx context.Context, cfg *config.Config, args []string) {
	fs := flag.NewFlagSet("dump", flag.ExitOnError)
	path := fs.String("db", "", "base a ler (por defeito o arquivo vivo)")
	fs.Parse(args)
	var db *sql.DB
	if *path == "" {
		db = openArchive(ctx, cfg)
	} else {
		var err error
		if db, err = sqlite.OpenArchive(*path); err != nil {
			die("%v", err)
		}
	}
	defer db.Close()
	res, err := process.Dump(ctx, db)
	if err != nil {
		die("%v", err)
	}
	for _, r := range res {
		fmt.Printf("%-20s %9d  %s\n", r.Table, r.Rows, r.SHA)
	}
}

// cmdInspectHistory: diagnóstico — onde aparece um id nos blobs de histórico (só estrutura).
func cmdInspectHistory(ctx context.Context, cfg *config.Config, args []string) {
	if len(args) != 1 {
		die("uso: wa-mcp inspect-history <wa_message_id>")
	}
	db := openArchive(ctx, cfg)
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT id, blob_path FROM history_sync_batches ORDER BY received_ts`)
	if err != nil {
		die("%v", err)
	}
	defer rows.Close()
	zd, _ := zstd.NewReader(nil)
	for rows.Next() {
		var id int64
		var rel string
		_ = rows.Scan(&id, &rel)
		b, err := os.ReadFile(filepath.Join(cfg.Paths.RawDir, rel))
		if err != nil {
			continue
		}
		raw, err := zd.DecodeAll(b, nil)
		if err != nil {
			continue
		}
		hits, _ := wm.InspectHistory(raw, args[0])
		for _, h := range hits {
			fmt.Printf("lote %d: %s\n", id, h)
		}
	}
}

// newWebhookWorker applies the [webhook] delivery options. Shared by the service and `wa-mcp webhook test`, so that the
// test always sends the same headers as real deliveries. The service also sets DB and Allow.
func newWebhookWorker(cfg *config.Config, secret []byte, log *slog.Logger) *webhook.Worker {
	timeout := time.Duration(cfg.Webhook.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return &webhook.Worker{URL: cfg.Webhook.URL, Secret: secret, MaxAttempts: cfg.Webhook.MaxAttempts, Timeout: timeout,
		Log: log, StripeSignature: cfg.Webhook.StripeSignature}
}

func cmdWebhook(ctx context.Context, cfg *config.Config, args []string) {
	if len(args) != 1 || args[0] != "test" {
		die("uso: wa-mcp webhook test")
	}
	if !cfg.Webhook.Enabled || cfg.Webhook.URL == "" {
		die("webhook desligado (WA_MCP_WEBHOOK_URL vazio)")
	}
	if !strings.HasPrefix(cfg.Webhook.URL, "https://") && !strings.HasPrefix(cfg.Webhook.URL, "http://") {
		die("URL do webhook inválido")
	}
	sec, err := cfg.ReadSecret(cfg.Webhook.SecretFile)
	if err != nil {
		die("%v", err)
	}
	status, err := newWebhookWorker(cfg, sec, slog.Default()).SendTest(ctx)
	if err != nil {
		die("entrega: %v", err)
	}
	fmt.Printf("webhook test HTTP %d\n", status)
	if status < 200 || status >= 300 {
		os.Exit(2)
	}
}

// transcribePrimary escolhe o provedor principal da transcrição e escreve UM log de arranque a dizer qual está
// ativo. nil = whisper.cpp local (omissão). O Gemini só com [transcribe] primary = "gemini" (ou
// WA_MCP_TRANSCRIBE_PRIMARY=gemini) E GEMINI_API_KEY definida; com primary = "whisper" nenhum áudio vai ao
// Gemini, mesmo com a chave no ambiente. Nunca loga a chave nem os termos do vocabulário (só contagens).
func transcribePrimary(cfg *config.Config, log *slog.Logger) transcribe.Provider {
	t := cfg.Transcribe
	g := t.Gemini
	if t.PrimaryInvalid {
		log.Warn("transcrição: valor inválido em [transcribe] primary / WA_MCP_TRANSCRIBE_PRIMARY (aceites: whisper, gemini); a usar whisper")
	}
	if cfg.UseGemini() {
		log.Info("transcrição: provedor gemini (fallback whisper.cpp)", "primary", t.Primary, "model", g.Model, "languages", strings.Join(g.LanguageCodes, ","),
			"vocabulary_terms", len(g.CustomVocabulary), "vocabulary_dropped", g.VocabularyCut, "diarization", g.Diarization, "whisper_model", t.Model)
		return &transcribe.Gemini{APIKey: g.APIKey, Model: g.Model, BaseURL: g.BaseURL, LanguageCodes: g.LanguageCodes,
			Vocabulary: g.CustomVocabulary, Diarization: g.Diarization, Timeout: time.Duration(g.TimeoutSec) * time.Second}
	}
	switch {
	case t.Primary == config.PrimaryGemini: // pedido gemini mas sem chave
		log.Warn("transcrição: provedor whisper.cpp (primary=gemini mas GEMINI_API_KEY vazia; Gemini desligado)", "primary", t.Primary, "model", t.Model)
	case g.APIKey != "":
		log.Info("transcrição: provedor whisper.cpp (GEMINI_API_KEY definida mas ignorada: primary=whisper; nenhum áudio vai ao Gemini)", "primary", t.Primary, "model", t.Model)
	default:
		log.Info("transcrição: provedor whisper.cpp", "primary", t.Primary, "model", t.Model)
	}
	return nil
}
