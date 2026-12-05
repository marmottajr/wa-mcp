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
		t.Fatalf("guarda desligada deve passar: %v", err)
	}
	if err := (Config{Path: p, ID: "abc"}).Check(); err == nil {
		t.Fatal("sem sentinela deve falhar")
	}
	os.WriteFile(p, []byte("abc\n"), 0o600)
	if err := (Config{Path: p, ID: "abc"}).Check(); err != nil {
		t.Fatalf("sentinela certo: %v", err)
	}
	if err := (Config{Path: p, ID: "outro"}).Check(); err == nil {
		t.Fatal("ID diferente deve falhar")
	}
	if err := (Config{Path: p}).Check(); err == nil {
		t.Fatal("sem ID esperado deve falhar")
	}
}
