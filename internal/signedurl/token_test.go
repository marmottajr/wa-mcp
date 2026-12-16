package signedurl

import (
	"strings"
	"testing"
	"time"
)

func TestSignVerify(t *testing.T) {
	s := &Signer{Key: []byte(strings.Repeat("k", 32))}
	tok, _, err := s.Sign(Claims{Kind: "m", KeyID: "k_1", Ref: "abc"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if c, err := s.Verify(tok, "m"); err != nil || c.Ref != "abc" {
		t.Fatal(err)
	}
	if _, err := s.Verify(tok, "u"); err == nil {
		t.Fatal("wrong type accepted")
	}
	// tampered
	b := []byte(tok)
	b[3] ^= 1
	if _, err := s.Verify(string(b), "m"); err == nil {
		t.Fatal("tampered token accepted")
	}
	// expired
	s.Now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	if _, err := s.Verify(tok, "m"); err != ErrExpired {
		t.Fatalf("expected expired: %v", err)
	}
	// different key
	o := &Signer{Key: []byte(strings.Repeat("x", 32))}
	if _, err := o.Verify(tok, "m"); err == nil {
		t.Fatal("different key accepted")
	}
}

func FuzzVerify(f *testing.F) {
	s := &Signer{Key: []byte(strings.Repeat("k", 32))}
	tok, _, _ := s.Sign(Claims{Kind: "m", Ref: "x"}, time.Hour)
	f.Add(tok)
	f.Add("a.b")
	f.Add("")
	f.Fuzz(func(t *testing.T, in string) {
		c, err := s.Verify(in, "m")
		if err == nil && in != tok && c.Ref != "x" {
			// only tokens signed by us may pass
			t.Fatalf("accepted %q", in)
		}
	})
}
