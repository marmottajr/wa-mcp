// Package config carrega config.toml + segredos (ficheiros /run/secrets) + overrides por env.
// Nenhum segredo é lido de variáveis de ambiente: o env só aponta para FICHEIROS de segredo.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

type Config struct {
	Server struct {
		Listen          string   `toml:"listen"`
		AdminListen     string   `toml:"admin_listen"`
		PublicBaseURL   string   `toml:"public_base_url"`
		Timezone        string   `toml:"timezone"`
		TrustedProxyHdr string   `toml:"trusted_proxy_hdr"`
		RequireProxy    bool     `toml:"require_proxy"`
		AllowedHosts    []string `toml:"allowed_hosts"`
	} `toml:"server"`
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
		Enabled                    bool     `toml:"enabled"`
		MinGapMS                   int      `toml:"min_gap_ms"`
		JitterMS                   int      `toml:"jitter_ms"`
		PerChatPerMin              int      `toml:"per_chat_per_min"`
		PerChatPerHour             int      `toml:"per_chat_per_hour"`
		GlobalPerHour              int      `toml:"global_per_hour"`
		GlobalPerDay               int      `toml:"global_per_day"`
		RequireNewRecipientConfirm bool     `toml:"require_new_recipient_confirm"`
		MaxTextChars               int      `toml:"max_text_chars"`
		AllowedChatTypes           []string `toml:"allowed_chat_types"`
		ExemptSelfChat             bool     `toml:"exempt_self_chat"`
		ExemptChats                []string `toml:"exempt_chats"` // override: WA_MCP_SEND_EXEMPT_CHATS
	} `toml:"send"`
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
	} `toml:"transcribe"`
}

func Defaults() *Config {
	c := &Config{}
	c.Server.Listen = ":8080"
	c.Server.AdminListen = ":8081"
	c.Server.Timezone = "Europe/Lisbon"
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
	c.WA.DeviceName = "Arquivo Marcio — Mac Mini"
	c.WA.PlatformType = "DESKTOP"
	c.WA.RequireFullSync = true
	c.WA.QRTimeoutSec = 600
	c.Send.MinGapMS, c.Send.JitterMS = 3000, 2000
	c.Send.PerChatPerMin, c.Send.PerChatPerHour = 6, 60
	c.Send.GlobalPerHour, c.Send.GlobalPerDay = 40, 250
	c.Send.MaxTextChars = 4096
	c.Send.AllowedChatTypes = []string{"dm", "group"}
	c.Send.ExemptSelfChat = true
	c.Webhook.Types = []string{"text", "audio", "ptt", "image", "video", "document", "sticker", "location", "contact"}
	c.Webhook.MaxAttempts = 12
	c.Webhook.TimeoutSec = 10
	c.Transcribe.Engine = "whisper.cpp"
	c.Transcribe.URL = "http://whisper:8080/inference"
	c.Transcribe.Model = "ggml-small-q5_1"
	c.Transcribe.Language = "pt"
	c.Transcribe.MaxAttempts = 5
	return c
}

// Load lê o TOML (se existir) e aplica overrides por env.
func Load(path string) (*Config, error) {
	c := Defaults()
	if path != "" {
		if _, err := os.Stat(path); err == nil {
			if _, err := toml.DecodeFile(path, c); err != nil {
				return nil, fmt.Errorf("config %s: %w", path, err)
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
	if v := os.Getenv("WA_MCP_TRANSCRIBE_ENABLED"); v != "" {
		c.Transcribe.Enabled, _ = strconv.ParseBool(v)
	}
	if v := os.Getenv("WA_MCP_TRANSCRIBE_URL"); v != "" {
		c.Transcribe.URL = v
	}
}

func (c *Config) validate() error {
	if c.Archive.Status {
		return fmt.Errorf("archive.status=true não é permitido: decisão do Marcio (status/stories fora do arquivo)")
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
