package main

import (
	"context"
	"database/sql"
	"log/slog"
	"os"
	"strconv"
	"time"

	"github.com/marmottajr/whatsapp-mcp/internal/config"
	"github.com/marmottajr/whatsapp-mcp/internal/httpd"
	"github.com/marmottajr/whatsapp-mcp/internal/ingest/raw"
	"github.com/marmottajr/whatsapp-mcp/internal/killswitch"
	"github.com/marmottajr/whatsapp-mcp/internal/mcpserver"
	"github.com/marmottajr/whatsapp-mcp/internal/media"
	"github.com/marmottajr/whatsapp-mcp/internal/send"
	"github.com/marmottajr/whatsapp-mcp/internal/session"
	"github.com/marmottajr/whatsapp-mcp/internal/wa"
	wm "github.com/marmottajr/whatsapp-mcp/internal/wa/whatsmeow"
)

// sendLimits: valores da opção A (config.toml [send] pode apertar/alterar; o resto fica no padrão).
func sendLimits(cfg *config.Config) send.Limits {
	L := send.DefaultLimits()
	set := func(dst *int, v int) {
		if v > 0 {
			*dst = v
		}
	}
	set(&L.PerChatPerMin, cfg.Send.PerChatPerMin)
	set(&L.PerChatPerHour, cfg.Send.PerChatPerHour)
	set(&L.GlobalPerHour, cfg.Send.GlobalPerHour)
	set(&L.GlobalPerDay, cfg.Send.GlobalPerDay)
	set(&L.MinGapMS, cfg.Send.MinGapMS)
	set(&L.JitterMS, cfg.Send.JitterMS)
	return L
}

// startSend liga a Etapa 4: serviço de envio (guardas), ferramentas MCP e limpeza de uploads.
func startSend(ctx context.Context, cfg *config.Config, db *sql.DB, ad *wm.Adapter, rs *raw.Store, sup *session.Supervisor, ks *killswitch.KS,
	deps *mcpserver.Deps, onSaved func(), log *slog.Logger) {
	enabled := cfg.Send.Enabled
	if v := os.Getenv("WA_MCP_SEND_ENABLED"); v != "" {
		enabled, _ = strconv.ParseBool(v)
	}
	deps.SendEnabled = enabled
	svc := &send.Service{DB: db, KS: ks, Client: ad, Loc: deps.Loc, Log: log,
		Cfg: send.Config{Enabled: enabled, Limits: sendLimits(cfg), ExemptSelf: cfg.Send.ExemptSelfChat, ExemptChats: cfg.Send.ExemptChats,
			AllowMarkRead: true, EditWindow: 15 * time.Minute},
		SaveRaw: func(ctx context.Context, ev wa.Event) error {
			_, err := rs.SaveEvent(ctx, ev)
			if onSaved != nil {
				onSaved()
			}
			return err
		},
		StoreMedia: func(ctx context.Context, data []byte, mime, kind string) error {
			_, err := media.StoreCAS(ctx, db, cfg.Paths.MediaDir, data, mime, kind)
			return err
		},
		OnHalt: sup.Kick,
	}
	if n, err := svc.Recover(ctx); err == nil && n > 0 {
		log.Warn("envios interrompidos marcados como falhados (não são reenviados)", "n", n)
	}
	deps.Send = &mcpserver.SendDeps{Svc: svc, Conv: &send.Converter{Timeout: 60 * time.Second, MaxVoiceSeconds: 900},
		Fetch: &send.Fetcher{MaxBytes: 25 << 20, Timeout: 30 * time.Second}, Signer: signer(cfg), PublicBaseURL: cfg.Server.PublicBaseURL,
		UploadsDir: cfg.Paths.UploadsDir, MaxUpload: 64 << 20, InlineMaxUpload: cfg.MCP.InlineMaxUploadBytes,
		CASPath:    func(sha string) string { return httpd.CASPath(cfg.Paths.MediaDir, sha) },
		EditWindow: 15 * time.Minute, Halt: sup.Kick, OwnJIDs: ad.OwnJIDs}
	go uploadsJanitor(ctx, db, log)
	log.Info("etapa 4 ativa", "send_enabled", enabled, "exempt_self", cfg.Send.ExemptSelfChat, "exempt_chats", len(cfg.Send.ExemptChats))
}

// uploadsJanitor: reservas expiradas → 'expired'; ficheiros usados/expirados apagados 1 h depois.
func uploadsJanitor(ctx context.Context, db *sql.DB, log *slog.Logger) {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		now := time.Now().UnixMilli()
		_, _ = db.ExecContext(ctx, `UPDATE uploads SET state='expired' WHERE state='reserved' AND expires_ts < ?`, now)
		_, _ = db.ExecContext(ctx, `UPDATE uploads SET state='expired' WHERE state='uploaded' AND created_ts < ?`, now-3600_000)
		rows, err := db.QueryContext(ctx, `SELECT upload_id, tmp_path FROM uploads WHERE state IN ('used','expired') AND tmp_path IS NOT NULL AND created_ts < ?`, now-3600_000)
		if err == nil {
			var done []string
			for rows.Next() {
				var id string
				var p sql.NullString
				_ = rows.Scan(&id, &p)
				if p.Valid {
					_ = os.Remove(p.String)
					_ = os.Remove(p.String + ".part")
				}
				done = append(done, id)
			}
			rows.Close()
			for _, id := range done {
				_, _ = db.ExecContext(ctx, `UPDATE uploads SET tmp_path=NULL WHERE upload_id=?`, id)
			}
			if len(done) > 0 {
				log.Info("uploads apagados", "n", len(done))
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
