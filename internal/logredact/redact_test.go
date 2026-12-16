package logredact

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

// Synthetic data (numbers from the example range, fictitious names).
func TestRedact(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		absent  []string
		present []string
	}{
		{
			in:      `Error decrypting message 3EB0A1B2C3D4E5F6071829 from 15550002345:12@lid in 120363000000008901-1600000000@g.us: no sender key for 15550002345_1:12 in 120363000000008901@g.us`,
			absent:  []string{"3EB0A1B2C3D4E5F6071829", "15550002345", "120363000000008901", "1600000000"},
			present: []string{"…1829", "…2345:12@lid", "…8901-…0000@g.us", "…2345_1:12"},
		},
		{
			in:      `Unavailable message 3EB0A1B2C3D4E5F60718 from 15555551234:3@s.whatsapp.net (type: "text")`,
			absent:  []string{"3EB0A1B2C3D4E5F60718", "15555551234", `"text"`},
			present: []string{"…0718 from …1234:3@s.whatsapp.net", "(type: [text len=4 h="},
		},
		{
			in:      `Got push name Fulano de Tal for 15555551234@s.whatsapp.net in history sync`,
			absent:  []string{"Fulano", "Tal", "15555551234"},
			present: []string{"Got push name [text len=13 h=", " for …1234@s.whatsapp.net"},
		},
		{
			in:      `Push name of 15555551234@s.whatsapp.net changed from Antigo Nome to Nome Novo, dispatching event`,
			absent:  []string{"Antigo", "Nome Novo"},
			present: []string{"changed from [text len=11 h=", " to [text len=9 h=", ", dispatching event"},
		},
		{
			in:      `Node handling took 6s for <message from="15555551234@s.whatsapp.net" notify="Fulano" id="3EB0AABBCCDDEEFF0011"><body>olá tudo bem?</body></message>`,
			absent:  []string{"15555551234", "Fulano", "3EB0AABBCCDDEEFF0011", "olá", "tudo bem"},
			present: []string{"<message from=[text len=", `><body>[text len=13 h=`, "</body></message>"},
		},
		{
			in:      `ligar para +55 11 95555-1234 amanhã`,
			absent:  []string{"95555"},
			present: []string{"+…1234"},
		},
		{
			// does not touch times, dates, counts, HTTP codes, sha256 hashes
			in:   `12:52:06.539 [wa/client WARN] em 2026-12-07 status=503 ms=12 sha256=e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855`,
			want: `12:52:06.539 [wa/client WARN] em 2026-12-07 status=503 ms=12 sha256=e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855`,
		},
	}
	for i, c := range cases {
		got := Redact(c.in)
		if c.want != "" && got != c.want {
			t.Errorf("%d: got %q want %q", i, got, c.want)
		}
		for _, a := range c.absent {
			if strings.Contains(got, a) {
				t.Errorf("%d: %q still contains %q", i, got, a)
			}
		}
		for _, p := range c.present {
			if !strings.Contains(got, p) {
				t.Errorf("%d: %q does not contain %q", i, got, p)
			}
		}
		if again := Redact(got); again != got {
			t.Errorf("%d: not idempotent: %q -> %q", i, got, again)
		}
	}
}

func TestHandlerMasksRecordAndAttrs(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(NewHandler(slog.NewJSONHandler(&buf, nil)))
	log.Info("evento de 15555551234@s.whatsapp.net",
		"err", errors.New("falha ao enviar para 15555559876@s.whatsapp.net"),
		"text", "mensagem secreta",
		"n", 3,
		slog.Group("g", "jid", "120363000000008901@g.us"))
	out := buf.String()
	for _, a := range []string{"15555551234", "15555559876", "mensagem secreta", "120363000000008901"} {
		if strings.Contains(out, a) {
			t.Errorf("log contains %q: %s", a, out)
		}
	}
	for _, p := range []string{"…1234@s.whatsapp.net", "…9876@s.whatsapp.net", `"text":"[text len=16 h=`, `"n":3`, "…8901@g.us"} {
		if !strings.Contains(out, p) {
			t.Errorf("log does not contain %q: %s", p, out)
		}
	}
}

func TestHandlerWithAttrs(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(NewHandler(slog.NewTextHandler(&buf, nil))).With("chat", "15555551234@lid")
	log.Log(context.Background(), slog.LevelWarn, "x")
	if strings.Contains(buf.String(), "15555551234") {
		t.Errorf("WithAttrs did not mask: %s", buf.String())
	}
}

func TestRedactProductionSamples(t *testing.T) {
	// Formats seen in production logs (synthetic values).
	for _, in := range []string{
		`19:29:39.653 [wa/client WARN] Error decrypting message 3EB0C1D2E3F4A5B6C7D8 from 10000000000370:63@lid in 120363000000000404-160000003533@g.us: failed to decrypt group message: no sender key for 10000000000370_1:63 in 120363000000000404-160000003533@g.us`,
		`13:56:43.286 [wa/client WARN] Unavailable message 3EB09EB9B9E9BBB9E9EF from 10000000001896:65@lid in 10000000001896@lid (type: "text")`,
	} {
		got := Redact(in)
		t.Logf("in : %s", in)
		t.Logf("out: %s", got)
		for _, bad := range []string{"3EB0C1D2E3F4A5B6C7D8", "3EB09EB9B9E9BBB9E9EF", "10000000000370", "10000000001896", "120363000000000404"} {
			if strings.Contains(got, bad) {
				t.Errorf("%q contains %q", got, bad)
			}
		}
	}
}
