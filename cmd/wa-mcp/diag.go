package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"regexp"
	"text/tabwriter"
	"time"

	"wa-mcp/internal/config"
	"wa-mcp/internal/transcribe"
)

var longDigits = regexp.MustCompile(`\d{6,}`)

// cmdConnLog: histórico de ligação (connection_log): quedas, reconexões, watchdog. Sem conteúdo de mensagens;
// sequências longas de dígitos (números/JIDs) são mascaradas.
func cmdConnLog(ctx context.Context, cfg *config.Config, args []string) {
	fs := flag.NewFlagSet("connlog", flag.ExitOnError)
	n := fs.Int("n", 40, "linhas (mais recentes)")
	days := fs.Int("days", 30, "janela do resumo por evento")
	fs.Parse(args)
	db := openArchive(ctx, cfg)
	defer db.Close()
	loc, _ := cfg.Location()
	since := time.Now().AddDate(0, 0, -*days).UnixMilli()
	rows, err := db.QueryContext(ctx, `SELECT event, count(*), MAX(ts) FROM connection_log WHERE ts >= ? GROUP BY event ORDER BY 2 DESC`, since)
	if err != nil {
		die("%v", err)
	}
	fmt.Printf("resumo dos últimos %d dias:\n", *days)
	for rows.Next() {
		var ev string
		var c, last int64
		_ = rows.Scan(&ev, &c, &last)
		fmt.Printf("  %-26s %5d  último %s\n", ev, c, time.UnixMilli(last).In(loc).Format("2006-01-02 15:04:05 MST"))
	}
	rows.Close()
	var first int64
	_ = db.QueryRowContext(ctx, `SELECT COALESCE(MIN(ts),0) FROM connection_log`).Scan(&first)
	if first > 0 {
		fmt.Printf("connection_log desde %s\n", time.UnixMilli(first).In(loc).Format("2006-01-02 15:04:05 MST"))
	}
	rows, err = db.QueryContext(ctx, `SELECT ts, event, COALESCE(detail,'') FROM connection_log ORDER BY id DESC LIMIT ?`, *n)
	if err != nil {
		die("%v", err)
	}
	defer rows.Close()
	tw := tabwriter.NewWriter(os.Stdout, 2, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "\nTS\tEVENTO\tDETALHE")
	for rows.Next() {
		var ts int64
		var ev, d string
		_ = rows.Scan(&ts, &ev, &d)
		fmt.Fprintf(tw, "%s\t%s\t%s\n", time.UnixMilli(ts).In(loc).Format("2006-01-02 15:04:05"), ev, longDigits.ReplaceAllString(d, "…"))
	}
	tw.Flush()
}

// cmdTranscribeQueue: estado da fila de transcrição por estado e prioridade (0 live, 1 pedido, 2 backfill),
// com a idade do trabalho pendente mais antigo. Sem conteúdo.
func cmdTranscribeQueue(ctx context.Context, cfg *config.Config) {
	db := openArchive(ctx, cfg)
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT state, priority, count(*), MIN(created_ts), COALESCE(MAX(attempts),0) FROM transcription_jobs GROUP BY state, priority ORDER BY priority, state`)
	if err != nil {
		die("%v", err)
	}
	defer rows.Close()
	now := time.Now().UnixMilli()
	tw := tabwriter.NewWriter(os.Stdout, 2, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ESTADO\tPRIORIDADE\tN\tMAIS ANTIGO\tMAX TENTATIVAS")
	for rows.Next() {
		var st string
		var prio, c, oldest, att int64
		_ = rows.Scan(&st, &prio, &c, &oldest, &att)
		age := "-"
		if st == "queued" || st == "running" || st == "waiting_media" {
			age = (time.Duration(now-oldest) * time.Millisecond).Round(time.Second).String()
		}
		fmt.Fprintf(tw, "%s\t%d\t%d\t%s\t%d\n", st, prio, c, age, att)
	}
	tw.Flush()
	// transcrições guardadas por engine (gemini | whisper.cpp): confirma qual provedor está a ser usado
	erows, err := db.QueryContext(ctx, `SELECT engine, COALESCE(model,''), COALESCE(language,''), count(*), MAX(created_ts) FROM media_text GROUP BY 1,2,3 ORDER BY 5 DESC`)
	if err != nil {
		die("%v", err)
	}
	defer erows.Close()
	fmt.Println()
	tw = tabwriter.NewWriter(os.Stdout, 2, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ENGINE\tMODELO\tLÍNGUA\tN\tÚLTIMA")
	for erows.Next() {
		var eng, model, lang string
		var c, last int64
		_ = erows.Scan(&eng, &model, &lang, &c, &last)
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n", eng, model, lang, c, time.UnixMilli(last).UTC().Format(time.RFC3339))
	}
	tw.Flush()
}

func cmdTranscribeBacklog(ctx context.Context, cfg *config.Config, args []string) {
	fs := flag.NewFlagSet("transcribe-backlog", flag.ExitOnError)
	days := fs.Int("days", 60, "só mensagens dos últimos N dias (pelo timestamp da mensagem)")
	ready := fs.Bool("ready-only", false, "obrigatório: só média já descarregada (done); nunca pede redownload nem reenvio ao telemóvel")
	dry := fs.Bool("dry-run", false, "só conta, não cria jobs")
	fs.Parse(args)
	if !*ready {
		die("uso: wa-mcp transcribe-backlog --days 60 --ready-only [--dry-run]\n--ready-only é obrigatório: não se pedem redownloads nem reenvio ao telemóvel; expired/failed/not_available são ignorados")
	}
	if *days <= 0 || *days > 3650 {
		die("--days inválido")
	}
	db := openArchive(ctx, cfg)
	defer db.Close()
	r, err := transcribe.EnqueueBacklog(ctx, db, *days, time.Now(), *dry)
	if err != nil {
		die("%v", err)
	}
	mode := "aplicado"
	if *dry {
		mode = "dry-run"
	}
	fmt.Printf("transcribe-backlog %s days=%d ready_only=true\n", mode, r.Days)
	fmt.Printf("candidates=%d already_transcribed=%d already_queued=%d inserted=%d inserted_duration_s=%d (%.1f min)\n",
		r.Candidates, r.AlreadyTranscribed, r.AlreadyQueued, r.Inserted, r.DurationS, float64(r.DurationS)/60)
}

// cmdContactsStats mostra só contagens (nunca nomes nem números) do estado dos nomes de contacto.
func cmdContactsStats(ctx context.Context, cfg *config.Config) {
	db := openArchive(ctx, cfg)
	defer db.Close()
	q := func(s string) int64 {
		var n int64
		if err := db.QueryRowContext(ctx, s).Scan(&n); err != nil {
			die("%v", err)
		}
		return n
	}
	fmt.Println("identidades (excl. eu):", q(`SELECT count(*) FROM identities WHERE is_me=0`))
	fmt.Println("com nome de agenda:", q(`SELECT count(DISTINCT identity_id) FROM contact_names WHERE source='address_book'`))
	fmt.Println("  dos quais com LID conhecido (jid ou mapeamento LID↔PN):", q(`SELECT count(*) FROM (SELECT cn.identity_id FROM contact_names cn WHERE cn.source='address_book'
		AND (EXISTS (SELECT 1 FROM jids j WHERE j.identity_id=cn.identity_id AND j.kind='lid')
		  OR EXISTS (SELECT 1 FROM jids j JOIN lid_pn_map m ON m.pn_jid=j.jid WHERE j.identity_id=cn.identity_id)) GROUP BY cn.identity_id)`))
	fmt.Println("  dos quais sem LID conhecido:", q(`SELECT count(*) FROM (SELECT cn.identity_id FROM contact_names cn WHERE cn.source='address_book'
		AND NOT EXISTS (SELECT 1 FROM jids j WHERE j.identity_id=cn.identity_id AND j.kind='lid')
		AND NOT EXISTS (SELECT 1 FROM jids j JOIN lid_pn_map m ON m.pn_jid=j.jid WHERE j.identity_id=cn.identity_id) GROUP BY cn.identity_id)`))
	fmt.Println("com nome comercial:", q(`SELECT count(DISTINCT identity_id) FROM contact_names WHERE source='verified_business'`))
	fmt.Println("só com push name:", q(`SELECT count(*) FROM identities i WHERE i.is_me=0 AND EXISTS (SELECT 1 FROM contact_names WHERE identity_id=i.id AND source='push_name')
		AND NOT EXISTS (SELECT 1 FROM contact_names WHERE identity_id=i.id AND source IN ('address_book','verified_business'))`))
	fmt.Println("mapeamentos LID↔PN:", q(`SELECT count(*) FROM lid_pn_map`))
	var ts, v string
	_ = db.QueryRowContext(ctx, `SELECT value, strftime('%Y-%m-%d %H:%M:%S', updated_ts/1000, 'unixepoch') FROM sync_state WHERE key='contacts:hash'`).Scan(&v, &ts)
	fmt.Println("último snapshot gravado (UTC):", ts)
	var fs string
	_ = db.QueryRowContext(ctx, `SELECT strftime('%Y-%m-%d %H:%M:%S', updated_ts/1000, 'unixepoch') FROM sync_state WHERE key='contacts:fullsync_ms'`).Scan(&fs)
	if fs == "" {
		fs = "nunca"
	}
	fmt.Println("último full sync pedido (UTC):", fs)
}

// cmdRawStats: contagens (nunca conteúdo, nomes ou números) para diagnosticar mensagens em falta:
// mensagens por hora (recebidas vs. minhas, por origem) e eventos brutos por tipo.
func cmdRawStats(ctx context.Context, cfg *config.Config, args []string) {
	fs := flag.NewFlagSet("rawstats", flag.ExitOnError)
	hours := fs.Int("hours", 48, "janela em horas")
	chat := fs.String("chat", "", "JID de um chat: lista os eventos brutos recentes (tipo e horas, sem conteúdo)")
	mins := fs.Int("minutes", 90, "janela (minutos) da lista de eventos do chat")
	fs.Parse(args)
	db := openArchive(ctx, cfg)
	defer db.Close()
	since := time.Now().Add(-time.Duration(*hours) * time.Hour).UnixMilli()
	print := func(title, q string, cols int) {
		fmt.Println("##", title)
		rows, err := db.QueryContext(ctx, q, since)
		if err != nil {
			die("%v", err)
		}
		defer rows.Close()
		for rows.Next() {
			v := make([]any, cols)
			p := make([]any, cols)
			for i := range v {
				p[i] = &v[i]
			}
			_ = rows.Scan(p...)
			for i := range v {
				if i > 0 {
					fmt.Print("\t")
				}
				fmt.Print(v[i])
			}
			fmt.Println()
		}
	}
	print("mensagens por hora UTC: hora, from_me, origem, n", `SELECT strftime('%m-%d %H', ts/1000, 'unixepoch'), from_me, source, count(*) FROM messages WHERE ts>=? GROUP BY 1,2,3 ORDER BY 1,2,3`, 4)
	print("eventos brutos por hora de receção UTC: hora, tipo, n", `SELECT strftime('%m-%d %H', received_ts/1000, 'unixepoch'), kind, count(*) FROM raw_events WHERE received_ts>=? GROUP BY 1,2 ORDER BY 1,2`, 3)
	print("último from_me por origem: origem, ts UTC, n total", `SELECT source, strftime('%Y-%m-%d %H:%M:%S', max(ts)/1000, 'unixepoch'), count(*) FROM messages WHERE from_me=1 AND ?>=0 GROUP BY source`, 3)
	print("from_me por dia (todo o arquivo): dia, origem, n", `SELECT strftime('%m-%d', ts/1000, 'unixepoch'), source, count(*) FROM messages WHERE from_me=1 AND ts>=?-1209600000 GROUP BY 1,2 ORDER BY 1,2`, 3)
	print("process_error por tipo: tipo, n", `SELECT kind, count(*) FROM raw_events WHERE process_error IS NOT NULL AND received_ts>=? GROUP BY 1`, 2)
	if *chat != "" {
		fmt.Println("## eventos brutos do chat (últimos minutos): recebido UTC, evento UTC, tipo, erro?")
		rows, err := db.QueryContext(ctx, `SELECT strftime('%H:%M:%S', r.received_ts/1000, 'unixepoch'), COALESCE(strftime('%H:%M:%S', r.event_ts/1000, 'unixepoch'),'-'), r.kind,
			COALESCE(r.process_error,'') || ' processed=' || (r.processed_ts IS NOT NULL) || ' msgs=' || (SELECT count(*) FROM messages m WHERE m.raw_event_id=r.id)
			|| ' msg_by_waid=' || (SELECT count(*) FROM messages m WHERE r.wa_message_id IS NOT NULL AND m.wa_message_id=r.wa_message_id)
			FROM raw_events r WHERE r.chat_jid=? AND r.received_ts>=? ORDER BY r.id`, *chat, time.Now().Add(-time.Duration(*mins)*time.Minute).UnixMilli())
		if err != nil {
			die("%v", err)
		}
		defer rows.Close()
		for rows.Next() {
			var a, b, k, e string
			_ = rows.Scan(&a, &b, &k, &e)
			fmt.Printf("%s\t%s\t%s\t%s\n", a, b, k, e)
		}
	}
}
