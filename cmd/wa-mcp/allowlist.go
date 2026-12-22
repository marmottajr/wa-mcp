package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"wa-mcp/internal/allowlist"
	"wa-mcp/internal/config"
)

// newAllowlist builds the engine shared by ingestion, transcription, webhook, sending and the MCP tools.
// own is nil in stub mode (the engine then uses the number stored in sync_state).
func newAllowlist(cfg *config.Config, db *sql.DB, own func() (string, string)) *allowlist.Engine {
	return &allowlist.Engine{DB: db, Enabled: cfg.Allowlist.Enabled, TTL: time.Duration(cfg.Allowlist.ApprovalTTLHours) * time.Hour, Own: own}
}

const allowlistUsage = `usage: wa-mcp allowlist add    <+phone|group_jid> [--level read|auto] [--label "..."]   (default level: read)
       wa-mcp allowlist set    <+phone|group_jid> --level read|auto [--label "..."]
       wa-mcp allowlist remove <+phone|group_jid>
       wa-mcp allowlist list`

// cmdAllowlist manages the chat allowlist in archive.db. Effective immediately, no restart. The full number is printed
// on purpose: this is the owner's local terminal and the entry has to be verifiable.
func cmdAllowlist(ctx context.Context, cfg *config.Config, args []string) {
	db := openArchive(ctx, cfg)
	defer db.Close()
	if err := runAllowlist(ctx, db, os.Stdout, args); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		db.Close()
		os.Exit(1)
	}
	if !cfg.Allowlist.Enabled {
		fmt.Fprintln(os.Stderr, "note: [allowlist] enabled = false, so the list is stored but not enforced")
	}
}

func runAllowlist(ctx context.Context, db *sql.DB, out io.Writer, args []string) error {
	usage := errors.New(allowlistUsage)
	if len(args) == 0 {
		return usage
	}
	action, args := args[0], args[1:]
	if action == "list" {
		if len(args) != 0 {
			return usage
		}
		list, err := allowlist.List(ctx, db)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(out, 2, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "JID\tKIND\tLEVEL\tLABEL\tUPDATED_AT")
		for _, e := range list {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", e.JID, e.Kind, e.Level, e.Label, time.UnixMilli(e.UpdatedTS).UTC().Format(time.RFC3339))
		}
		return tw.Flush()
	}
	if action != "add" && action != "set" && action != "remove" {
		return usage
	}
	// the target may come before or after the flags
	var target string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		target, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("allowlist "+action, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var level, label string
	if action != "remove" {
		def := ""
		if action == "add" {
			def = string(allowlist.Read)
		}
		fs.StringVar(&level, "level", def, "")
		fs.StringVar(&label, "label", "", "")
	}
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w\n%s", err, allowlistUsage)
	}
	rest := fs.Args()
	if target == "" && len(rest) > 0 {
		target, rest = rest[0], rest[1:]
	}
	if target == "" || len(rest) > 0 {
		return usage
	}
	show := func(verb string, list ...allowlist.Entry) {
		for _, e := range list {
			fmt.Fprintf(out, "%s %s (%s) level=%s label=%q\n", verb, e.JID, e.Kind, e.Level, e.Label)
		}
	}
	if action == "remove" {
		list, err := allowlist.Remove(ctx, db, target)
		if err != nil {
			return err
		}
		show("removed", list...)
		return nil
	}
	lv, err := allowlist.ParseLevel(level)
	if err != nil {
		return err
	}
	if action == "add" {
		e, err := allowlist.Add(ctx, db, target, lv, label)
		if err != nil {
			return err
		}
		show("added", e)
		return nil
	}
	var newLabel *string
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "label" {
			newLabel = &label
		}
	})
	list, err := allowlist.Set(ctx, db, target, lv, newLabel)
	if err != nil {
		return err
	}
	show("updated", list...)
	return nil
}
