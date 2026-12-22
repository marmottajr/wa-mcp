package main

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"

	"wa-mcp/internal/config"
)

// Bad arguments and files fail before any request is written (the control directory does not even exist).
func TestProfilePhotoCLIRejects(t *testing.T) {
	cfg := config.Defaults()
	dir := t.TempDir()
	cfg.Paths.PairDir, cfg.Paths.UploadsDir = filepath.Join(dir, "pair"), dir
	for _, args := range [][]string{{}, {"set"}, {"get", "x"}, {"remove"}, {"set", "a", "b"}, {"set", "/etc/passwd"}, {"set", filepath.Join(dir, "missing.jpg")}} {
		var out bytes.Buffer
		if err := runProfilePhoto(context.Background(), cfg, &out, args); err == nil || out.Len() != 0 {
			t.Errorf("%v: err=%v out=%q", args, err, out.String())
		}
	}
	// a failed request prints the JSON result AND returns an error (nonzero exit code)
	var out bytes.Buffer
	if err := runProfilePhoto(context.Background(), cfg, &out, []string{"get"}); err == nil || out.String() != "{\"ok\":false,\"error\":\"control_dir_not_writable\"}\n" {
		t.Errorf("err=%v out=%q", err, out.String())
	}
}
