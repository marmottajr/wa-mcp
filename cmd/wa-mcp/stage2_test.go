package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"wa-mcp/internal/config"
	"wa-mcp/internal/transcribe"
)

func TestTranscribePrimary(t *testing.T) {
	const key = "sk-test-NAO-LOGAR"
	cases := []struct {
		name, primary, key string
		invalid            bool
		wantGemini         bool
		wantLog            []string
		wantLevel          string
	}{
		{"omissão sem chave", "whisper", "", false, false, []string{"transcrição: provedor whisper.cpp"}, "INFO"},
		{"whisper com chave: chave ignorada", "whisper", key, false, false, []string{"provedor whisper.cpp", "GEMINI_API_KEY definida mas ignorada"}, "INFO"},
		{"gemini com chave", "gemini", key, false, true, []string{"provedor gemini (fallback whisper.cpp)"}, "INFO"},
		{"gemini sem chave", "gemini", "", false, false, []string{"provedor whisper.cpp", "GEMINI_API_KEY vazia"}, "WARN"},
		{"inválido com chave", "whisper", key, true, false, []string{"valor inválido", "provedor whisper.cpp"}, "WARN"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Defaults()
			cfg.Transcribe.Primary, cfg.Transcribe.PrimaryInvalid, cfg.Transcribe.Gemini.APIKey = tc.primary, tc.invalid, tc.key
			var buf bytes.Buffer
			p := transcribePrimary(cfg, slog.New(slog.NewTextHandler(&buf, nil)))
			_, isGemini := p.(*transcribe.Gemini)
			if isGemini != tc.wantGemini || (!tc.wantGemini && p != nil) {
				t.Fatalf("provider = %#v", p)
			}
			out := buf.String()
			for _, w := range tc.wantLog {
				if !strings.Contains(out, w) {
					t.Errorf("log sem %q: %s", w, out)
				}
			}
			if !strings.Contains(out, "level="+tc.wantLevel) {
				t.Errorf("nível %s esperado: %s", tc.wantLevel, out)
			}
			if strings.Contains(out, key) {
				t.Fatalf("a chave apareceu no log: %s", out)
			}
		})
	}
}
