// Package config loads config.toml + secrets (/run/secrets files) + env overrides.
// No secret is read from environment variables: the env only points to secret FILES.
// Single exception: GEMINI_API_KEY (optional transcription via Gemini), which comes from the runtime .env outside git
// and stays in memory only (toml:"-": never comes from config.toml; never logged).
package config

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // embedded time zones: does not depend on the system/image tzdata

	"github.com/BurntSushi/toml"
)

type Config struct {
	Server struct {
		Listen          string   `toml:"listen"`
		AdminListen     string   `toml:"admin_listen"`
		AdminKeyFile    string   `toml:"admin_key_file"` // override: WA_MCP_ADMIN_KEY_FILE; Bearer for the admin port
		PublicBaseURL   string   `toml:"public_base_url"`
		Timezone        string   `toml:"timezone"`
		TrustedProxyHdr string   `toml:"trusted_proxy_hdr"`
		RequireProxy    bool     `toml:"require_proxy"`
		AllowedHosts    []string `toml:"allowed_hosts"`
		// Optional second listener for a companion service on a private network: only /mcp and signed media downloads.
		InternalListen       string   `toml:"internal_listen"`        // empty = off (default); override: WA_MCP_INTERNAL_LISTEN
		InternalAllowedHosts []string `toml:"internal_allowed_hosts"` // Host names accepted there (empty = any); override: WA_MCP_INTERNAL_ALLOWED_HOSTS (csv)
	} `toml:"server"`
	Session struct {
		KeepAliveMaxFailS   int `toml:"keepalive_max_fail_s"`  // keepalives unanswered for > N s → forced reconnect (default 120)
		SilenceReconnectMin int `toml:"silence_reconnect_min"` // connected but no event at all for > N min → forced reconnect (default 90; -1 disables)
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
	// Group management (`groups` scope). Also requires send.enabled. Separate limits (do not consume the message quota).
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
	Webhook struct {
		Enabled       bool     `toml:"enabled"`
		URL           string   `toml:"url"`         // override: WA_MCP_WEBHOOK_URL
		SecretFile    string   `toml:"secret_file"` // override: WA_MCP_WEBHOOK_SECRET_FILE
		Types         []string `toml:"types"`       // override: WA_MCP_WEBHOOK_TYPES (csv)
		IncludeFromMe bool     `toml:"include_from_me"`
		MaxAttempts   int      `toml:"max_attempts"`
		TimeoutSec    int      `toml:"timeout_s"`
	} `toml:"webhook"`
	Transcribe struct {
		Enabled     bool   `toml:"enabled"`
		Engine      string `toml:"engine"`   // whisper.cpp
		URL         string `toml:"url"`      // http://whisper:8080/inference
		Model       string `toml:"model"`    // ggml-small-q5_1
		Language    string `toml:"language"` // pt
		MaxAttempts int    `toml:"max_attempts"`
		Concurrency int    `toml:"concurrency"` // parallel workers; default 1 (CPU headroom)
		// Gemini Transcribe: optional primary provider with fallback to whisper.cpp. Enabled only with GEMINI_API_KEY.
		Gemini struct {
			APIKey           string   `toml:"-"`                 // env GEMINI_API_KEY only; empty = disabled
			Model            string   `toml:"model"`             // WA_MCP_GEMINI_TRANSCRIBE_MODEL; gemini-transcribe-1
			LanguageCodes    []string `toml:"language_codes"`    // WA_MCP_GEMINI_LANGUAGE_CODES (csv; "auto" = detection); ["pt-BR"]
			CustomVocabulary []string `toml:"custom_vocabulary"` // WA_MCP_GEMINI_CUSTOM_VOCABULARY (csv); empty; max. 1000
			Diarization      bool     `toml:"diarization"`       // WA_MCP_GEMINI_DIARIZATION; true (only audio ≤ 15 min)
			TimeoutSec       int      `toml:"timeout_s"`         // WA_MCP_GEMINI_TIMEOUT (s or Go duration); 300
			BaseURL          string   `toml:"base_url"`          // WA_MCP_GEMINI_BASE_URL; https://generativelanguage.googleapis.com/v1beta
			VocabularyCut    int      `toml:"-"`                 // terms dropped above the limit (for the startup log)
		} `toml:"gemini"`
	} `toml:"transcribe"`
}

func Defaults() *Config {
	c := &Config{}
	c.Server.Listen = ":8080"
	c.Server.AdminListen = ":8081"
	c.Server.AdminKeyFile = "/run/secrets/admin_api_key"
	c.Server.Timezone = "UTC" // IANA; no time zone hard-coded (config.toml [server] timezone or WA_MCP_TIMEZONE)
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
	c.Groups.Enabled = true // only keys with the `groups` scope (none by default) reach the tools
	c.Groups.MaxParticipantsPerCall = 20
	c.Groups.OpsPerHour, c.Groups.OpsPerDay = 20, 60
	c.Groups.ParticipantsPerHour, c.Groups.ParticipantsPerDay = 30, 100
	c.Groups.NewParticipantsPerDay = 10
	c.Groups.InviteLinkPerHour = 10
	c.Groups.CreatePerDay = 3
	c.Groups.PhotoPerHour, c.Groups.PhotoPerDay = 5, 20
	c.Webhook.Types = []string{"text", "audio", "ptt", "image", "video", "document", "sticker", "location", "contact"}
	c.Webhook.MaxAttempts = 12
	c.Webhook.TimeoutSec = 10
	c.Transcribe.Engine = "whisper.cpp"
	c.Transcribe.URL = "http://whisper:8080/inference"
	c.Transcribe.Model = "ggml-small-q5_1"
	c.Transcribe.Language = "pt"
	c.Transcribe.MaxAttempts = 5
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

// Load reads the TOML (if present) and applies env overrides.
func Load(path string) (*Config, error) {
	c := Defaults()
	if path != "" {
		if _, err := os.Stat(path); err == nil {
			md, err := toml.DecodeFile(path, c)
			if err != nil {
				return nil, fmt.Errorf("config %s: %w", path, err)
			}
			// The former send.require_new_recipient_confirm option never had any effect (there is no
			// confirmation step) and was removed. Setting it to true fails loudly, instead of giving an illusion of protection.
			if md.IsDefined("send", "require_new_recipient_confirm") {
				var v struct {
					Send struct {
						V bool `toml:"require_new_recipient_confirm"`
					} `toml:"send"`
				}
				if _, derr := toml.DecodeFile(path, &v); derr == nil && v.Send.V {
					return nil, fmt.Errorf("config %s: send.require_new_recipient_confirm was removed (there is no send confirmation; the real protection is the new-recipient quota, the limits, the audit log and the kill switch)", path)
				}
			}
		}
	}
	applyEnv(c)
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
	if v := strings.TrimSpace(os.Getenv("WA_MCP_INTERNAL_LISTEN")); v != "" {
		c.Server.InternalListen = v
	}
	if v := csv(os.Getenv("WA_MCP_INTERNAL_ALLOWED_HOSTS")); len(v) > 0 {
		c.Server.InternalAllowedHosts = v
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
	// Gemini: empty variables = default (compose always passes them, empty when not set in .env)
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

// normalizeGemini: terms trimmed, no empty ones, at most 1000; language "auto" (or empty list) =
// automatic detection.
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

// GeminiMaxVocabulary: limit on custom_vocabulary terms accepted by the API.
const GeminiMaxVocabulary = 1000

// Location returns the configured IANA time zone (empty = UTC).
func (c *Config) Location() (*time.Location, error) {
	if c.Server.Timezone == "" {
		return time.UTC, nil
	}
	return time.LoadLocation(c.Server.Timezone)
}

func (c *Config) validate() error {
	if _, err := c.Location(); err != nil {
		return fmt.Errorf("invalid server.timezone %q (IANA name, e.g. UTC, Europe/Lisbon): %w", c.Server.Timezone, err)
	}
	if err := c.validateInternalListen(); err != nil {
		return err
	}
	if c.Archive.Status {
		return fmt.Errorf("archive.status=true is not allowed: owner's decision (status/stories stay out of the archive)")
	}
	if n := c.Groups.MaxParticipantsPerCall; n < 1 || n > 50 {
		return fmt.Errorf("groups.max_participants_per_call=%d: must be between 1 and 50", n)
	}
	if n := c.Groups.PhotoPerHour; n < 1 || n > 60 {
		return fmt.Errorf("groups.photo_per_hour=%d: must be between 1 and 60", n)
	}
	if n := c.Groups.PhotoPerDay; n < 1 || n > 500 {
		return fmt.Errorf("groups.photo_per_day=%d: must be between 1 and 500", n)
	}
	if g := c.Transcribe.Gemini; g.APIKey != "" && !strings.HasPrefix(g.BaseURL, "https://") && !strings.HasPrefix(g.BaseURL, "http://") {
		return fmt.Errorf("invalid transcribe.gemini.base_url (must start with https://)")
	}
	for _, t := range c.Send.AllowedChatTypes {
		if t != "dm" && t != "group" {
			return fmt.Errorf("send.allowed_chat_types: %q not allowed", t)
		}
	}
	return nil
}

// validateInternalListen: host:port with a port of its own (sharing one with the public or admin listener would only
// fail later, at bind time, or mix the route sets).
func (c *Config) validateInternalListen() error {
	a := c.Server.InternalListen
	if a == "" {
		return nil
	}
	_, port, err := net.SplitHostPort(a)
	if n, perr := strconv.Atoi(port); err != nil || perr != nil || n < 1 || n > 65535 {
		return fmt.Errorf("invalid server.internal_listen %q (host:port, e.g. :8082)", a)
	}
	for name, other := range map[string]string{"listen": c.Server.Listen, "admin_listen": c.Server.AdminListen} {
		if _, op, err := net.SplitHostPort(other); err == nil && op == port {
			return fmt.Errorf("server.internal_listen %q must not use the same port as server.%s", a, name)
		}
	}
	return nil
}

// ReadSecret reads /run/secrets/<name> (or an absolute path). Never logs the content.
func (c *Config) ReadSecret(name string) ([]byte, error) {
	p := name
	if !strings.HasPrefix(name, "/") {
		p = c.Paths.SecretsDir + "/" + name
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, fmt.Errorf("secret %s unavailable: %w", name, err)
	}
	b = []byte(strings.TrimSpace(string(b)))
	if len(b) < 32 {
		return nil, fmt.Errorf("secret %s too short", name)
	}
	return b, nil
}
