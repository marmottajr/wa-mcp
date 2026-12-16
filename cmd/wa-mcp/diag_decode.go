package main

import (
	"context"
	"flag"
	"fmt"
	"time"

	"github.com/klauspost/compress/zstd"

	"wa-mcp/internal/config"
	"wa-mcp/internal/heal"
	wm "wa-mcp/internal/wa/whatsmeow"
)

// cmdRawDecode: classifies (without printing content, names or numbers) a chat's raw "message" events:
// used to see why a received event did not become a message.
func cmdRawDecode(ctx context.Context, cfg *config.Config, args []string) {
	fs := flag.NewFlagSet("rawdecode", flag.ExitOnError)
	chat := fs.String("chat", "", "chat JID (required)")
	mins := fs.Int("minutes", 90, "window in minutes")
	fs.Parse(args)
	summary := *chat == ""
	tally := map[string]int{}
	db := openArchive(ctx, cfg)
	defer db.Close()
	var pn, lid string
	_ = db.QueryRowContext(ctx, `SELECT value FROM sync_state WHERE key='own_pn'`).Scan(&pn)
	_ = db.QueryRowContext(ctx, `SELECT value FROM sync_state WHERE key='own_lid'`).Scan(&lid)
	dec := &wm.Decoder{OwnPN: pn, OwnLID: lid}
	zd, _ := zstd.NewReader(nil)
	rows, err := db.QueryContext(ctx, `SELECT id, strftime('%H:%M:%S', received_ts/1000, 'unixepoch'), payload FROM raw_events WHERE kind='message' AND (?1='' OR chat_jid=?1) AND received_ts>=?2 ORDER BY id`,
		*chat, time.Now().Add(-time.Duration(*mins)*time.Minute).UnixMilli())
	if err != nil {
		die("%v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var at string
		var blob []byte
		_ = rows.Scan(&id, &at, &blob)
		b, err := zd.DecodeAll(blob, nil)
		if err != nil {
			fmt.Printf("%s raw=%d zstd error\n", at, id)
			continue
		}
		p, err := dec.DecodeLive(b)
		if err != nil {
			fmt.Printf("%s raw=%d decode error: %v\n", at, id, err)
			continue
		}
		kind := "none"
		switch {
		case p.Mut != nil:
			kind = "mutation:" + p.Mut.Kind
		case p.Msg != nil:
			kind = "msg:" + p.Msg.Type
		}
		fwd := false
		if p.Msg != nil {
			fwd = p.Msg.IsForwarded
		}
		if summary {
			tally[fmt.Sprintf("group=%v from_me=%v result=%s ignored=%q fields=%s", p.Info.IsGroup, p.Info.FromMe, kind, p.Ignored, wm.PresentFieldsOf(p.RawProto))]++
			continue
		}
		fmt.Printf("%s raw=%d from_me=%v group=%v device=%d result=%s ignored=%q forwarded=%v fields=%s\n", at, id, p.Info.FromMe, p.Info.IsGroup, p.Info.SenderDevice, kind, p.Ignored, fwd, wm.PresentFieldsOf(p.RawProto))
	}
	for k, n := range tally {
		fmt.Printf("%6d  %s\n", n, k)
	}
}

// cmdHealStats: how many «key only» messages still have no archived message (unhandled), counts only.
func cmdHealStats(ctx context.Context, cfg *config.Config) {
	db := openArchive(ctx, cfg)
	defer db.Close()
	var pn, lid string
	_ = db.QueryRowContext(ctx, `SELECT value FROM sync_state WHERE key='own_pn'`).Scan(&pn)
	_ = db.QueryRowContext(ctx, `SELECT value FROM sync_state WHERE key='own_lid'`).Scan(&lid)
	w := &heal.Worker{DB: db, Dec: &wm.Decoder{OwnPN: pn, OwnLID: lid}}
	os, err := w.Orphans(ctx)
	if err != nil {
		die("%v", err)
	}
	chats := map[string]bool{}
	mine := 0
	for _, o := range os {
		chats[o.ChatJID] = true
		if o.FromMe {
			mine++
		}
	}
	fmt.Println("messages still missing (unhandled, 14 days):", len(os), "in", len(chats), "chats; mine:", mine)
}
