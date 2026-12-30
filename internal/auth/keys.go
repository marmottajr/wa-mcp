// Package auth implementa as chaves API (§4.2): formato wamcp_<key_id>_<segredo>,
// armazenamento só do HMAC(pepper, segredo), escopos, expiração, revogação e rotação.
package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ValidScopes: `groups` (gestão de grupos: adicionar/remover/promover/despromover, link de convite, criar,
// nome/descrição) é separado de `send` — as chaves existentes não o ganham sem uma ação explícita do dono
// (`wa-mcp key scopes <key_id> add groups`). `profile` (foto, nome e recado da própria conta) segue a mesma regra.
// Ver docs/DECISIONS.md.
var ValidScopes = map[string]bool{"read": true, "media": true, "send": true, "admin_read": true, "groups": true, "profile": true}

var ErrUnauthorized = errors.New("unauthorized")

type Key struct {
	KeyID      string
	Name       string
	Scopes     []string
	CreatedTS  int64
	ExpiresTS  sql.NullInt64
	RevokedTS  sql.NullInt64
	LastUsedTS sql.NullInt64
	ReplacedBy sql.NullString
}

func (k *Key) Has(scope string) bool {
	for _, s := range k.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

type Store struct {
	DB     *sql.DB
	Pepper []byte
	Now    func() time.Time
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Store) mac(secret string) []byte {
	m := hmac.New(sha256.New, s.Pepper)
	m.Write([]byte(secret))
	return m.Sum(nil)
}

// ParseToken separa key_id e segredo. Formato: wamcp_k_<8hex>_<43 base64url>.
func ParseToken(tok string) (keyID, secret string, err error) {
	if !strings.HasPrefix(tok, "wamcp_k_") || len(tok) > 128 {
		return "", "", ErrUnauthorized
	}
	rest := tok[len("wamcp_"):] // k_xxxxxxxx_secret
	if len(rest) < 11 || rest[10] != '_' {
		return "", "", ErrUnauthorized
	}
	keyID, secret = rest[:10], rest[11:]
	if _, err := hex.DecodeString(keyID[2:]); err != nil {
		return "", "", ErrUnauthorized
	}
	if b, err := base64.RawURLEncoding.DecodeString(secret); err != nil || len(b) != 32 {
		return "", "", ErrUnauthorized
	}
	return keyID, secret, nil
}

func normScopes(scopes []string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, sc := range scopes {
		for _, x := range strings.Fields(strings.ReplaceAll(sc, ",", " ")) {
			if !ValidScopes[x] {
				return nil, fmt.Errorf("escopo inválido %q", x)
			}
			if !seen[x] {
				seen[x] = true
				out = append(out, x)
			}
		}
	}
	if len(out) == 0 {
		return nil, errors.New("pelo menos um escopo")
	}
	return out, nil
}

// Create gera uma chave nova e devolve o token em claro (mostrado uma única vez).
func (s *Store) Create(ctx context.Context, name string, scopes []string, expiryDays int) (token string, k *Key, err error) {
	sc, err := normScopes(scopes)
	if err != nil {
		return "", nil, err
	}
	idb := make([]byte, 4)
	sec := make([]byte, 32)
	if _, err := rand.Read(idb); err != nil {
		return "", nil, err
	}
	if _, err := rand.Read(sec); err != nil {
		return "", nil, err
	}
	keyID := "k_" + hex.EncodeToString(idb)
	secret := base64.RawURLEncoding.EncodeToString(sec)
	now := s.now().UnixMilli()
	var exp any
	if expiryDays > 0 {
		exp = s.now().Add(time.Duration(expiryDays) * 24 * time.Hour).UnixMilli()
	}
	_, err = s.DB.ExecContext(ctx, `INSERT INTO api_keys(key_id,name,secret_hmac,scopes,created_ts,expires_ts) VALUES(?,?,?,?,?,?)`,
		keyID, name, s.mac(secret), strings.Join(sc, " "), now, exp)
	if err != nil {
		return "", nil, err
	}
	k, err = s.Get(ctx, keyID)
	return "wamcp_" + keyID + "_" + secret, k, err
}

func (s *Store) Get(ctx context.Context, keyID string) (*Key, error) {
	k := &Key{}
	var scopes string
	err := s.DB.QueryRowContext(ctx, `SELECT key_id,name,scopes,created_ts,expires_ts,revoked_ts,last_used_ts,replaced_by FROM api_keys WHERE key_id=?`, keyID).
		Scan(&k.KeyID, &k.Name, &scopes, &k.CreatedTS, &k.ExpiresTS, &k.RevokedTS, &k.LastUsedTS, &k.ReplacedBy)
	if err != nil {
		return nil, err
	}
	k.Scopes = strings.Fields(scopes)
	return k, nil
}

// Verify valida um token Bearer. Lê sempre o banco (sem cache) → revogação imediata.
func (s *Store) Verify(ctx context.Context, tok, ip string) (*Key, error) {
	keyID, secret, err := ParseToken(tok)
	if err != nil {
		return nil, ErrUnauthorized
	}
	var stored []byte
	var scopes string
	var exp, nbf, rev sql.NullInt64
	err = s.DB.QueryRowContext(ctx, `SELECT secret_hmac,scopes,expires_ts,not_before_ts,revoked_ts FROM api_keys WHERE key_id=?`, keyID).
		Scan(&stored, &scopes, &exp, &nbf, &rev)
	if err != nil {
		s.mac(secret) // tempo semelhante para key_id inexistente
		return nil, ErrUnauthorized
	}
	if !hmac.Equal(stored, s.mac(secret)) {
		return nil, ErrUnauthorized
	}
	now := s.now().UnixMilli()
	if rev.Valid || (exp.Valid && now >= exp.Int64) || (nbf.Valid && now < nbf.Int64) {
		return nil, ErrUnauthorized
	}
	_, _ = s.DB.ExecContext(ctx, `UPDATE api_keys SET last_used_ts=?, last_used_ip=? WHERE key_id=?`, now, ip, keyID)
	return &Key{KeyID: keyID, Scopes: strings.Fields(scopes)}, nil
}

// SetScopes substitui os escopos de uma chave ativa. Efeito imediato (Verify lê sempre o banco);
// o token não muda. Usado por `wa-mcp key scopes`.
func (s *Store) SetScopes(ctx context.Context, keyID string, scopes []string) (*Key, error) {
	sc, err := normScopes(scopes)
	if err != nil {
		return nil, err
	}
	r, err := s.DB.ExecContext(ctx, `UPDATE api_keys SET scopes=? WHERE key_id=? AND revoked_ts IS NULL`, strings.Join(sc, " "), keyID)
	if err != nil {
		return nil, err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return nil, fmt.Errorf("chave %s inexistente ou revogada", keyID)
	}
	return s.Get(ctx, keyID)
}

func (s *Store) Revoke(ctx context.Context, keyID, reason string) error {
	r, err := s.DB.ExecContext(ctx, `UPDATE api_keys SET revoked_ts=?, revoked_reason=? WHERE key_id=? AND revoked_ts IS NULL`, s.now().UnixMilli(), reason, keyID)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return fmt.Errorf("chave %s inexistente ou já revogada", keyID)
	}
	return nil
}

// Rotate cria uma chave nova com os mesmos escopos/nome e põe a antiga a expirar em overlap.
func (s *Store) Rotate(ctx context.Context, oldKeyID string, overlap time.Duration, expiryDays int) (string, *Key, error) {
	old, err := s.Get(ctx, oldKeyID)
	if err != nil {
		return "", nil, fmt.Errorf("chave %s: %w", oldKeyID, err)
	}
	if old.RevokedTS.Valid {
		return "", nil, fmt.Errorf("chave %s já revogada", oldKeyID)
	}
	tok, nk, err := s.Create(ctx, old.Name, old.Scopes, expiryDays)
	if err != nil {
		return "", nil, err
	}
	exp := s.now().Add(overlap).UnixMilli()
	_, err = s.DB.ExecContext(ctx, `UPDATE api_keys SET replaced_by=?, expires_ts=MIN(COALESCE(expires_ts, ?), ?) WHERE key_id=?`, nk.KeyID, exp, exp, oldKeyID)
	return tok, nk, err
}

func (s *Store) List(ctx context.Context) ([]Key, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT key_id,name,scopes,created_ts,expires_ts,revoked_ts,last_used_ts,replaced_by FROM api_keys ORDER BY created_ts`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Key
	for rows.Next() {
		var k Key
		var scopes string
		if err := rows.Scan(&k.KeyID, &k.Name, &scopes, &k.CreatedTS, &k.ExpiresTS, &k.RevokedTS, &k.LastUsedTS, &k.ReplacedBy); err != nil {
			return nil, err
		}
		k.Scopes = strings.Fields(scopes)
		out = append(out, k)
	}
	return out, rows.Err()
}
