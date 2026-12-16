package guard

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCheck(t *testing.T) {
	d := t.TempDir()
	p := filepath.Join(d, ".wa-mcp-volume")
	if err := (Config{}).Check(); err != nil {
		t.Fatalf("disabled guard should pass: %v", err)
	}
	if err := (Config{Path: p, ID: "abc"}).Check(); err == nil {
		t.Fatal("missing sentinel should fail")
	}
	os.WriteFile(p, []byte("abc\n"), 0o600)
	if err := (Config{Path: p, ID: "abc"}).Check(); err != nil {
		t.Fatalf("correct sentinel: %v", err)
	}
	if err := (Config{Path: p, ID: "outro"}).Check(); err == nil {
		t.Fatal("different ID should fail")
	}
	if err := (Config{Path: p}).Check(); err == nil {
		t.Fatal("no expected ID should fail")
	}
}
