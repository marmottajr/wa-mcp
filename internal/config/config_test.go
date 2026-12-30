package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, body string) string {
	p := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestTimezoneDefaultsToUTC(t *testing.T) {
	t.Setenv("WA_MCP_TIMEZONE", "")
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.Server.Timezone != "UTC" {
		t.Fatalf("omissão = %q, esperado UTC (sem fuso fixo no código)", c.Server.Timezone)
	}
	loc, _ := c.Location()
	if loc.String() != "UTC" {
		t.Fatal(loc)
	}
}

func TestTimezoneFromTOMLAndEnvOverride(t *testing.T) {
	t.Setenv("WA_MCP_TIMEZONE", "")
	p := write(t, "[server]\ntimezone = \"Europe/Lisbon\"\n")
	c, err := Load(p)
	if err != nil || c.Server.Timezone != "Europe/Lisbon" {
		t.Fatalf("%v %q", err, c.Server.Timezone)
	}
	t.Setenv("WA_MCP_TIMEZONE", "America/Sao_Paulo")
	c, err = Load(p)
	if err != nil || c.Server.Timezone != "America/Sao_Paulo" {
		t.Fatalf("env não sobrepõe: %v %q", err, c.Server.Timezone)
	}
	loc, err := c.Location()
	if err != nil {
		t.Fatal(err)
	}
	// o fuso configurado é de facto usado ao formatar (Sao_Paulo = UTC-3 em dezembro)
	if got := time.Date(2026, 12, 5, 15, 0, 0, 0, time.UTC).In(loc).Format("15:04 -0700"); got != "12:00 -0300" {
		t.Fatalf("conversão = %s", got)
	}
}

func TestTimezoneInvalidRejected(t *testing.T) {
	t.Setenv("WA_MCP_TIMEZONE", "Marte/Olympus")
	if _, err := Load(""); err == nil || !strings.Contains(err.Error(), "server.timezone") {
		t.Fatalf("fuso inválido devia falhar com mensagem clara: %v", err)
	}
	t.Setenv("WA_MCP_TIMEZONE", "")
	p := write(t, "[server]\ntimezone = \"nao-existe\"\n")
	if _, err := Load(p); err == nil {
		t.Fatal("TOML com fuso inválido aceite")
	}
}

func TestAdminKeyFileDefaultAndEnv(t *testing.T) {
	t.Setenv("WA_MCP_ADMIN_KEY_FILE", "")
	c, _ := Load("")
	if c.Server.AdminKeyFile != "/run/secrets/admin_api_key" {
		t.Fatalf("omissão = %q", c.Server.AdminKeyFile)
	}
	t.Setenv("WA_MCP_ADMIN_KEY_FILE", "/tmp/outra")
	c, _ = Load("")
	if c.Server.AdminKeyFile != "/tmp/outra" {
		t.Fatal("env não sobrepõe")
	}
}

func TestReadSecretNeverShortOrMissing(t *testing.T) {
	c := Defaults()
	dir := t.TempDir()
	c.Paths.SecretsDir = dir
	if _, err := c.ReadSecret("nao-existe"); err == nil {
		t.Fatal("ficheiro em falta aceite")
	}
	_ = os.WriteFile(filepath.Join(dir, "curta"), []byte("abc\n"), 0o600)
	if _, err := c.ReadSecret("curta"); err == nil {
		t.Fatal("segredo curto aceite")
	}
	_ = os.WriteFile(filepath.Join(dir, "ok"), []byte(strings.Repeat("a", 40)+"\n"), 0o600)
	b, err := c.ReadSecret("ok")
	if err != nil || len(b) != 40 {
		t.Fatalf("%v %d", err, len(b))
	}
}

// A opção send.require_new_recipient_confirm nunca protegeu nada (não existe passo de confirmação).
// Pedi-la como true tem de falhar alto; false/ausente é aceite.
func TestRemovedConfirmationOptionFailsLoud(t *testing.T) {
	t.Setenv("WA_MCP_TIMEZONE", "")
	if _, err := Load(write(t, "[send]\nrequire_new_recipient_confirm = true\n")); err == nil || !strings.Contains(err.Error(), "removida") {
		t.Fatalf("true devia falhar com mensagem clara: %v", err)
	}
	if _, err := Load(write(t, "[send]\nrequire_new_recipient_confirm = false\n")); err != nil {
		t.Fatalf("false (config antiga) devia continuar a carregar: %v", err)
	}
	if _, err := Load(write(t, "[send]\nenabled = true\n")); err != nil {
		t.Fatal(err)
	}
}

func TestSessionWatchdogDefaultsAndOverride(t *testing.T) {
	t.Setenv("WA_MCP_TIMEZONE", "")
	c, err := Load(write(t, "[server]\n"))
	if err != nil || c.Session.KeepAliveMaxFailS != 120 || c.Session.SilenceReconnectMin != 90 {
		t.Fatalf("%+v %v", c.Session, err)
	}
	c, err = Load(write(t, "[session]\nkeepalive_max_fail_s = 60\nsilence_reconnect_min = -1\n"))
	if err != nil || c.Session.KeepAliveMaxFailS != 60 || c.Session.SilenceReconnectMin != -1 {
		t.Fatalf("%+v %v", c.Session, err)
	}
}

func TestGroupsDefaultsEnvAndValidation(t *testing.T) {
	t.Setenv("WA_MCP_TIMEZONE", "")
	t.Setenv("WA_MCP_GROUPS_ENABLED", "")
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if !c.Groups.Enabled || c.Groups.MaxParticipantsPerCall != 20 || c.Groups.NewParticipantsPerDay != 10 || c.Groups.CreatePerDay != 3 ||
		c.Groups.PhotoPerHour != 5 || c.Groups.PhotoPerDay != 20 {
		t.Fatalf("omissões de [groups]: %+v", c.Groups)
	}
	t.Setenv("WA_MCP_GROUPS_ENABLED", "false")
	if c, _ := Load(""); c.Groups.Enabled {
		t.Fatal("WA_MCP_GROUPS_ENABLED=false não desligou")
	}
	t.Setenv("WA_MCP_GROUPS_ENABLED", "")
	p := write(t, "[groups]\nmax_participants_per_call = 51\n")
	if _, err := Load(p); err == nil || !strings.Contains(err.Error(), "max_participants_per_call") {
		t.Fatalf("51 por chamada devia falhar: %v", err)
	}
	p = write(t, "[groups]\nmax_participants_per_call = 5\nops_per_hour = 7\n")
	if c, err := Load(p); err != nil || c.Groups.MaxParticipantsPerCall != 5 || c.Groups.OpsPerHour != 7 || c.Groups.OpsPerDay != 60 {
		t.Fatalf("[groups] do TOML: %+v %v", c.Groups, err)
	}
	// limites da foto do grupo
	for _, bad := range []string{"photo_per_hour = 0", "photo_per_hour = 61", "photo_per_day = 0", "photo_per_day = 501"} {
		if _, err := Load(write(t, "[groups]\n"+bad+"\n")); err == nil || !strings.Contains(err.Error(), "photo_per_") {
			t.Fatalf("%s devia falhar: %v", bad, err)
		}
	}
	if c, err := Load(write(t, "[groups]\nphoto_per_hour = 2\nphoto_per_day = 9\n")); err != nil || c.Groups.PhotoPerHour != 2 || c.Groups.PhotoPerDay != 9 {
		t.Fatalf("photo_* do TOML: %+v %v", c.Groups, err)
	}
}

func clearGeminiEnv(t *testing.T) {
	for _, k := range []string{"GEMINI_API_KEY", "WA_MCP_GEMINI_TRANSCRIBE_MODEL", "WA_MCP_GEMINI_LANGUAGE_CODES", "WA_MCP_GEMINI_CUSTOM_VOCABULARY",
		"WA_MCP_GEMINI_DIARIZATION", "WA_MCP_GEMINI_TIMEOUT", "WA_MCP_GEMINI_BASE_URL", "WA_MCP_TRANSCRIBE_PRIMARY"} {
		t.Setenv(k, "")
	}
}

func TestGeminiDefaults(t *testing.T) {
	clearGeminiEnv(t) // o compose passa as variáveis vazias: vazio = omissão
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	g := c.Transcribe.Gemini
	if g.APIKey != "" || g.Model != "gemini-transcribe-1" || strings.Join(g.LanguageCodes, ",") != "pt-BR" || len(g.CustomVocabulary) != 0 ||
		!g.Diarization || g.TimeoutSec != 300 || g.BaseURL != "https://generativelanguage.googleapis.com/v1beta" {
		t.Fatalf("%+v", g)
	}
}

func TestGeminiEnv(t *testing.T) {
	clearGeminiEnv(t)
	t.Setenv("GEMINI_API_KEY", " test-key ")
	t.Setenv("WA_MCP_GEMINI_TRANSCRIBE_MODEL", "modelo-x")
	t.Setenv("WA_MCP_GEMINI_LANGUAGE_CODES", "pt-BR, en-US")
	t.Setenv("WA_MCP_GEMINI_CUSTOM_VOCABULARY", " Acme ,, Zentrix,Foobar , ")
	t.Setenv("WA_MCP_GEMINI_DIARIZATION", "false")
	t.Setenv("WA_MCP_GEMINI_TIMEOUT", "90s")
	t.Setenv("WA_MCP_GEMINI_BASE_URL", "http://127.0.0.1:9/v1beta")
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	g := c.Transcribe.Gemini
	if g.APIKey != "test-key" || g.Model != "modelo-x" || strings.Join(g.LanguageCodes, "|") != "pt-BR|en-US" ||
		strings.Join(g.CustomVocabulary, "|") != "Acme|Zentrix|Foobar" || g.Diarization || g.TimeoutSec != 90 || g.BaseURL != "http://127.0.0.1:9/v1beta" {
		t.Fatalf("%+v", g)
	}
	t.Setenv("WA_MCP_GEMINI_TIMEOUT", "120")
	t.Setenv("WA_MCP_GEMINI_LANGUAGE_CODES", "auto")
	c, _ = Load("")
	if c.Transcribe.Gemini.TimeoutSec != 120 || c.Transcribe.Gemini.LanguageCodes != nil {
		t.Fatalf("%+v", c.Transcribe.Gemini)
	}
}

func TestGeminiVocabularyLimit(t *testing.T) {
	clearGeminiEnv(t)
	terms := make([]string, 1005)
	for i := range terms {
		terms[i] = "T" + strings.Repeat("x", i%7)
	}
	t.Setenv("WA_MCP_GEMINI_CUSTOM_VOCABULARY", strings.Join(terms, ","))
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if n := len(c.Transcribe.Gemini.CustomVocabulary); n != 1000 || c.Transcribe.Gemini.VocabularyCut != 5 {
		t.Fatalf("%d %d", n, c.Transcribe.Gemini.VocabularyCut)
	}
}

func TestGeminiTOMLCannotSetKey(t *testing.T) {
	clearGeminiEnv(t)
	p := write(t, "[transcribe.gemini]\nmodel = \"m2\"\ncustom_vocabulary = [\" Acme \", \"\"]\n")
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Transcribe.Gemini.APIKey != "" || c.Transcribe.Gemini.Model != "m2" || strings.Join(c.Transcribe.Gemini.CustomVocabulary, "|") != "Acme" {
		t.Fatalf("%+v", c.Transcribe.Gemini)
	}
}

// Provedor principal: whisper por omissão, MESMO com GEMINI_API_KEY; gemini só com primary=gemini + chave.
func TestTranscribePrimarySelection(t *testing.T) {
	cases := []struct {
		name, toml, env, key string
		wantPrimary          string
		wantGemini, invalid  bool
	}{
		{"omissão sem chave", "", "", "", "whisper", false, false},
		{"omissão com chave", "", "", "test-key", "whisper", false, false},
		{"toml whisper com chave", "[transcribe]\nprimary = \"whisper\"\n", "", "test-key", "whisper", false, false},
		{"toml gemini com chave", "[transcribe]\nprimary = \"gemini\"\n", "", "test-key", "gemini", true, false},
		{"toml gemini sem chave", "[transcribe]\nprimary = \"gemini\"\n", "", "", "gemini", false, false},
		{"env gemini com chave", "", "gemini", "test-key", "gemini", true, false},
		{"env GEMINI maiúsculas", "", " GEMINI ", "test-key", "gemini", true, false},
		{"env whisper sobrepõe toml gemini", "[transcribe]\nprimary = \"gemini\"\n", "whisper", "test-key", "whisper", false, false},
		{"env gemini sobrepõe toml whisper", "[transcribe]\nprimary = \"whisper\"\n", "gemini", "test-key", "gemini", true, false},
		{"whisper.cpp aceite", "", "whisper.cpp", "test-key", "whisper", false, false},
		{"env inválido = whisper", "", "openai", "test-key", "whisper", false, true},
		{"toml inválido = whisper", "[transcribe]\nprimary = \"gemni\"\n", "", "test-key", "whisper", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearGeminiEnv(t)
			t.Setenv("GEMINI_API_KEY", tc.key)
			t.Setenv("WA_MCP_TRANSCRIBE_PRIMARY", tc.env)
			p := ""
			if tc.toml != "" {
				p = write(t, tc.toml)
			}
			c, err := Load(p)
			if err != nil {
				t.Fatal(err)
			}
			if c.Transcribe.Primary != tc.wantPrimary || c.UseGemini() != tc.wantGemini || c.Transcribe.PrimaryInvalid != tc.invalid {
				t.Fatalf("primary=%q useGemini=%v invalid=%v", c.Transcribe.Primary, c.UseGemini(), c.Transcribe.PrimaryInvalid)
			}
		})
	}
}

func TestTranscribeModelDefault(t *testing.T) {
	clearGeminiEnv(t)
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.Transcribe.Model != "ggml-large-v3-q5_0" {
		t.Fatalf("model = %q", c.Transcribe.Model)
	}
}

// Com primary=whisper, um base_url inválido do Gemini (não usado) não impede o arranque.
func TestGeminiBaseURLOnlyValidatedWhenUsed(t *testing.T) {
	clearGeminiEnv(t)
	t.Setenv("GEMINI_API_KEY", "test-key")
	t.Setenv("WA_MCP_GEMINI_BASE_URL", "ftp://x")
	if _, err := Load(""); err != nil {
		t.Fatalf("whisper: %v", err)
	}
	t.Setenv("WA_MCP_TRANSCRIBE_PRIMARY", "gemini")
	if _, err := Load(""); err == nil || !strings.Contains(err.Error(), "base_url") {
		t.Fatalf("gemini: %v", err)
	}
}

func TestTTSEnv(t *testing.T) {
	for _, k := range []string{"WA_MCP_TTS_URL", "WA_MCP_TTS_TOKEN_FILE", "WA_MCP_TTS_TIMEOUT_S"} {
		t.Setenv(k, "")
	}
	c, err := Load("")
	if err != nil || c.TTS.URL != "" || c.TTS.TokenFile != "" || c.TTS.TimeoutSec != 300 {
		t.Fatalf("omissão: %+v %v", c.TTS, err)
	}
	t.Setenv("WA_MCP_TTS_URL", " http://127.0.0.1:9/v1/tts ")
	t.Setenv("WA_MCP_TTS_TOKEN_FILE", "/run/secrets/tts_token")
	for in, want := range map[string]int{"600": 600, "0": 300, "-5": 300, "3601": 300, "abc": 300} {
		t.Setenv("WA_MCP_TTS_TIMEOUT_S", in)
		c, err := Load("")
		if err != nil || c.TTS.URL != "http://127.0.0.1:9/v1/tts" || c.TTS.TokenFile != "/run/secrets/tts_token" || c.TTS.TimeoutSec != want {
			t.Fatalf("%q: %+v %v", in, c.TTS, err)
		}
	}
}
