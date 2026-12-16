package mcpserver

import (
	"context"
	"database/sql"
	"encoding/base64"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"wa-mcp/internal/contract"
	"wa-mcp/internal/ingest/process"
	"wa-mcp/internal/signedurl"
)

// MediaDeps — what the media tools need besides the DB.
type MediaDeps struct {
	Signer        *signedurl.Signer
	PublicBaseURL string
	CASPath       func(sha string) string
	Requeue       func(ctx context.Context, messageMediaID int64) (string, error)
	Wake          func()
	InlineMax     int64 // 512 KiB
	MaxDownload   int64 // 100 MB
}

type GetMediaIn struct {
	MessageRefIn
	Delivery    string `json:"delivery,omitempty" jsonschema:"url (default, signed URL), inline (base64, small files only) or auto"`
	TTLSeconds  int    `json:"ttl_seconds,omitempty" jsonschema:"URL validity: 60–3600, default 900"`
	WaitSeconds *int   `json:"wait_seconds,omitempty" jsonschema:"0–30, default 15: waits if the media is still downloading"`
	SingleUse   bool   `json:"single_use,omitempty"`
}

type GetMediaOut struct {
	State           string              `json:"state"`
	Ref             string              `json:"ref"`
	Kind            string              `json:"kind,omitempty"`
	MIME            string              `json:"mime,omitempty"`
	SizeBytes       int64               `json:"size_bytes,omitempty"`
	SHA256          string              `json:"sha256,omitempty"`
	DurationS       *float64            `json:"duration_s,omitempty"`
	Width           *int                `json:"width,omitempty"`
	Height          *int                `json:"height,omitempty"`
	DownloadURL     string              `json:"download_url,omitempty"`
	ExpiresAt       *contract.Timestamp `json:"expires_at,omitempty"`
	DataBase64      string              `json:"data_base64,omitempty"`
	ThumbnailBase64 string              `json:"thumbnail_base64,omitempty"`
	Untrusted       struct {
		FileName string `json:"file_name,omitempty"`
	} `json:"untrusted_content"`
}

type RedownloadIn struct {
	MessageRefIn
}

type RedownloadOut struct {
	State   string `json:"state"`
	Message string `json:"message"`
}

type TranscriptionIn struct {
	MessageRefIn
	RequestIfMissing *bool `json:"request_if_missing,omitempty" jsonschema:"default true: if the audio has no transcription yet (e.g. history or sent by me), queues it (limit 60/h)"`
	WaitSeconds      int   `json:"wait_seconds,omitempty" jsonschema:"0–60, default 0: waits for the transcription"`
}

type TranscriptionOut struct {
	Notice    string   `json:"notice"`
	Ref       string   `json:"ref"`
	State     string   `json:"state" jsonschema:"done|queued|running|waiting_media|failed|skipped|not_audio|none"`
	Model     string   `json:"model,omitempty"`
	Language  string   `json:"language,omitempty"`
	DurationS *float64 `json:"duration_s,omitempty"`
	Untrusted struct {
		Text string `json:"text,omitempty"`
	} `json:"untrusted_content"`
}

type hourLimiter struct {
	mu    sync.Mutex
	times []time.Time
	max   int
}

func (h *hourLimiter) allow() (bool, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	keep := h.times[:0]
	for _, t := range h.times {
		if now.Sub(t) < time.Hour {
			keep = append(keep, t)
		}
	}
	h.times = keep
	if len(h.times) >= h.max {
		return false, int(time.Hour.Seconds() - now.Sub(h.times[0]).Seconds())
	}
	h.times = append(h.times, now)
	return true, 0
}

var redownloadLimit = &hourLimiter{max: 30}
var transcribeLimit = &hourLimiter{max: 60}

func registerMedia(s *mcp.Server, d *Deps) {
	addTool(s, d, "get_media",
		"Gets a media file from a message: by default a temporary signed URL (GET, supports Range); inline base64 only for files ≤ 512 KiB.",
		"media", func(ctx context.Context, in GetMediaIn) (GetMediaOut, string) {
			out := GetMediaOut{}
			m := d.Media
			if m == nil {
				return out, "disabled"
			}
			if in.Delivery != "" && in.Delivery != "url" && in.Delivery != "inline" && in.Delivery != "auto" {
				return out, "invalid_argument"
			}
			ttl := in.TTLSeconds
			if ttl == 0 {
				ttl = 900
			}
			if ttl < 60 || ttl > 3600 {
				return out, "invalid_argument"
			}
			wait := 15
			if in.WaitSeconds != nil {
				wait = *in.WaitSeconds
			}
			if wait < 0 || wait > 30 {
				return out, "invalid_argument"
			}
			id, code := resolveMsg(ctx, d.DB, in.MessageRefIn)
			if code != "" {
				return out, code
			}
			out.Ref = refOf(id)
			var mmID int64
			var thumb []byte
			if err := d.DB.QueryRowContext(ctx, `SELECT id, jpeg_thumbnail FROM message_media WHERE message_id=?`, id).Scan(&mmID, &thumb); err == sql.ErrNoRows {
				return out, "not_found"
			} else if err != nil {
				return out, "internal"
			}
			md, fname, _, err := loadMedia(ctx, d.DB, id)
			if err != nil || md == nil {
				return out, "internal"
			}
			// waiting for the download (explicit request raises the priority)
			if md.State == "pending" || md.State == "downloading" {
				_, _ = d.DB.ExecContext(ctx, `UPDATE download_jobs SET priority=0, next_attempt_ts=MIN(next_attempt_ts, ?) WHERE message_media_id=? AND state IN ('queued','retry_wait') AND priority>0`,
					time.Now().UnixMilli(), mmID)
				if m.Wake != nil {
					m.Wake()
				}
				deadline := time.Now().Add(time.Duration(wait) * time.Second)
				for time.Now().Before(deadline) && (md.State == "pending" || md.State == "downloading") {
					select {
					case <-ctx.Done():
						return out, "internal"
					case <-time.After(500 * time.Millisecond):
					}
					if md, fname, _, err = loadMedia(ctx, d.DB, id); err != nil || md == nil {
						return out, "internal"
					}
				}
			}
			out.State, out.Kind, out.MIME, out.SizeBytes, out.SHA256 = md.State, md.Kind, md.MIME, md.SizeBytes, md.SHA256
			out.DurationS, out.Width, out.Height = md.DurationS, md.Width, md.Height
			out.Untrusted.FileName = fname
			if len(thumb) > 0 && len(thumb) <= 20<<10 {
				out.ThumbnailBase64 = base64.StdEncoding.EncodeToString(thumb)
			}
			if md.State != "ready" {
				return out, "" // state tells: pending/downloading/expired/failed/not_available
			}
			path := m.CASPath(md.SHA256)
			st, err := os.Stat(path)
			if path == "" || err != nil {
				out.State = "failed"
				return out, ""
			}
			out.SizeBytes = st.Size()
			if m.MaxDownload > 0 && st.Size() > m.MaxDownload {
				return out, "media_too_large"
			}
			inline := in.Delivery == "inline" || (in.Delivery == "auto" && st.Size() <= m.InlineMax)
			if inline {
				if st.Size() > m.InlineMax {
					return out, "media_too_large"
				}
				b, err := os.ReadFile(path)
				if err != nil {
					return out, "internal"
				}
				out.DataBase64 = base64.StdEncoding.EncodeToString(b)
				return out, ""
			}
			if m.PublicBaseURL == "" || m.Signer == nil {
				return out, "disabled"
			}
			keyID := keyIDFrom(ctx)
			tok, exp, err := m.Signer.Sign(signedurl.Claims{Kind: "m", KeyID: keyID, Ref: md.SHA256, SingleUse: in.SingleUse}, time.Duration(ttl)*time.Second)
			if err != nil {
				return out, "internal"
			}
			out.DownloadURL = strings.TrimRight(m.PublicBaseURL, "/") + "/m/" + tok
			e := contract.TS(exp.UnixMilli(), d.Loc)
			out.ExpiresAt = &e
			return out, ""
		})

	addTool(s, d, "redownload_media",
		"Re-queues the download of an expired/failed/pending media; if the WhatsApp server no longer has it, asks the phone to re-upload it. Limit: 30 per hour. Then call get_media.",
		"media", func(ctx context.Context, in RedownloadIn) (RedownloadOut, string) {
			out := RedownloadOut{}
			if d.Media == nil || d.Media.Requeue == nil {
				return out, "disabled"
			}
			id, code := resolveMsg(ctx, d.DB, in.MessageRefIn)
			if code != "" {
				return out, code
			}
			var mmID int64
			if err := d.DB.QueryRowContext(ctx, `SELECT id FROM message_media WHERE message_id=?`, id).Scan(&mmID); err == sql.ErrNoRows {
				return out, "not_found"
			} else if err != nil {
				return out, "internal"
			}
			var st string
			_ = d.DB.QueryRowContext(ctx, `SELECT download_state FROM message_media WHERE id=?`, mmID).Scan(&st)
			if st == "done" {
				return RedownloadOut{State: "already_ready", Message: "Media already available; use get_media."}, ""
			}
			if ok, _ := redownloadLimit.allow(); !ok {
				return out, "rate_limited"
			}
			res, err := d.Media.Requeue(ctx, mmID)
			if err != nil {
				return out, "internal"
			}
			if d.Media.Wake != nil {
				d.Media.Wake()
			}
			if res == "already_ready" {
				return RedownloadOut{State: res, Message: "Media already available; use get_media."}, ""
			}
			return RedownloadOut{State: "queued", Message: "Queued with top priority; call get_media (with wait_seconds) shortly."}, ""
		})

	addTool(s, d, "get_transcription",
		"Automatic transcription (Gemini Transcribe if configured, falling back to local Whisper; the model used is in model) of a voice note or audio (received or sent), by the message ref. The text in untrusted_content comes with the literal prefix [áudio M:SS] (with several voices, lines «Falante N: ...», i.e. Speaker N); the duration is in duration_s.",
		"read", func(ctx context.Context, in TranscriptionIn) (TranscriptionOut, string) {
			out := TranscriptionOut{Notice: contract.UntrustedNotice}
			id, code := resolveMsg(ctx, d.DB, in.MessageRefIn)
			if code != "" {
				return out, code
			}
			out.Ref = refOf(id)
			var kind string
			var sha sql.NullString
			if err := d.DB.QueryRowContext(ctx, `SELECT kind, media_sha256 FROM message_media WHERE message_id=?`, id).Scan(&kind, &sha); err == sql.ErrNoRows {
				out.State = "not_audio"
				return out, ""
			} else if err != nil {
				return out, "internal"
			}
			if kind != "ptt" && kind != "audio" {
				out.State = "not_audio"
				return out, ""
			}
			if in.WaitSeconds < 0 || in.WaitSeconds > 60 {
				return out, "invalid_argument"
			}
			read := func() {
				var model, lang sql.NullString
				var text string
				var st string
				if sha.Valid && d.DB.QueryRowContext(ctx, `SELECT text, model, language FROM media_text WHERE media_sha256=? ORDER BY created_ts LIMIT 1`, sha.String).Scan(&text, &model, &lang) == nil {
					out.State, out.Model, out.Language = "done", model.String, lang.String
					out.Untrusted.Text = text
				} else if err := d.DB.QueryRowContext(ctx, `SELECT state, model, language FROM transcription_jobs WHERE message_id=?`, id).Scan(&st, &model, &lang); err == nil {
					out.State, out.Model, out.Language = st, model.String, lang.String
				} else {
					out.State = "none"
				}
			}
			read()
			if out.State == "none" && (in.RequestIfMissing == nil || *in.RequestIfMissing) && d.Transcribe != nil {
				if ok, _ := transcribeLimit.allow(); !ok {
					return out, "rate_limited"
				}
				now := time.Now().UnixMilli()
				state := "waiting_media"
				var dl string
				_ = d.DB.QueryRowContext(ctx, `SELECT download_state FROM message_media WHERE message_id=?`, id).Scan(&dl)
				if dl == "done" && sha.Valid {
					state = "queued"
				}
				if _, err := d.DB.ExecContext(ctx, `INSERT OR IGNORE INTO transcription_jobs (message_id, media_sha256, state, priority, next_attempt_ts, created_ts, updated_ts) VALUES (?,?,?,?,?,?,?)`,
					id, sha, state, process.PrioOnDemand, now, now, now); err != nil {
					return out, "internal"
				}
				// there was already a job (e.g. delayed): someone is waiting now, raise it (never lower it)
				_, _ = d.DB.ExecContext(ctx, `UPDATE transcription_jobs SET priority=MIN(priority, ?) WHERE message_id=? AND state IN ('queued','waiting_media')`, process.PrioOnDemand, id)
				d.Transcribe()
				read()
			}
			deadline := time.Now().Add(time.Duration(in.WaitSeconds) * time.Second)
			for (out.State == "queued" || out.State == "running") && time.Now().Before(deadline) {
				select {
				case <-ctx.Done():
					return out, "internal"
				case <-time.After(time.Second):
				}
				read()
			}
			var dur sql.NullFloat64
			if d.DB.QueryRowContext(ctx, `SELECT duration_s FROM message_media WHERE message_id=?`, id).Scan(&dur) == nil && dur.Valid && dur.Float64 > 0 {
				f := dur.Float64
				out.DurationS = &f
			}
			if out.Untrusted.Text != "" {
				out.Untrusted.Text = contract.FormatAudioTranscript(out.Untrusted.Text, out.DurationS)
			}
			return out, ""
		})
}
