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

// cmdConnLog: connection history (connection_log): drops, reconnects, watchdog. No message content;
// long digit sequences (numbers/JIDs) are masked.
func cmdConnLog(ctx context.Context, cfg *config.Config, args []string) {
	fs := flag.NewFlagSet("connlog", flag.ExitOnError)
	n := fs.Int("n", 40, "lines (most recent)")
	days := fs.Int("days", 30, "window for the per-event summary")
	fs.Parse(args)
	db := openArchive(ctx, cfg)
	defer db.Close()
	loc, _ := cfg.Location()
	since := time.Now().AddDate(0, 0, -*days).UnixMilli()
	rows, err := db.QueryContext(ctx, `SELECT event, count(*), MAX(ts) FROM connection_log WHERE ts >= ? GROUP BY event ORDER BY 2 DESC`, since)
	if err != nil {
		die("%v", err)
	}
	fmt.Printf("summary of the last %d days:\n", *days)
	for rows.Next() {
		var ev string
		var c, last int64
		_ = rows.Scan(&ev, &c, &last)
		fmt.Printf("  %-26s %5d  last %s\n", ev, c, time.UnixMilli(last).In(loc).Format("2006-01-02 15:04:05 MST"))
	}
	rows.Close()
	var first int64
	_ = db.QueryRowContext(ctx, `SELECT COALESCE(MIN(ts),0) FROM connection_log`).Scan(&first)
	if first > 0 {
		fmt.Printf("connection_log since %s\n", time.UnixMilli(first).In(loc).Format("2006-01-02 15:04:05 MST"))
	}
	rows, err = db.QueryContext(ctx, `SELECT ts, event, COALESCE(detail,'') FROM connection_log ORDER BY id DESC LIMIT ?`, *n)
	if err != nil {
		die("%v", err)
	}
	defer rows.Close()
	tw := tabwriter.NewWriter(os.Stdout, 2, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "\nTS\tEVENT\tDETAIL")
	for rows.Next() {
		var ts int64
		var ev, d string
		_ = rows.Scan(&ts, &ev, &d)
		fmt.Fprintf(tw, "%s\t%s\t%s\n", time.UnixMilli(ts).In(loc).Format("2006-01-02 15:04:05"), ev, longDigits.ReplaceAllString(d, "…"))
	}
	tw.Flush()
}

// cmdTranscribeQueue: transcription queue status by state and priority (0 live, 1 requested, 2 backfill),
// with the age of the oldest pending job. No content.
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
	fmt.Fprintln(tw, "STATE\tPRIORITY\tN\tOLDEST\tMAX ATTEMPTS")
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
	// transcriptions stored per engine (gemini | whisper.cpp): confirms which provider is being used
	erows, err := db.QueryContext(ctx, `SELECT engine, COALESCE(model,''), COALESCE(language,''), count(*), MAX(created_ts) FROM media_text GROUP BY 1,2,3 ORDER BY 5 DESC`)
	if err != nil {
		die("%v", err)
	}
	defer erows.Close()
	fmt.Println()
	tw = tabwriter.NewWriter(os.Stdout, 2, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ENGINE\tMODEL\tLANGUAGE\tN\tLAST")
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
	days := fs.Int("days", 60, "only messages from the last N days (by message timestamp)")
	ready := fs.Bool("ready-only", false, "required: only media already downloaded (done); never requests a redownload or re-upload from the phone")
	dry := fs.Bool("dry-run", false, "only count, do not create jobs")
	fs.Parse(args)
	if !*ready {
		die("usage: wa-mcp transcribe-backlog --days 60 --ready-only [--dry-run]\n--ready-only is required: no redownloads or re-uploads are requested from the phone; expired/failed/not_available are ignored")
	}
	if *days <= 0 || *days > 3650 {
		die("invalid --days")
	}
	db := openArchive(ctx, cfg)
	defer db.Close()
	r, err := transcribe.EnqueueBacklog(ctx, db, *days, time.Now(), *dry)
	if err != nil {
		die("%v", err)
	}
	mode := "applied"
	if *dry {
		mode = "dry-run"
	}
	fmt.Printf("transcribe-backlog %s days=%d ready_only=true\n", mode, r.Days)
	fmt.Printf("candidates=%d already_transcribed=%d already_queued=%d inserted=%d inserted_duration_s=%d (%.1f min)\n",
		r.Candidates, r.AlreadyTranscribed, r.AlreadyQueued, r.Inserted, r.DurationS, float64(r.DurationS)/60)
}

// cmdContactsStats shows only counts (never names or numbers) of the contact-name state.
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
	fmt.Println("identities (excl. me):", q(`SELECT count(*) FROM identities WHERE is_me=0`))
	fmt.Println("with address-book name:", q(`SELECT count(DISTINCT identity_id) FROM contact_names WHERE source='address_book'`))
	fmt.Println("  of which with known LID (jid or LID↔PN mapping):", q(`SELECT count(*) FROM (SELECT cn.identity_id FROM contact_names cn WHERE cn.source='address_book'
		AND (EXISTS (SELECT 1 FROM jids j WHERE j.identity_id=cn.identity_id AND j.kind='lid')
		  OR EXISTS (SELECT 1 FROM jids j JOIN lid_pn_map m ON m.pn_jid=j.jid WHERE j.identity_id=cn.identity_id)) GROUP BY cn.identity_id)`))
	fmt.Println("  of which without known LID:", q(`SELECT count(*) FROM (SELECT cn.identity_id FROM contact_names cn WHERE cn.source='address_book'
		AND NOT EXISTS (SELECT 1 FROM jids j WHERE j.identity_id=cn.identity_id AND j.kind='lid')
		AND NOT EXISTS (SELECT 1 FROM jids j JOIN lid_pn_map m ON m.pn_jid=j.jid WHERE j.identity_id=cn.identity_id) GROUP BY cn.identity_id)`))
	fmt.Println("with business name:", q(`SELECT count(DISTINCT identity_id) FROM contact_names WHERE source='verified_business'`))
	fmt.Println("push name only:", q(`SELECT count(*) FROM identities i WHERE i.is_me=0 AND EXISTS (SELECT 1 FROM contact_names WHERE identity_id=i.id AND source='push_name')
		AND NOT EXISTS (SELECT 1 FROM contact_names WHERE identity_id=i.id AND source IN ('address_book','verified_business'))`))
	fmt.Println("LID↔PN mappings:", q(`SELECT count(*) FROM lid_pn_map`))
	var ts, v string
	_ = db.QueryRowContext(ctx, `SELECT value, strftime('%Y-%m-%d %H:%M:%S', updated_ts/1000, 'unixepoch') FROM sync_state WHERE key='contacts:hash'`).Scan(&v, &ts)
	fmt.Println("last snapshot saved (UTC):", ts)
	var fs string
	_ = db.QueryRowContext(ctx, `SELECT strftime('%Y-%m-%d %H:%M:%S', updated_ts/1000, 'unixepoch') FROM sync_state WHERE key='contacts:fullsync_ms'`).Scan(&fs)
	if fs == "" {
		fs = "never"
	}
	fmt.Println("last full sync requested (UTC):", fs)
}

// cmdRawStats: counts (never content, names or numbers) for diagnosing missing messages:
// messages per hour (received vs. mine, by source) and raw events by type.
func cmdRawStats(ctx context.Context, cfg *config.Config, args []string) {
	fs := flag.NewFlagSet("rawstats", flag.ExitOnError)
	hours := fs.Int("hours", 48, "window in hours")
	chat := fs.String("chat", "", "a chat JID: lists its recent raw events (type and time, no content)")
	mins := fs.Int("minutes", 90, "window (minutes) for the chat event list")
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
	print("messages per UTC hour: hour, from_me, source, n", `SELECT strftime('%m-%d %H', ts/1000, 'unixepoch'), from_me, source, count(*) FROM messages WHERE ts>=? GROUP BY 1,2,3 ORDER BY 1,2,3`, 4)
	print("raw events per UTC receive hour: hour, kind, n", `SELECT strftime('%m-%d %H', received_ts/1000, 'unixepoch'), kind, count(*) FROM raw_events WHERE received_ts>=? GROUP BY 1,2 ORDER BY 1,2`, 3)
	print("last from_me per source: source, ts UTC, n total", `SELECT source, strftime('%Y-%m-%d %H:%M:%S', max(ts)/1000, 'unixepoch'), count(*) FROM messages WHERE from_me=1 AND ?>=0 GROUP BY source`, 3)
	print("from_me per day (whole archive): day, source, n", `SELECT strftime('%m-%d', ts/1000, 'unixepoch'), source, count(*) FROM messages WHERE from_me=1 AND ts>=?-1209600000 GROUP BY 1,2 ORDER BY 1,2`, 3)
	print("process_error per kind: kind, n", `SELECT kind, count(*) FROM raw_events WHERE process_error IS NOT NULL AND received_ts>=? GROUP BY 1`, 2)
	if *chat != "" {
		fmt.Println("## raw events of the chat (last minutes): received UTC, event UTC, kind, error?")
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
