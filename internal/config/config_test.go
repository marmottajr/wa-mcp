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
		t.Fatalf("default = %q, expected UTC (no hardcoded timezone)", c.Server.Timezone)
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
		t.Fatalf("env does not override: %v %q", err, c.Server.Timezone)
	}
	loc, err := c.Location()
	if err != nil {
		t.Fatal(err)
	}
	// the configured timezone is actually used when formatting (Sao_Paulo = UTC-3 in December)
	if got := time.Date(2026, 12, 5, 15, 0, 0, 0, time.UTC).In(loc).Format("15:04 -0700"); got != "12:00 -0300" {
		t.Fatalf("conversion = %s", got)
	}
}

func TestTimezoneInvalidRejected(t *testing.T) {
	t.Setenv("WA_MCP_TIMEZONE", "Marte/Olympus")
	if _, err := Load(""); err == nil || !strings.Contains(err.Error(), "server.timezone") {
		t.Fatalf("invalid timezone should fail with a clear message: %v", err)
	}
	t.Setenv("WA_MCP_TIMEZONE", "")
	p := write(t, "[server]\ntimezone = \"nao-existe\"\n")
	if _, err := Load(p); err == nil {
		t.Fatal("TOML with invalid timezone accepted")
	}
}

func TestAdminKeyFileDefaultAndEnv(t *testing.T) {
	t.Setenv("WA_MCP_ADMIN_KEY_FILE", "")
	c, _ := Load("")
	if c.Server.AdminKeyFile != "/run/secrets/admin_api_key" {
		t.Fatalf("default = %q", c.Server.AdminKeyFile)
	}
	t.Setenv("WA_MCP_ADMIN_KEY_FILE", "/tmp/outra")
	c, _ = Load("")
	if c.Server.AdminKeyFile != "/tmp/outra" {
		t.Fatal("env does not override")
	}
}

func TestReadSecretNeverShortOrMissing(t *testing.T) {
	c := Defaults()
	dir := t.TempDir()
	c.Paths.SecretsDir = dir
	if _, err := c.ReadSecret("nao-existe"); err == nil {
		t.Fatal("missing file accepted")
	}
	_ = os.WriteFile(filepath.Join(dir, "curta"), []byte("abc\n"), 0o600)
	if _, err := c.ReadSecret("curta"); err == nil {
		t.Fatal("short secret accepted")
	}
	_ = os.WriteFile(filepath.Join(dir, "ok"), []byte(strings.Repeat("a", 40)+"\n"), 0o600)
	b, err := c.ReadSecret("ok")
	if err != nil || len(b) != 40 {
		t.Fatalf("%v %d", err, len(b))
	}
}

// The send.require_new_recipient_confirm option never protected anything (there is no confirmation step).
// Setting it to true must fail loudly; false/absent is accepted.
func TestRemovedConfirmationOptionFailsLoud(t *testing.T) {
	t.Setenv("WA_MCP_TIMEZONE", "")
	if _, err := Load(write(t, "[send]\nrequire_new_recipient_confirm = true\n")); err == nil || !strings.Contains(err.Error(), "was removed") {
		t.Fatalf("true should fail with a clear message: %v", err)
	}
	if _, err := Load(write(t, "[send]\nrequire_new_recipient_confirm = false\n")); err != nil {
		t.Fatalf("false (old config) should still load: %v", err)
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
		t.Fatalf("[groups] defaults: %+v", c.Groups)
	}
	t.Setenv("WA_MCP_GROUPS_ENABLED", "false")
	if c, _ := Load(""); c.Groups.Enabled {
		t.Fatal("WA_MCP_GROUPS_ENABLED=false did not disable")
	}
	t.Setenv("WA_MCP_GROUPS_ENABLED", "")
	p := write(t, "[groups]\nmax_participants_per_call = 51\n")
	if _, err := Load(p); err == nil || !strings.Contains(err.Error(), "max_participants_per_call") {
		t.Fatalf("51 per call should fail: %v", err)
	}
	p = write(t, "[groups]\nmax_participants_per_call = 5\nops_per_hour = 7\n")
	if c, err := Load(p); err != nil || c.Groups.MaxParticipantsPerCall != 5 || c.Groups.OpsPerHour != 7 || c.Groups.OpsPerDay != 60 {
		t.Fatalf("[groups] from TOML: %+v %v", c.Groups, err)
	}
	// group photo limits
	for _, bad := range []string{"photo_per_hour = 0", "photo_per_hour = 61", "photo_per_day = 0", "photo_per_day = 501"} {
		if _, err := Load(write(t, "[groups]\n"+bad+"\n")); err == nil || !strings.Contains(err.Error(), "photo_per_") {
			t.Fatalf("%s should fail: %v", bad, err)
		}
	}
	if c, err := Load(write(t, "[groups]\nphoto_per_hour = 2\nphoto_per_day = 9\n")); err != nil || c.Groups.PhotoPerHour != 2 || c.Groups.PhotoPerDay != 9 {
		t.Fatalf("photo_* from TOML: %+v %v", c.Groups, err)
	}
}

func clearGeminiEnv(t *testing.T) {
	for _, k := range []string{"GEMINI_API_KEY", "WA_MCP_GEMINI_TRANSCRIBE_MODEL", "WA_MCP_GEMINI_LANGUAGE_CODES", "WA_MCP_GEMINI_CUSTOM_VOCABULARY",
		"WA_MCP_GEMINI_DIARIZATION", "WA_MCP_GEMINI_TIMEOUT", "WA_MCP_GEMINI_BASE_URL"} {
		t.Setenv(k, "")
	}
}

func TestGeminiDefaults(t *testing.T) {
	clearGeminiEnv(t) // compose passes the variables as empty: empty = default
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

func TestInternalListen(t *testing.T) {
	for _, k := range []string{"WA_MCP_TIMEZONE", "WA_MCP_INTERNAL_LISTEN", "WA_MCP_INTERNAL_ALLOWED_HOSTS"} {
		t.Setenv(k, "")
	}
	if c, err := Load(""); err != nil || c.Server.InternalListen != "" || c.Server.InternalAllowedHosts != nil {
		t.Fatalf("must be off by default: %v", err)
	}
	p := write(t, "[server]\ninternal_listen = \":8082\"\ninternal_allowed_hosts = [\"a\"]\n")
	if c, err := Load(p); err != nil || c.Server.InternalListen != ":8082" || strings.Join(c.Server.InternalAllowedHosts, ",") != "a" {
		t.Fatalf("TOML: %v", err)
	}
	for _, bad := range []string{"8082", ":0", ":x", ":70000", ":8080", "127.0.0.1:8081"} {
		if _, err := Load(write(t, "[server]\ninternal_listen = \""+bad+"\"\n")); err == nil || !strings.Contains(err.Error(), "internal_listen") {
			t.Fatalf("%q should fail: %v", bad, err)
		}
	}
	t.Setenv("WA_MCP_INTERNAL_LISTEN", ":9000")
	t.Setenv("WA_MCP_INTERNAL_ALLOWED_HOSTS", "b, c")
	if c, err := Load(p); err != nil || c.Server.InternalListen != ":9000" || strings.Join(c.Server.InternalAllowedHosts, ",") != "b,c" {
		t.Fatalf("env does not override: %v", err)
	}
}
