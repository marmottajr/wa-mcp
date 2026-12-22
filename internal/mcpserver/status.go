package mcpserver

import (
	"context"
	"database/sql"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"wa-mcp/internal/allowlist"
	"wa-mcp/internal/contract"
	"wa-mcp/internal/killswitch"
)

type StatusIn struct{}

type HistoryStatus struct {
	State            string              `json:"state"`
	LastBatchTS      *contract.Timestamp `json:"last_batch_ts,omitempty"`
	Batches          int64               `json:"batches"`
	MessagesReceived int64               `json:"messages_received"`
}
type ArchiveStatus struct {
	LastEventTS           *contract.Timestamp `json:"last_event_ts,omitempty"`
	RawEvents             int64               `json:"raw_events"`
	UnprocessedEvents     int64               `json:"unprocessed_events"`
	PendingMediaDownloads int64               `json:"pending_media_downloads"`
	PendingHistoryBatches int64               `json:"pending_history_batches"`
	Messages              int64               `json:"messages"`
	Chats                 int64               `json:"chats"`
	MediaDone             int64               `json:"media_downloaded"`
	MediaPausedDiskFull   bool                `json:"media_paused_disk_full"`
	PendingTranscriptions int64               `json:"pending_transcriptions"`
	Transcribed           int64               `json:"transcriptions_done"`
	PendingTranscribeLive int64               `json:"pending_transcriptions_live"`
	OldestLiveTranscribeS int64               `json:"oldest_pending_live_transcription_age_s"`
	WebhookEnabled        bool                `json:"webhook_enabled"`
	WebhookPending        int64               `json:"webhook_pending"`
	WebhookFailed         int64               `json:"webhook_failed"`
}
type LastDisconnect struct {
	TS     contract.Timestamp `json:"ts"`
	Reason string             `json:"reason"`
}
type Version struct {
	App       string `json:"app"`
	Whatsmeow string `json:"whatsmeow"`
}

// AlertOut: alerta aberto (texto fixo gerado pelo serviço, nunca conteúdo de mensagens).
type AlertOut struct {
	Code    string             `json:"code"`
	Level   string             `json:"level" jsonschema:"AVISO|ALTO|CRÍTICO"`
	Message string             `json:"message"`
	Since   contract.Timestamp `json:"since"`
	Last    contract.Timestamp `json:"last"`
	Count   int                `json:"count"`
}

type DiskOut struct {
	MediaUsedPct float64 `json:"media_used_pct"`
	MediaFreeGiB float64 `json:"media_free_gib"`
	DBUsedPct    float64 `json:"db_used_pct"`
	DBFreeGiB    float64 `json:"db_free_gib"`
	MediaPaused  bool    `json:"media_paused_disk_full"`
}

type BackupRun struct {
	TS         contract.Timestamp `json:"ts"`
	OK         bool               `json:"ok"`
	SnapshotID string             `json:"snapshot_id,omitempty"`
	Bytes      int64              `json:"bytes,omitempty"`
	DurationS  int64              `json:"duration_s,omitempty"`
	Detail     string             `json:"detail,omitempty"`
}

// BackupOut: estado dos backups restic locais (registado pelos scripts via `wa-mcp backup-report`).
type BackupOut struct {
	LastDB      *BackupRun `json:"last_db,omitempty"`
	LastFiles   *BackupRun `json:"last_files,omitempty"`
	LastCheck   *BackupRun `json:"last_check,omitempty"`
	LastDrill   *BackupRun `json:"last_restore_drill,omitempty"`
	LastOKAgeH  *float64   `json:"last_ok_age_hours,omitempty" jsonschema:"horas desde o último backup do banco concluído com sucesso"`
	NeverRan    bool       `json:"never_ran"`
	MaxAgeHours int        `json:"alert_after_hours"`
}

type StatusOut struct {
	State          string              `json:"state"`
	OwnJID         string              `json:"own_jid,omitempty"`
	DeviceName     string              `json:"device_name"`
	ConnectedSince *contract.Timestamp `json:"connected_since,omitempty"`
	LastDisconnect *LastDisconnect     `json:"last_disconnect,omitempty"`
	HistorySync    HistoryStatus       `json:"history_sync"`
	Archive        ArchiveStatus       `json:"archive"`
	KillSwitch     killswitch.Status   `json:"kill_switch"`
	SendEnabled    bool                `json:"send_enabled"`
	PairingOpen    bool                `json:"pairing_window_open"`
	Version        Version             `json:"version"`
	Warnings       []string            `json:"warnings"`
	Alerts         []AlertOut          `json:"alerts" jsonschema:"alertas abertos (vazio = tudo bem); cada um tem um código estável"`
	Disk           DiskOut             `json:"disk"`
	Backup         BackupOut           `json:"backup"`
}

func registerStatus(s *mcp.Server, d *Deps) {
	const desc = "Estado da ligação ao WhatsApp, do arquivo e das proteções (kill switch, envio). Primeira chamada de qualquer sessão. Sem parâmetros. Devolve só metadados."
	if d.Allow.On() {
		addTool(s, d, "get_connection_status", desc, "read", func(ctx context.Context, _ StatusIn) (StatusAllowlistOut, string) {
			return buildStatusAllowlist(ctx, d), ""
		})
		return
	}
	addTool(s, d, "get_connection_status", desc,
		"read", func(ctx context.Context, _ StatusIn) (StatusOut, string) {
			return BuildStatus(ctx, d), ""
		})
}

// StatusAllowlistOut: status when the chat allowlist is enabled (counts only, never JIDs or labels).
type StatusAllowlistOut struct {
	StatusOut
	allowlist.Summary
}

func buildStatusAllowlist(ctx context.Context, d *Deps) StatusAllowlistOut {
	return StatusAllowlistOut{StatusOut: BuildStatus(ctx, d), Summary: d.Allow.Summary(ctx)}
}

// AdminStatus is the body of /status: BuildStatus plus the allowlist counts when it is enabled.
func AdminStatus(ctx context.Context, d *Deps) any {
	if d.Allow.On() {
		return buildStatusAllowlist(ctx, d)
	}
	return BuildStatus(ctx, d)
}

func BuildStatus(ctx context.Context, d *Deps) StatusOut {
	snap := d.State.Get()
	out := StatusOut{State: snap.State, OwnJID: snap.OwnJID, DeviceName: snap.DeviceName, SendEnabled: d.SendEnabled,
		PairingOpen: snap.PairingOpen, Version: Version{App: AppVersion, Whatsmeow: d.WAVersion}, Warnings: []string{}}
	if snap.ConnectedSince > 0 {
		t := contract.TS(snap.ConnectedSince, d.Loc)
		out.ConnectedSince = &t
	}
	if snap.LastDisconnect != nil {
		out.LastDisconnect = &LastDisconnect{TS: contract.TS(snap.LastDisconnect.TS, d.Loc), Reason: snap.LastDisconnect.Reason}
	}
	out.HistorySync = HistoryStatus{State: snap.HistoryState, Batches: snap.HistoryBatches, MessagesReceived: snap.HistoryMsgs}
	if snap.LastBatchTS > 0 {
		t := contract.TS(snap.LastBatchTS, d.Loc)
		out.HistorySync.LastBatchTS = &t
	}
	if d.DB != nil {
		var last sql.NullInt64
		_ = d.DB.QueryRowContext(ctx, `SELECT count(*), COALESCE(SUM(processed_ts IS NULL),0), MAX(received_ts) FROM raw_events`).Scan(&out.Archive.RawEvents, &out.Archive.UnprocessedEvents, &last)
		if last.Valid {
			t := contract.TS(last.Int64, d.Loc)
			out.Archive.LastEventTS = &t
		}
		_ = d.DB.QueryRowContext(ctx, `SELECT count(*) FROM download_jobs WHERE state IN ('queued','running','retry_wait','retry_requested')`).Scan(&out.Archive.PendingMediaDownloads)
		_ = d.DB.QueryRowContext(ctx, `SELECT count(*) FROM history_sync_batches WHERE processed_ts IS NULL`).Scan(&out.Archive.PendingHistoryBatches)
		_ = d.DB.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM messages), (SELECT count(*) FROM chats)`).Scan(&out.Archive.Messages, &out.Archive.Chats)
		_ = d.DB.QueryRowContext(ctx, `SELECT count(*) FROM message_media WHERE download_state='done'`).Scan(&out.Archive.MediaDone)
		_ = d.DB.QueryRowContext(ctx, `SELECT COALESCE(SUM(state IN ('queued','running','waiting_media')),0), COALESCE(SUM(state='done'),0) FROM transcription_jobs`).Scan(&out.Archive.PendingTranscriptions, &out.Archive.Transcribed)
		var oldestLive sql.NullInt64
		_ = d.DB.QueryRowContext(ctx, `SELECT count(*), MIN(created_ts) FROM transcription_jobs WHERE priority=0 AND state IN ('queued','running','waiting_media')`).Scan(&out.Archive.PendingTranscribeLive, &oldestLive)
		if oldestLive.Valid {
			out.Archive.OldestLiveTranscribeS = max(0, (time.Now().UnixMilli()-oldestLive.Int64)/1000)
		}
		_ = d.DB.QueryRowContext(ctx, `SELECT COALESCE(SUM(state IN ('pending','delivering')),0), COALESCE(SUM(state='failed'),0) FROM webhook_outbox`).Scan(&out.Archive.WebhookPending, &out.Archive.WebhookFailed)
		out.Archive.WebhookEnabled = d.WebhookEnabled
		if d.MediaPaused != nil && d.MediaPaused() {
			out.Archive.MediaPausedDiskFull = true
			out.Warnings = append(out.Warnings, "media_paused_disk_full")
		}
		if d.WarnExpiryDays > 0 {
			var n int
			lim := time.Now().Add(time.Duration(d.WarnExpiryDays) * 24 * time.Hour).UnixMilli()
			_ = d.DB.QueryRowContext(ctx, `SELECT count(*) FROM api_keys WHERE revoked_ts IS NULL AND expires_ts IS NOT NULL AND expires_ts < ? AND replaced_by IS NULL`, lim).Scan(&n)
			if n > 0 {
				out.Warnings = append(out.Warnings, "api_key_expiring_soon")
			}
		}
	}
	if d.KS != nil {
		out.KillSwitch, _ = d.KS.Get(ctx)
	}
	out.Alerts, out.Disk, out.Backup = opsInfo(ctx, d)
	for _, a := range out.Alerts {
		out.Warnings = append(out.Warnings, "alert_"+a.Code)
	}
	switch snap.State {
	case "pairing_required":
		out.Warnings = append(out.Warnings, "pairing_required")
	case "client_outdated":
		out.Warnings = append(out.Warnings, "client_outdated_update_whatsmeow")
	case "stub":
		out.Warnings = append(out.Warnings, "stage0_stub_no_whatsapp")
	}
	return out
}
