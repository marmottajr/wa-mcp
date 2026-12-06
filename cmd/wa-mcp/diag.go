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
}
