// Package config carrega config.toml + segredos (ficheiros /run/secrets) + overrides por env.
// Nenhum segredo é lido de variáveis de ambiente: o env só aponta para FICHEIROS de segredo.
// Exceção única: GEMINI_API_KEY (transcrição opcional pelo Gemini), que vem do .env de runtime fora do git
// e só fica em memória (toml:"-": nunca vem do config.toml; nunca é logada).
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // fusos embebidos: não depende do tzdata do sistema/imagem

	"github.com/BurntSushi/toml"
)

type Config struct {
	Server struct {
		Listen          string   `toml:"listen"`
		AdminListen     string   `toml:"admin_listen"`
		AdminKeyFile    string   `toml:"admin_key_file"` // override: WA_MCP_ADMIN_KEY_FILE; Bearer da porta de administração
		PublicBaseURL   string   `toml:"public_base_url"`
		Timezone        string   `toml:"timezone"`
		TrustedProxyHdr string   `toml:"trusted_proxy_hdr"`
		RequireProxy    bool     `toml:"require_proxy"`
		AllowedHosts    []string `toml:"allowed_hosts"`
	} `toml:"server"`
	Session struct {
		KeepAliveMaxFailS   int `toml:"keepalive_max_fail_s"`  // keepalives sem resposta há > N s → reconexão forçada (omissão 120)
		SilenceReconnectMin int `toml:"silence_reconnect_min"` // ligado mas sem nenhum evento há > N min → reconexão forçada (omissão 90; -1 desliga)
	} `toml:"session"`
	Paths struct {
		DBDir      string `toml:"db_dir"`
		MediaDir   string `toml:"media_dir"`
		RawDir     string `toml:"raw_dir"`
		SnapDir    string `toml:"snapshots_dir"`
		UploadsDir string `toml:"uploads_dir"`
		SecretsDir string `toml:"secrets_dir"`
		PairDir    string `toml:"pair_dir"`
	} `toml:"paths"`
	MCP struct {
		InlineMaxBytes       int64 `toml:"inline_max_bytes"`
		InlineMaxUploadBytes int64 `toml:"inline_max_upload_bytes"`
		AllowRemotePairing   bool  `toml:"allow_remote_pairing"`
		SignedURLTTLDefault  int   `toml:"signed_url_ttl_default"`
		SignedURLTTLMax      int   `toml:"signed_url_ttl_max"`
	} `toml:"mcp"`
	Auth struct {
		KeyDefaultExpiryDays int `toml:"key_default_expiry_days"`
		WarnBeforeExpiryDays int `toml:"warn_before_expiry_days"`
		MaxFailedPerIP10Min  int `toml:"max_failed_per_ip_10min"`
		RotateOverlapDays    int `toml:"rotate_overlap_days"`
		RequestsPerMinPerKey int `toml:"requests_per_min_per_key"`
	} `toml:"auth"`
	Archive struct {
		Status       bool   `toml:"status"`
		Newsletters  bool   `toml:"newsletters"`
		Ephemeral    bool   `toml:"ephemeral"`
		ViewOnce     bool   `toml:"view_once"`
		Revoked      bool   `toml:"revoked"`
		HistoryDepth string `toml:"history_depth"`
	} `toml:"archive"`
	WA struct {
		DeviceName      string `toml:"device_name"`
		PlatformType    string `toml:"platform_type"` // "DESKTOP" | "CHROME" | ...
		RequireFullSync bool   `toml:"require_full_sync"`
		QRTimeoutSec    int    `toml:"qr_timeout_s"`
	} `toml:"wa"`
	Send struct {
		Enabled          bool     `toml:"enabled"`
		MinGapMS         int      `toml:"min_gap_ms"`
		JitterMS         int      `toml:"jitter_ms"`
		PerChatPerMin    int      `toml:"per_chat_per_min"`
		PerChatPerHour   int      `toml:"per_chat_per_hour"`
		GlobalPerHour    int      `toml:"global_per_hour"`
		GlobalPerDay     int      `toml:"global_per_day"`
		MaxTextChars     int      `toml:"max_text_chars"`
		AllowedChatTypes []string `toml:"allowed_chat_types"`
		ExemptSelfChat   bool     `toml:"exempt_self_chat"`
		ExemptChats      []string `toml:"exempt_chats"` // override: WA_MCP_SEND_EXEMPT_CHATS
	} `toml:"send"`
	// Gestão de grupos (escopo `groups`). Exige também send.enabled. Limites próprios (não gastam a quota de mensagens).
	Groups struct {
		Enabled                bool `toml:"enabled"` // override: WA_MCP_GROUPS_ENABLED
		MaxParticipantsPerCall int  `toml:"max_participants_per_call"`
		OpsPerHour             int  `toml:"ops_per_hour"`
		OpsPerDay              int  `toml:"ops_per_day"`
		ParticipantsPerHour    int  `toml:"participants_per_hour"`
		ParticipantsPerDay     int  `toml:"participants_per_day"`
		NewParticipantsPerDay  int  `toml:"new_participants_per_day"`
		InviteLinkPerHour      int  `toml:"invite_link_per_hour"`
		CreatePerDay           int  `toml:"create_per_day"`
		PhotoPerHour           int  `toml:"photo_per_hour"` // group_set_photo + group_remove_photo
		PhotoPerDay            int  `toml:"photo_per_day"`
	} `toml:"groups"`
	// Per-installation chat allowlist (docs/ALLOWLIST.md). Off by default; entries live in archive.db (CLI only).
	Allowlist struct {
		Enabled          bool `toml:"enabled"`            // override: WA_MCP_ALLOWLIST_ENABLED
		ApprovalTTLHours int  `toml:"approval_ttl_hours"` // override: WA_MCP_ALLOWLIST_APPROVAL_TTL_HOURS; 1..168
	} `toml:"allowlist"`
	Webhook struct {
		Enabled       bool     `toml:"enabled"`
		URL           string   `toml:"url"`         // override: WA_MCP_WEBHOOK_URL
		SecretFile    string   `toml:"secret_file"` // override: WA_MCP_WEBHOOK_SECRET_FILE
		Types         []string `toml:"types"`       // override: WA_MCP_WEBHOOK_TYPES (csv)
		IncludeFromMe bool     `toml:"include_from_me"`
		MaxAttempts   int      `toml:"max_attempts"`
		TimeoutSec    int      `toml:"timeout_s"`
		// StripeSignature adds the X-Webhook-Signature header. override: WA_MCP_WEBHOOK_STRIPE_SIGNATURE
		StripeSignature bool `toml:"stripe_signature"`
	} `toml:"webhook"`
	Transcribe struct {
		Enabled     bool   `toml:"enabled"`
		Engine      string `toml:"engine"`   // whisper.cpp
		URL         string `toml:"url"`      // http://whisper:8080/inference
		Model       string `toml:"model"`    // ggml-large-v3-q5_0 (só rótulo gravado em media_text/transcription_jobs)
		Language    string `toml:"language"` // pt
		MaxAttempts int    `toml:"max_attempts"`
		Concurrency int    `toml:"concurrency"` // workers em paralelo; omissão 1 (folga de CPU)
		// Primary: provedor principal, "whisper" (omissão) ou "gemini". Env WA_MCP_TRANSCRIBE_PRIMARY sobrepõe.
		// Valor inválido: fica "whisper" e PrimaryInvalid = true (aviso no log de arranque, sem o valor).
		Primary        string `toml:"primary"`
		PrimaryInvalid bool   `toml:"-"`
		// Gemini Transcribe: provedor principal opcional com fallback para o whisper.cpp. Usado só com
		// primary = "gemini" E GEMINI_API_KEY definida (ver UseGemini).
		Gemini struct {
			APIKey           string   `toml:"-"`                 // só env GEMINI_API_KEY; vazia = desligado
			Model            string   `toml:"model"`             // WA_MCP_GEMINI_TRANSCRIBE_MODEL; gemini-transcribe-1
			LanguageCodes    []string `toml:"language_codes"`    // WA_MCP_GEMINI_LANGUAGE_CODES (csv; "auto" = deteção); ["pt-BR"]
			CustomVocabulary []string `toml:"custom_vocabulary"` // WA_MCP_GEMINI_CUSTOM_VOCABULARY (csv); vazio; máx. 1000
			Diarization      bool     `toml:"diarization"`       // WA_MCP_GEMINI_DIARIZATION; true (só áudios ≤ 15 min)
			TimeoutSec       int      `toml:"timeout_s"`         // WA_MCP_GEMINI_TIMEOUT (s ou duração Go); 300
			BaseURL          string   `toml:"base_url"`          // WA_MCP_GEMINI_BASE_URL; https://generativelanguage.googleapis.com/v1beta
			VocabularyCut    int      `toml:"-"`                 // termos descartados acima do limite (para o log de arranque)
		} `toml:"gemini"`
	} `toml:"transcribe"`
}

func Defaults() *Config {
	c := &Config{}
	c.Server.Listen = ":8080"
	c.Server.AdminListen = ":8081"
	c.Server.AdminKeyFile = "/run/secrets/admin_api_key"
	c.Server.Timezone = "UTC" // IANA; sem fuso fixo no código (config.toml [server] timezone ou WA_MCP_TIMEZONE)
	c.Server.TrustedProxyHdr = "CF-Connecting-IP"
	c.Paths.DBDir = "/data/db"
	c.Paths.MediaDir = "/data/media"
	c.Paths.RawDir = "/data/raw"
	c.Paths.SnapDir = "/data/snapshots"
	c.Paths.UploadsDir = "/data/uploads"
	c.Paths.SecretsDir = "/run/secrets"
	c.Paths.PairDir = "/data/pair"
	c.MCP.InlineMaxBytes = 512 << 10
	c.MCP.InlineMaxUploadBytes = 2 << 20
	c.MCP.SignedURLTTLDefault = 900
	c.MCP.SignedURLTTLMax = 3600
	c.Auth.KeyDefaultExpiryDays = 90
	c.Auth.WarnBeforeExpiryDays = 14
	c.Auth.MaxFailedPerIP10Min = 10
	c.Auth.RotateOverlapDays = 7
	c.Auth.RequestsPerMinPerKey = 120
	c.Archive.Ephemeral, c.Archive.ViewOnce, c.Archive.Revoked = true, true, true
	c.Archive.HistoryDepth = "max"
	c.WA.DeviceName = "wa-mcp (arquivo)"
	c.WA.PlatformType = "DESKTOP"
	c.WA.RequireFullSync = true
	c.WA.QRTimeoutSec = 600
	c.Send.MinGapMS, c.Send.JitterMS = 3000, 2000
	c.Send.PerChatPerMin, c.Send.PerChatPerHour = 6, 60
	c.Send.GlobalPerHour, c.Send.GlobalPerDay = 40, 250
	c.Send.MaxTextChars = 4096
	c.Send.AllowedChatTypes = []string{"dm", "group"}
	c.Send.ExemptSelfChat = true
	c.Groups.Enabled = true // só chaves com o escopo `groups` (nenhuma por omissão) chegam às ferramentas
	c.Groups.MaxParticipantsPerCall = 20
	c.Groups.OpsPerHour, c.Groups.OpsPerDay = 20, 60
	c.Groups.ParticipantsPerHour, c.Groups.ParticipantsPerDay = 30, 100
	c.Groups.NewParticipantsPerDay = 10
	c.Groups.InviteLinkPerHour = 10
	c.Groups.CreatePerDay = 3
	c.Groups.PhotoPerHour, c.Groups.PhotoPerDay = 5, 20
	c.Allowlist.ApprovalTTLHours = 24
	c.Webhook.Types = []string{"text", "audio", "ptt", "image", "video", "document", "sticker", "location", "contact"}
	c.Webhook.MaxAttempts = 12
	c.Webhook.TimeoutSec = 10
	c.Transcribe.Engine = "whisper.cpp"
	c.Transcribe.URL = "http://whisper:8080/inference"
	c.Transcribe.Model = "ggml-large-v3-q5_0"
	c.Transcribe.Language = "pt"
	c.Transcribe.MaxAttempts = 5
	c.Transcribe.Primary = PrimaryWhisper
	c.Transcribe.Concurrency = 1
	c.Transcribe.Gemini.Model = "gemini-transcribe-1"
	c.Transcribe.Gemini.LanguageCodes = []string{"pt-BR"}
	c.Transcribe.Gemini.Diarization = true
	c.Transcribe.Gemini.TimeoutSec = 300
	c.Transcribe.Gemini.BaseURL = "https://generativelanguage.googleapis.com/v1beta"
	c.Session.KeepAliveMaxFailS = 120
	c.Session.SilenceReconnectMin = 90
	return c
}

// Load lê o TOML (se existir) e aplica overrides por env.
func Load(path string) (*Config, error) {
	c := Defaults()
	if path != "" {
		if _, err := os.Stat(path); err == nil {
			md, err := toml.DecodeFile(path, c)
			if err != nil {
				return nil, fmt.Errorf("config %s: %w", path, err)
			}
			// A antiga opção send.require_new_recipient_confirm nunca teve efeito (não existe passo de
			// confirmação) e foi removida. Pedi-la como true falha alto, em vez de dar uma proteção aparente.
			if md.IsDefined("send", "require_new_recipient_confirm") {
				var v struct {
					Send struct {
						V bool `toml:"require_new_recipient_confirm"`
					} `toml:"send"`
				}
				if _, derr := toml.DecodeFile(path, &v); derr == nil && v.Send.V {
					return nil, fmt.Errorf("config %s: send.require_new_recipient_confirm foi removida (não existe confirmação de envio; a proteção real é a quota de destinatários novos, os limites, a auditoria e o kill switch)", path)
				}
			}
		}
	}
	applyEnv(c)
	if err := applyAllowlistEnv(c); err != nil {
		return c, err
	}
	if err := applyWebhookSignatureEnv(c); err != nil {
		return c, err
	}
	return c, c.validate()
}

func csv(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func applyEnv(c *Config) {
	if v := os.Getenv("WA_MCP_TIMEZONE"); v != "" {
		c.Server.Timezone = v
	}
	if v := os.Getenv("WA_MCP_ADMIN_KEY_FILE"); v != "" {
		c.Server.AdminKeyFile = v
	}
	if v := os.Getenv("WA_MCP_PUBLIC_BASE_URL"); v != "" {
		c.Server.PublicBaseURL = v
	}
	if v, ok := os.LookupEnv("WA_MCP_SEND_EXEMPT_CHATS"); ok {
		c.Send.ExemptChats = csv(v)
	}
	if v, ok := os.LookupEnv("WA_MCP_WEBHOOK_URL"); ok {
		c.Webhook.URL = v
		c.Webhook.Enabled = v != ""
	}
	if v := os.Getenv("WA_MCP_WEBHOOK_SECRET_FILE"); v != "" {
		c.Webhook.SecretFile = v
	}
	if v, ok := os.LookupEnv("WA_MCP_WEBHOOK_TYPES"); ok {
		c.Webhook.Types = csv(v)
	}
	if v := os.Getenv("WA_MCP_GROUPS_ENABLED"); v != "" {
		c.Groups.Enabled, _ = strconv.ParseBool(v)
	}
	if v := os.Getenv("WA_MCP_TRANSCRIBE_ENABLED"); v != "" {
		c.Transcribe.Enabled, _ = strconv.ParseBool(v)
	}
	if v := os.Getenv("WA_MCP_TRANSCRIBE_URL"); v != "" {
		c.Transcribe.URL = v
	}
	if v := os.Getenv("WA_MCP_TRANSCRIBE_CONCURRENCY"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.Transcribe.Concurrency = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("WA_MCP_TRANSCRIBE_PRIMARY")); v != "" {
		c.Transcribe.Primary = v
	}
	normalizePrimary(c)
	// Gemini: variáveis vazias = omissão (o compose passa-as sempre, vazias quando não definidas no .env)
	g := &c.Transcribe.Gemini
	g.APIKey = strings.TrimSpace(os.Getenv("GEMINI_API_KEY"))
	if v := strings.TrimSpace(os.Getenv("WA_MCP_GEMINI_TRANSCRIBE_MODEL")); v != "" {
		g.Model = v
	}
	if v := strings.TrimSpace(os.Getenv("WA_MCP_GEMINI_LANGUAGE_CODES")); v != "" {
		g.LanguageCodes = csv(v)
	}
	if v := os.Getenv("WA_MCP_GEMINI_CUSTOM_VOCABULARY"); strings.TrimSpace(v) != "" {
		g.CustomVocabulary = csv(v)
	}
	if v := strings.TrimSpace(os.Getenv("WA_MCP_GEMINI_DIARIZATION")); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			g.Diarization = b
		}
	}
	if v := strings.TrimSpace(os.Getenv("WA_MCP_GEMINI_TIMEOUT")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			g.TimeoutSec = n
		} else if d, err := time.ParseDuration(v); err == nil && d >= time.Second {
			g.TimeoutSec = int(d / time.Second)
		}
	}
	if v := strings.TrimSpace(os.Getenv("WA_MCP_GEMINI_BASE_URL")); v != "" {
		g.BaseURL = v
	}
	normalizeGemini(c)
}

// applyAllowlistEnv: empty = unset (compose always passes the variables). Unlike the other overrides, an unparsable
// value refuses to start: silently falling back to "disabled" would remove a protection the owner asked for.
func applyAllowlistEnv(c *Config) error {
	if v := strings.TrimSpace(os.Getenv("WA_MCP_ALLOWLIST_ENABLED")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("WA_MCP_ALLOWLIST_ENABLED: must be true or false")
		}
		c.Allowlist.Enabled = b
	}
	if v := strings.TrimSpace(os.Getenv("WA_MCP_ALLOWLIST_APPROVAL_TTL_HOURS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("WA_MCP_ALLOWLIST_APPROVAL_TTL_HOURS: must be an integer (hours)")
		}
		c.Allowlist.ApprovalTTLHours = n
	}
	return nil
}

// applyWebhookSignatureEnv: empty = unset (compose always passes the variable). An unparsable value refuses to start:
// silently leaving the header out would make a receiver that requires it reject every delivery.
func applyWebhookSignatureEnv(c *Config) error {
	if v := strings.TrimSpace(os.Getenv("WA_MCP_WEBHOOK_STRIPE_SIGNATURE")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("WA_MCP_WEBHOOK_STRIPE_SIGNATURE: must be true or false")
		}
		c.Webhook.StripeSignature = b
	}
	return nil
}

// Provedores principais de transcrição aceites em [transcribe] primary / WA_MCP_TRANSCRIBE_PRIMARY.
const (
	PrimaryWhisper = "whisper"
	PrimaryGemini  = "gemini"
)

// normalizePrimary: minúsculas sem espaços; vazio = whisper. Um valor desconhecido NÃO impede o arranque nem
// liga o Gemini: fica whisper (local, nada sai do Mac) e PrimaryInvalid = true para o aviso de arranque. O valor
// em si nunca é logado (pode ser uma chave colada na variável errada).
func normalizePrimary(c *Config) {
	t := &c.Transcribe
	t.PrimaryInvalid = false
	switch v := strings.ToLower(strings.TrimSpace(t.Primary)); v {
	case "", PrimaryWhisper, "whisper.cpp":
		t.Primary = PrimaryWhisper
	case PrimaryGemini:
		t.Primary = PrimaryGemini
	default:
		t.PrimaryInvalid = true
		t.Primary = PrimaryWhisper
	}
}

// UseGemini: o Gemini só é o provedor principal com primary = "gemini" E GEMINI_API_KEY definida. Com
// primary = "whisper" (omissão) nenhum áudio vai ao Gemini, mesmo com a chave no ambiente.
func (c *Config) UseGemini() bool {
	return c.Transcribe.Primary == PrimaryGemini && c.Transcribe.Gemini.APIKey != ""
}

// normalizeGemini: termos sem espaços nas pontas, sem vazios, no máximo 1000; língua "auto" (ou lista vazia) =
// deteção automática.
func normalizeGemini(c *Config) {
	g := &c.Transcribe.Gemini
	clean := func(in []string) []string {
		var out []string
		for _, t := range in {
			if t = strings.TrimSpace(t); t != "" {
				out = append(out, t)
			}
		}
		return out
	}
	g.LanguageCodes = clean(g.LanguageCodes)
	if len(g.LanguageCodes) == 1 && strings.EqualFold(g.LanguageCodes[0], "auto") {
		g.LanguageCodes = nil
	}
	g.CustomVocabulary = clean(g.CustomVocabulary)
	g.VocabularyCut = 0
	if n := len(g.CustomVocabulary); n > GeminiMaxVocabulary {
		g.VocabularyCut = n - GeminiMaxVocabulary
		g.CustomVocabulary = g.CustomVocabulary[:GeminiMaxVocabulary]
	}
	if g.Model == "" {
		g.Model = "gemini-transcribe-1"
	}
}

// GeminiMaxVocabulary: limite de termos de custom_vocabulary aceites pela API.
const GeminiMaxVocabulary = 1000

// Location devolve o fuso IANA configurado (vazio = UTC).
func (c *Config) Location() (*time.Location, error) {
	if c.Server.Timezone == "" {
		return time.UTC, nil
	}
	return time.LoadLocation(c.Server.Timezone)
}

func (c *Config) validate() error {
	if _, err := c.Location(); err != nil {
		return fmt.Errorf("server.timezone %q inválido (nome IANA, ex.: UTC, Europe/Lisbon): %w", c.Server.Timezone, err)
	}
	if c.Archive.Status {
		return fmt.Errorf("archive.status=true não é permitido: decisão do dono (status/stories fora do arquivo)")
	}
	if n := c.Groups.MaxParticipantsPerCall; n < 1 || n > 50 {
		return fmt.Errorf("groups.max_participants_per_call=%d: tem de estar entre 1 e 50", n)
	}
	if n := c.Groups.PhotoPerHour; n < 1 || n > 60 {
		return fmt.Errorf("groups.photo_per_hour=%d: tem de estar entre 1 e 60", n)
	}
	if n := c.Groups.PhotoPerDay; n < 1 || n > 500 {
		return fmt.Errorf("groups.photo_per_day=%d: tem de estar entre 1 e 500", n)
	}
	if n := c.Allowlist.ApprovalTTLHours; n < 1 || n > 168 {
		return fmt.Errorf("allowlist.approval_ttl_hours=%d: must be between 1 and 168", n)
	}
	if g := c.Transcribe.Gemini; c.UseGemini() && !strings.HasPrefix(g.BaseURL, "https://") && !strings.HasPrefix(g.BaseURL, "http://") {
		return fmt.Errorf("transcribe.gemini.base_url inválido (tem de começar por https://)")
	}
	for _, t := range c.Send.AllowedChatTypes {
		if t != "dm" && t != "group" {
			return fmt.Errorf("send.allowed_chat_types: %q não permitido", t)
		}
	}
	return nil
}

// ReadSecret lê /run/secrets/<name> (ou caminho absoluto). Nunca loga o conteúdo.
func (c *Config) ReadSecret(name string) ([]byte, error) {
	p := name
	if !strings.HasPrefix(name, "/") {
		p = c.Paths.SecretsDir + "/" + name
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, fmt.Errorf("segredo %s indisponível: %w", name, err)
	}
	b = []byte(strings.TrimSpace(string(b)))
	if len(b) < 32 {
		return nil, fmt.Errorf("segredo %s demasiado curto", name)
	}
	return b, nil
}
