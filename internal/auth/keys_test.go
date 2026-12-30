package auth

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"wa-mcp/internal/store/sqlite"
)

func newStore(t *testing.T) *Store {
	db, err := sqlite.OpenArchive(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sqlite.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &Store{DB: db, Pepper: []byte(strings.Repeat("p", 32))}
}

func TestKeyLifecycle(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	tok, k, err := s.Create(ctx, "agent-prod", []string{"read media send admin_read"}, 90)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok, "wamcp_k_") || len(tok) != len("wamcp_k_00000000_")+43 {
		t.Fatalf("formato %d", len(tok))
	}
	if _, err := s.Verify(ctx, tok, "1.2.3.4"); err != nil {
		t.Fatal(err)
	}
	// segredo errado
	bad := tok[:len(tok)-2] + "AA"
	if bad == tok {
		bad = tok[:len(tok)-2] + "BB"
	}
	if _, err := s.Verify(ctx, bad, ""); err == nil {
		t.Fatal("aceitou segredo errado")
	}
	if _, err := s.Verify(ctx, "lixo", ""); err == nil {
		t.Fatal("aceitou lixo")
	}
	// rotação com sobreposição: ambas válidas
	tok2, k2, err := s.Rotate(ctx, k.KeyID, 7*24*time.Hour, 90)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Verify(ctx, tok, ""); err != nil {
		t.Fatal("antiga devia valer na sobreposição")
	}
	if _, err := s.Verify(ctx, tok2, ""); err != nil {
		t.Fatal(err)
	}
	// após a sobreposição: antiga expira
	s.Now = func() time.Time { return time.Now().Add(8 * 24 * time.Hour) }
	if _, err := s.Verify(ctx, tok, ""); err == nil {
		t.Fatal("antiga devia ter expirado")
	}
	s.Now = nil
	// revogação imediata
	if err := s.Revoke(ctx, k2.KeyID, "teste"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Verify(ctx, tok2, ""); err == nil {
		t.Fatal("revogada aceite")
	}
	if _, _, err := s.Create(ctx, "x", []string{"root"}, 0); err == nil {
		t.Fatal("escopo inválido aceite")
	}
}

func TestFailLimiter(t *testing.T) {
	l := NewFailLimiter(10)
	for i := 0; i < 10; i++ {
		if l.Fail("ip") {
			t.Fatal("bloqueou cedo")
		}
	}
	if !l.Fail("ip") || !l.Blocked("ip") {
		t.Fatal("devia bloquear à 11.ª")
	}
	if l.Blocked("outro") {
		t.Fatal()
	}
}

func FuzzParseToken(f *testing.F) {
	f.Add("wamcp_k_7f3a9c2e_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	f.Add("")
	f.Add("wamcp_k__")
	f.Fuzz(func(t *testing.T, s string) {
		id, sec, err := ParseToken(s)
		if err == nil && (len(id) != 10 || len(sec) != 43) {
			t.Fatalf("aceitou formato inválido %q", s)
		}
	})
}

// Escopo `profile`: nunca vem com os outros; dá-se a uma chave existente sem trocar o token.
func TestSetScopesProfile(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	tok, k, err := s.Create(ctx, "agent-prod", []string{"read media send admin_read groups"}, 90)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := s.Verify(ctx, tok, "1.2.3.4"); v == nil || v.Has("profile") {
		t.Fatalf("profile só por ação explícita: %+v", v)
	}
	if _, err := s.SetScopes(ctx, k.KeyID, append(k.Scopes, "profile")); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.Verify(ctx, tok, "1.2.3.4"); v == nil || !v.Has("profile") || !v.Has("groups") || len(v.Scopes) != 6 {
		t.Fatalf("Verify depois de SetScopes: %+v", v)
	}
	for sc := range map[string]bool{"read": true, "media": true, "send": true, "admin_read": true, "groups": true, "profile": true} {
		if !ValidScopes[sc] {
			t.Fatalf("escopo %s em falta", sc)
		}
	}
}

// Escopo `groups`: dar a uma chave existente sem trocar o token (efeito imediato em Verify).
func TestSetScopesGroups(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	tok, k, err := s.Create(ctx, "agent-prod", []string{"read media send admin_read"}, 90)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := s.Verify(ctx, tok, "1.2.3.4"); v == nil || v.Has("groups") {
		t.Fatalf("chave nova não deve ter groups: %+v", v)
	}
	nk, err := s.SetScopes(ctx, k.KeyID, append(k.Scopes, "groups", "send"))
	if err != nil || !nk.Has("groups") || len(nk.Scopes) != 5 {
		t.Fatalf("SetScopes: %+v %v", nk, err)
	}
	if v, _ := s.Verify(ctx, tok, "1.2.3.4"); v == nil || !v.Has("groups") || !v.Has("send") {
		t.Fatalf("Verify depois de SetScopes: %+v", v)
	}
	if _, err := s.SetScopes(ctx, k.KeyID, []string{"tudo"}); err == nil {
		t.Fatal("escopo inválido aceite")
	}
	if _, err := s.SetScopes(ctx, k.KeyID, nil); err == nil {
		t.Fatal("lista vazia aceite")
	}
	if err := s.Revoke(ctx, k.KeyID, "teste"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetScopes(ctx, k.KeyID, []string{"read"}); err == nil {
		t.Fatal("SetScopes numa chave revogada")
	}
}
