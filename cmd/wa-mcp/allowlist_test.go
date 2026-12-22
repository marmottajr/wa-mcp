package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"wa-mcp/internal/allowlist"
	"wa-mcp/internal/store/sqlite"
)

func TestAllowlistCLI(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "archive.db")
	db, err := sqlite.OpenArchive(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := sqlite.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, error) {
		var b bytes.Buffer
		err := runAllowlist(ctx, db, &b, args)
		return b.String(), err
	}
	ok := func(want string, args ...string) {
		t.Helper()
		if out, err := run(args...); err != nil || !strings.Contains(out, want) {
			t.Fatalf("%v: %q %v", args, out, err)
		}
	}
	// a second connection stands for the running server: it sees every change without a restart
	server, err := sqlite.OpenArchive(path)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	level := func(jid string) allowlist.Level {
		return (&allowlist.Engine{DB: server, Enabled: true}).Check(ctx, nil, jid).Level
	}
	const pn, grp = "15550000002@s.whatsapp.net", "120363000000000001@g.us"
	ok("level=read", "add", "+1 555 000-0002", "--label", "Example Friend") // default level
	if level(pn) != allowlist.Read {
		t.Fatal("not visible to the server")
	}
	ok("level=auto", "add", "--level", "auto", grp) // flags first
	ok(`level=auto label="Example Friend"`, "set", pn, "--level", "auto")
	if level(pn) != allowlist.Auto || level(grp) != allowlist.Auto {
		t.Fatal("set")
	}
	out, err := run("list")
	if err != nil || !strings.Contains(out, pn) || !strings.Contains(out, "group") || !strings.Contains(out, "Example Friend") || !strings.Contains(out, "UPDATED_AT") {
		t.Fatalf("list: %q %v", out, err)
	}
	ok("removed", "remove", "+15550000002")
	if level(pn) != allowlist.None {
		t.Fatal("remove")
	}
	for _, args := range [][]string{{}, {"nope"}, {"list", "x"}, {"add"}, {"add", grp}, {"add", "Example Friend"}, {"add", "+15550000003", "--level", "none"},
		{"add", "+15550000003", "extra"}, {"set", grp}, {"set", pn, "--level", "read"}, {"remove", pn}, {"remove", grp, "--level", "read"}} {
		if out, err := run(args...); err == nil {
			t.Errorf("%v accepted: %q", args, out)
		}
	}
	var n int
	_ = db.QueryRow(`SELECT COUNT(*) FROM allowlist_audit`).Scan(&n)
	if n != 4 {
		t.Fatalf("audit rows: %d", n)
	}
}
