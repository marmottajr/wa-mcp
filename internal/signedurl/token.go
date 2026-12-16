// Package signedurl: HMAC-SHA256 tokens for /m/{token} (downloads) and /u/{id} (uploads) — §2.5.
// Format: base64url(json claims) "." base64url(hmac(key, claims_b64)).
package signedurl

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

var (
	ErrInvalid = errors.New("invalid token")
	ErrExpired = errors.New("token expired")
)

type Claims struct {
	Kind      string `json:"k"`            // "m" download | "u" upload
	KeyID     string `json:"kid"`          // API key that requested it
	Ref       string `json:"r"`            // sha256 (m) | upload_id (u)
	Exp       int64  `json:"e"`            // unix s
	Nonce     string `json:"n"`            // random
	SingleUse bool   `json:"s,omitempty"`  // single use (m)
	MaxBytes  int64  `json:"mb,omitempty"` // u
	MIME      string `json:"ct,omitempty"` // u
}

type Signer struct {
	Key []byte
	Now func() time.Time
}

func (s *Signer) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Signer) sig(p string) string {
	m := hmac.New(sha256.New, s.Key)
	m.Write([]byte(p))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (s *Signer) Sign(c Claims, ttl time.Duration) (string, time.Time, error) {
	if c.Nonce == "" {
		b := make([]byte, 9)
		if _, err := rand.Read(b); err != nil {
			return "", time.Time{}, err
		}
		c.Nonce = base64.RawURLEncoding.EncodeToString(b)
	}
	exp := s.now().Add(ttl)
	c.Exp = exp.Unix()
	j, _ := json.Marshal(c)
	p := base64.RawURLEncoding.EncodeToString(j)
	return p + "." + s.sig(p), exp, nil
}

// Verify checks the signature (constant time) and expiry.
func (s *Signer) Verify(tok, kind string) (*Claims, error) {
	if len(tok) > 1024 {
		return nil, ErrInvalid
	}
	p, sg, ok := strings.Cut(tok, ".")
	if !ok || p == "" || sg == "" {
		return nil, ErrInvalid
	}
	if !hmac.Equal([]byte(sg), []byte(s.sig(p))) {
		return nil, ErrInvalid
	}
	j, err := base64.RawURLEncoding.DecodeString(p)
	if err != nil {
		return nil, ErrInvalid
	}
	var c Claims
	if err := json.Unmarshal(j, &c); err != nil || c.Kind != kind || c.Ref == "" {
		return nil, ErrInvalid
	}
	if s.now().Unix() >= c.Exp {
		return nil, ErrExpired
	}
	return &c, nil
}

// ShortHash for logs: never log the whole token.
func ShortHash(tok string) string {
	h := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(h[:4])
}
