package mcpserver

import (
	"context"
	"database/sql"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/marmottajr/whatsapp-mcp/internal/contract"
)

type StatsIn struct {
	ChatJID string `json:"chat_jid,omitempty"`
}

type MediaStats struct {
	Total        int64 `json:"total"`
	Ready        int64 `json:"ready"`
	Pending      int64 `json:"pending"`
	Expired      int64 `json:"expired"`
	Failed       int64 `json:"failed"`
	NotAvailable int64 `json:"not_available"`
	Bytes        int64 `json:"bytes"`
}

type PerChat struct {
	Messages   int64               `json:"messages"`
	Oldest     *contract.Timestamp `json:"oldest,omitempty"`
	Newest     *contract.Timestamp `json:"newest,omitempty"`
	MediaReady int64               `json:"media_ready"`
	MediaTotal int64               `json:"media_total"`
}

type StatsOut struct {
	MessagesTotal   int64               `json:"messages_total"`
	ChatsTotal      int64               `json:"chats_total"`
	GroupsTotal     int64               `json:"groups_total"`
	ContactsTotal   int64               `json:"contacts_total"`
	Media           MediaStats          `json:"media"`
	Transcriptions  int64               `json:"transcriptions"`
	OldestMessageTS *contract.Timestamp `json:"oldest_message_ts,omitempty"`
	NewestMessageTS *contract.Timestamp `json:"newest_message_ts,omitempty"`
	PerChat         *PerChat            `json:"per_chat,omitempty"`
	Disk            DiskOut             `json:"disk"`
	Backup          BackupOut           `json:"backup"`
	OpenAlerts      int                 `json:"open_alerts"`
}

type BackfillIn struct {
	ChatJID string `json:"chat_jid"`
	Count   int    `json:"count,omitempty" jsonschema:"padrão 50, máximo 100"`
}

type BackfillOut struct {
	Requested bool   `json:"requested"`
	AnchorRef string `json:"anchor_ref,omitempty"`
	Note      string `json:"note"`
}

type backfillLimiter struct {
	mu   sync.Mutex
	last time.Time
	day  string
	n    int
}

var bfLimit = &backfillLimiter{}

func (b *backfillLimiter) allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	if d := now.Format("2006-01-02"); d != b.day {
		b.day, b.n = d, 0
	}
	if now.Sub(b.last) < time.Minute || b.n >= 20 {
		return false
	}
	b.last = now
	b.n++
	return true
}

func registerStats(s *mcp.Server, d *Deps) {
	addTool(s, d, "get_archive_stats",
		"Cobertura do arquivo: totais de mensagens, chats, contactos, média (por estado) e transcrições, datas extremas; opcionalmente de um chat.",
		"read", func(ctx context.Context, in StatsIn) (StatsOut, string) {
			var out StatsOut
			den := `JOIN chats c ON c.id=m.chat_id AND c.mcp_denied=0`
			var oldest, newest sql.NullInt64
			_ = d.DB.QueryRowContext(ctx, `SELECT count(*), MIN(m.ts), MAX(m.ts) FROM messages m `+den).Scan(&out.MessagesTotal, &oldest, &newest)
			out.OldestMessageTS, out.NewestMessageTS = tsPtr(oldest, d.Loc), tsPtr(newest, d.Loc)
			_ = d.DB.QueryRowContext(ctx, `SELECT count(*), COALESCE(SUM(type IN ('group','community')),0) FROM chats WHERE mcp_denied=0 AND type<>'status'`).Scan(&out.ChatsTotal, &out.GroupsTotal)
			_ = d.DB.QueryRowContext(ctx, `SELECT count(*) FROM identities WHERE is_me=0`).Scan(&out.ContactsTotal)
			_ = d.DB.QueryRowContext(ctx, `SELECT count(*), COALESCE(SUM(mm.download_state='done'),0), COALESCE(SUM(mm.download_state='pending'),0), COALESCE(SUM(mm.download_state='expired'),0),
				COALESCE(SUM(mm.download_state='failed'),0), COALESCE(SUM(mm.download_state='not_available'),0),
				COALESCE(SUM(CASE WHEN mm.download_state='done' THEN mm.file_length ELSE 0 END),0)
				FROM message_media mm JOIN messages m ON m.id=mm.message_id `+den).Scan(&out.Media.Total, &out.Media.Ready, &out.Media.Pending, &out.Media.Expired,
				&out.Media.Failed, &out.Media.NotAvailable, &out.Media.Bytes)
			_ = d.DB.QueryRowContext(ctx, `SELECT count(*) FROM media_text`).Scan(&out.Transcriptions)
			var al []AlertOut
			al, out.Disk, out.Backup = opsInfo(ctx, d)
			out.OpenAlerts = len(al)
			if in.ChatJID != "" {
				id, code := chatByJID(ctx, d.DB, in.ChatJID)
				if code != "" {
					return out, code
				}
				pc := &PerChat{}
				var o, n sql.NullInt64
				_ = d.DB.QueryRowContext(ctx, `SELECT count(*), MIN(ts), MAX(ts) FROM messages WHERE chat_id=?`, id).Scan(&pc.Messages, &o, &n)
				pc.Oldest, pc.Newest = tsPtr(o, d.Loc), tsPtr(n, d.Loc)
				_ = d.DB.QueryRowContext(ctx, `SELECT count(*), COALESCE(SUM(mm.download_state='done'),0) FROM message_media mm JOIN messages m ON m.id=mm.message_id WHERE m.chat_id=?`, id).
					Scan(&pc.MediaTotal, &pc.MediaReady)
				out.PerChat = pc
			}
			return out, ""
		})
}

func registerBackfill(s *mcp.Server, d *Deps) {
	addTool(s, d, "request_history_backfill",
		"Pede ao telemóvel mensagens mais antigas de um chat (assíncrono; podem chegar em segundos/minutos ou não chegar). Limite: 1 pedido por minuto, 20 por dia. Desligada por defeito.",
		"read", func(ctx context.Context, in BackfillIn) (BackfillOut, string) {
			out := BackfillOut{}
			if d.Backfill == nil {
				return out, "disabled"
			}
			if _, code := chatByJID(ctx, d.DB, in.ChatJID); code != "" {
				return out, code
			}
			n := clampLimit(in.Count, 50, 100)
			if !bfLimit.allow() {
				return out, "rate_limited"
			}
			ref, code := d.Backfill(ctx, in.ChatJID, n)
			if code != "" {
				return out, code
			}
			return BackfillOut{Requested: true, AnchorRef: ref, Note: "As mensagens chegam em segundos/minutos se o telemóvel estiver online; não há garantia."}, ""
		})
}
