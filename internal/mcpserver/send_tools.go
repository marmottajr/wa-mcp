package mcpserver

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"mime"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"

	sha256pkg "crypto/sha256"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"wa-mcp/internal/contract"
	"wa-mcp/internal/send"
	"wa-mcp/internal/signedurl"
	"wa-mcp/internal/tts"
	"wa-mcp/internal/wa"
)

// Etapa 4 — ferramentas de envio (escopo `send`) e administração (`admin_read`).
// O envio só acontece por chamada MCP autenticada → Service.Execute (guardas §4.6).

type SendDeps struct {
	Svc             *send.Service
	Conv            *send.Converter
	Fetch           *send.Fetcher
	TTS             *tts.Client // send_voice_note_tts; nil ou incompleto = tts_not_configured
	Signer          *signedurl.Signer
	PublicBaseURL   string
	UploadsDir      string
	MaxUpload       int64 // 64 MiB
	InlineMaxUpload int64 // 2 MiB (base64)
	CASPath         func(sha string) string
	EditWindow      time.Duration
	Halt            func() // kill switch 'halt' → fecha o socket do WhatsApp
	OwnJIDs         func() (pn, lid string)
	Groups          *send.GroupService // gestão de grupos (escopo `groups`); nil = ferramentas não registadas
}

type SendCommon struct {
	ClientRequestID string `json:"client_request_id,omitempty" jsonschema:"idempotência (≤ 64): gere um UUID por intenção de envio; repetir devolve o resultado anterior"`
	DryRun          bool   `json:"dry_run,omitempty" jsonschema:"valida e aplica as guardas sem enviar"`
}

type SendTextIn struct {
	To string `json:"to" jsonschema:"JID (DM, grupo ou o próprio número = self-chat) ou telefone E.164 (+<cc><número>); nunca um nome"`
	SendCommon
	Text        string   `json:"text" jsonschema:"1–4096 caracteres"`
	Mentions    []string `json:"mentions,omitempty" jsonschema:"só grupos: JIDs mencionados (o texto deve conter @número)"`
	LinkPreview *bool    `json:"link_preview,omitempty" jsonschema:"ignorado: o servidor não vai buscar pré-visualizações (sem pedidos a URLs de terceiros)"`
}

type SendOut struct {
	send.Result
	QuotedRef string         `json:"quoted_ref,omitempty"`
	Media     *SentMediaMeta `json:"media,omitempty"`
	DurationS int            `json:"duration_s,omitempty"`
}

type SentMediaMeta struct {
	MIME      string `json:"mime"`
	SizeBytes int    `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}

type ReplyIn struct {
	To string `json:"to,omitempty" jsonschema:"opcional: por defeito o chat da mensagem citada (tem de ser o mesmo)"`
	SendCommon
	Quoted   MessageRefIn `json:"quoted" jsonschema:"mensagem a citar"`
	Text     string       `json:"text"`
	Mentions []string     `json:"mentions,omitempty"`
}

type ReactIn struct {
	MessageRefIn
	SendCommon
	Emoji string `json:"emoji" jsonschema:"um único emoji; vazio remove a reação"`
}

type EditIn struct {
	MessageRefIn
	SendCommon
	Text string `json:"text" jsonschema:"novo texto (só mensagens de texto enviadas pelo dono há ≤ 15 min)"`
}

type MarkReadIn struct {
	ChatJID     string        `json:"chat_jid"`
	UpTo        *MessageRefIn `json:"up_to,omitempty" jsonschema:"opcional: até esta mensagem (por defeito a última recebida)"`
	MessageRefs []string      `json:"message_refs,omitempty" jsonschema:"alternativa a up_to: refs das mensagens"`
	DryRun      bool          `json:"dry_run,omitempty"`
}

type MarkReadOut struct {
	OK      bool   `json:"ok"`
	DryRun  bool   `json:"dry_run,omitempty"`
	Marked  int    `json:"marked"`
	AuditID int64  `json:"audit_id,omitempty"`
	ChatJID string `json:"chat_jid"`
}

type SourceIn struct {
	UploadID   string `json:"upload_id,omitempty" jsonschema:"devolvido por create_upload (depois do PUT/POST)"`
	URL        string `json:"url,omitempty" jsonschema:"https público (≤ 25 MB); endereços privados são recusados"`
	Base64     string `json:"base64,omitempty" jsonschema:"conteúdo inline (≤ 2 MiB)"`
	Mime       string `json:"mime,omitempty" jsonschema:"obrigatório com base64"`
	FileName   string `json:"file_name,omitempty"`
	MessageRef string `json:"message_ref,omitempty" jsonschema:"reenviar média já arquivada (ref m_…)"`
}

type SendMediaIn struct {
	To string `json:"to" jsonschema:"JID ou E.164"`
	SendCommon
	Kind          string        `json:"kind" jsonschema:"image|video|document|audio|sticker"`
	Source        SourceIn      `json:"source" jsonschema:"exatamente um de upload_id, url, base64(+mime), message_ref"`
	Caption       string        `json:"caption,omitempty" jsonschema:"≤ 1024; não para audio/sticker"`
	FileName      string        `json:"file_name,omitempty" jsonschema:"documentos"`
	Quoted        *MessageRefIn `json:"quoted,omitempty"`
	ViewOnce      bool          `json:"view_once,omitempty" jsonschema:"só imagem/vídeo"`
	StripMetadata *bool         `json:"strip_metadata,omitempty" jsonschema:"padrão true: remove EXIF/metadados"`
}

type VoiceIn struct {
	To string `json:"to" jsonschema:"JID ou E.164"`
	SendCommon
	Source SourceIn      `json:"source" jsonschema:"áudio em qualquer formato; é convertido para ogg/opus com forma de onda"`
	Quoted *MessageRefIn `json:"quoted,omitempty"`
}

type VoiceTTSIn struct {
	To string `json:"to" jsonschema:"JID ou E.164"`
	SendCommon
	Texto  string        `json:"texto" jsonschema:"o que será falado, 1–4096 caracteres"`
	Quoted *MessageRefIn `json:"quoted,omitempty"`
}

type VoiceTTSOut struct {
	SendOut
	TTSGenerationS *float64 `json:"tts_generation_s,omitempty" jsonschema:"tempo de geração do áudio, incluindo fila e carga do modelo"`
	TTSCold        *bool    `json:"tts_cold,omitempty" jsonschema:"true se este pedido teve de carregar o modelo"`
}

type CreateUploadIn struct {
	FileName  string `json:"file_name"`
	Mime      string `json:"mime"`
	SizeBytes int64  `json:"size_bytes" jsonschema:"tamanho exato em bytes (≤ 64 MiB)"`
	SHA256    string `json:"sha256,omitempty" jsonschema:"hex; se dado, o servidor verifica"`
	Method    string `json:"method,omitempty" jsonschema:"put (padrão) ou multipart"`
}

type CreateUploadOut struct {
	UploadID  string             `json:"upload_id"`
	UploadURL string             `json:"upload_url"`
	Method    string             `json:"method"`
	Field     string             `json:"field,omitempty"`
	Headers   map[string]string  `json:"headers"`
	ExpiresAt contract.Timestamp `json:"expires_at"`
}

type KillIn struct {
	Mode   string `json:"mode,omitempty" jsonschema:"read_only (padrão) ou halt (também desliga do WhatsApp)"`
	Reason string `json:"reason" jsonschema:"obrigatório, ≤ 200"`
}

type KillOut struct {
	State  string             `json:"state"`
	Since  contract.Timestamp `json:"since"`
	Reason string             `json:"reason,omitempty"`
}

type AuditIn struct {
	Since   string `json:"since,omitempty"`
	Until   string `json:"until,omitempty"`
	ChatJID string `json:"chat_jid,omitempty"`
	Outcome string `json:"outcome,omitempty" jsonschema:"sent|blocked|failed|pending"`
	Tool    string `json:"tool,omitempty"`
	KeyID   string `json:"key_id,omitempty"`
	Limit   int    `json:"limit,omitempty"`
	Cursor  string `json:"cursor,omitempty"`
}

type AuditEntry struct {
	AuditID         int64              `json:"audit_id"`
	TS              contract.Timestamp `json:"ts"`
	KeyID           string             `json:"key_id"`
	Tool            string             `json:"tool"`
	ChatJID         string             `json:"chat_jid"`
	RecipientKind   string             `json:"recipient_kind"`
	MessageRef      string             `json:"message_ref,omitempty"`
	ContentKind     string             `json:"content_kind"`
	ContentSHA256   string             `json:"content_sha256,omitempty"`
	Bytes           int64              `json:"bytes,omitempty"`
	Outcome         string             `json:"outcome"`
	BlockReason     string             `json:"block_reason,omitempty"`
	LimitExempt     string             `json:"limit_exempt,omitempty"`
	ClientRequestID string             `json:"client_request_id,omitempty"`
	LatencyMS       int64              `json:"latency_ms"`
	Participants    int                `json:"participants,omitempty"`
	ParticipantsNew int                `json:"participants_new,omitempty"`
	Targets         []string           `json:"targets,omitempty"`
	Untrusted       struct {
		ContentPreview string `json:"content_preview,omitempty"`
	} `json:"untrusted_content"`
}

type AuditOut struct {
	Notice     string       `json:"notice"`
	Entries    []AuditEntry `json:"entries"`
	NextCursor string       `json:"next_cursor,omitempty"`
}

type NoIn struct{}

// ---------- utilitários ----------

func errOut(ctx context.Context, e *send.Err) string {
	if e == nil {
		return ""
	}
	var det any
	if e.Rule != "" || len(e.Extra) > 0 {
		m := map[string]any{}
		for k, v := range e.Extra {
			m[k] = v
		}
		if e.Rule != "" {
			m["rule"] = e.Rule
		}
		det = m
	}
	setErr(ctx, e.RetryAfter, det)
	return e.Code
}

var mentionRe = regexp.MustCompile(`^[0-9]{5,20}@s\.whatsapp\.net$`)

func validText(t string, max int) bool {
	n := len([]rune(t))
	return strings.TrimSpace(t) != "" && n <= max
}

func validEmoji(e string) bool {
	r := []rune(e)
	if len(r) == 0 {
		return true
	}
	if len(r) > 10 {
		return false
	}
	for _, c := range r {
		if c < 0x2000 && c != 0x00A9 && c != 0x00AE && c != 0x0023 && c != 0x002A && !(c >= '0' && c <= '9') {
			return false
		}
		if unicode.IsLetter(c) || unicode.IsSpace(c) {
			return false
		}
	}
	return true
}

type msgTarget struct {
	ID      int64
	ChatJID string
	WAID    string
	Sender  string
	FromMe  bool
	Type    string
	Text    string
	TS      int64
	Revoked bool
}

func loadTarget(ctx context.Context, db *sql.DB, r MessageRefIn) (*msgTarget, string) {
	id, code := resolveMsg(ctx, db, r)
	if code != "" {
		return nil, code
	}
	t := &msgTarget{ID: id}
	var text, caption sql.NullString
	var fromMe int
	var revoked sql.NullInt64
	err := db.QueryRowContext(ctx, `SELECT c.jid, m.wa_message_id, m.sender_jid, m.from_me, m.type, COALESCE(m.current_text, m.text), m.caption, m.ts, m.revoked_ts
		FROM messages m JOIN chats c ON c.id=m.chat_id WHERE m.id=?`, id).Scan(&t.ChatJID, &t.WAID, &t.Sender, &fromMe, &t.Type, &text, &caption, &t.TS, &revoked)
	if err != nil {
		return nil, "internal"
	}
	t.FromMe, t.Revoked = fromMe == 1, revoked.Valid
	t.Text = text.String
	if t.Text == "" {
		t.Text = caption.String
	}
	return t, ""
}

func (sd *SendDeps) quote(t *msgTarget) *wa.OutQuote {
	sender := t.Sender
	if t.FromMe && sd.OwnJIDs != nil {
		sender, _ = sd.OwnJIDs()
	}
	txt := []rune(t.Text)
	if len(txt) > 200 {
		txt = txt[:200]
	}
	return &wa.OutQuote{MessageID: t.WAID, SenderJID: sender, Text: string(txt)}
}

func baseReq(ctx context.Context, tool string, c SendCommon) send.Request {
	return send.Request{Tool: tool, KeyID: keyIDFrom(ctx), IP: ipFrom(ctx), ClientRequestID: c.ClientRequestID, DryRun: c.DryRun}
}

// voiceReq: base comum das notas de voz (mesmo tipo "ptt", logo o mesmo limite voice_per_hour).
func voiceReq(ctx context.Context, tool, to string, c SendCommon) send.Request {
	r := baseReq(ctx, tool, c)
	r.To, r.Kind, r.AllowNew = to, "ptt", true
	return r
}

// sendVoice envia áudio já preparado como nota de voz; r vem de voiceReq, com o ReqHash da ferramenta.
func (sd *SendDeps) sendVoice(ctx context.Context, r send.Request, q *wa.OutQuote, p *send.Prepared) (SendOut, string) {
	r.Preview, r.Hash, r.Bytes = fmt.Sprintf("[nota de voz %ds]", p.Seconds), send.Hash(string(p.Data)), int64(len(p.Data))
	r.Build = func(chat, id string) (wa.OutMessage, error) {
		return wa.OutMessage{Kind: "ptt", Quote: q, Media: &wa.OutMedia{Data: p.Data, Mime: p.Mime, Seconds: p.Seconds, Waveform: p.Waveform}}, nil
	}
	res, e := sd.Svc.Execute(ctx, r)
	return SendOut{Result: res, DurationS: p.Seconds, Media: &SentMediaMeta{MIME: p.Mime, SizeBytes: len(p.Data), SHA256: mediaSHA(p.Data)}}, errOut(ctx, e)
}

// ttsErr converte um erro do TTS no erro da ferramenta; o log leva só a categoria.
func (d *Deps) ttsErr(ctx context.Context, e *tts.Err) string {
	if d.Log != nil {
		d.Log.Warn("send_voice_note_tts: áudio não gerado", "code", e.Code, "rule", e.Rule, "http_status", e.Status)
	}
	se := &send.Err{Code: e.Code, Rule: e.Rule, RetryAfter: e.RetryAfter}
	if e.Status != 0 {
		se.Extra = map[string]any{"http_status": e.Status}
	}
	return errOut(ctx, se)
}

// loadSource: exatamente uma origem. Devolve bytes, mime declarado, nome, upload_id usado.
func (d *Deps) loadSource(ctx context.Context, src SourceIn) ([]byte, string, string, string, string) {
	sd := d.Send
	n := 0
	for _, v := range []string{src.UploadID, src.URL, src.Base64, src.MessageRef} {
		if v != "" {
			n++
		}
	}
	if n != 1 {
		return nil, "", "", "", "invalid_argument"
	}
	switch {
	case src.UploadID != "":
		var keyID, state, mt, fname string
		var path sql.NullString
		var created int64
		err := d.DB.QueryRowContext(ctx, `SELECT key_id, state, tmp_path, mime, file_name, created_ts FROM uploads WHERE upload_id=?`, src.UploadID).Scan(&keyID, &state, &path, &mt, &fname, &created)
		if err == sql.ErrNoRows || (err == nil && keyID != keyIDFrom(ctx)) {
			return nil, "", "", "", "not_found"
		}
		if err != nil {
			return nil, "", "", "", "internal"
		}
		if state != "uploaded" || !path.Valid || time.Since(time.UnixMilli(created)) > time.Hour {
			return nil, "", "", "", "media_unavailable"
		}
		b, err := os.ReadFile(path.String)
		if err != nil {
			return nil, "", "", "", "media_unavailable"
		}
		return b, mt, fname, src.UploadID, ""
	case src.URL != "":
		b, ct, e := sd.Fetch.Get(ctx, src.URL)
		if e != nil {
			return nil, "", "", "", e.Code
		}
		return b, ct, src.FileName, "", ""
	case src.Base64 != "":
		if src.Mime == "" {
			return nil, "", "", "", "invalid_argument"
		}
		if int64(len(src.Base64)) > sd.InlineMaxUpload*4/3+8 {
			return nil, "", "", "", "media_too_large"
		}
		b, err := base64.StdEncoding.DecodeString(src.Base64)
		if err != nil {
			return nil, "", "", "", "invalid_argument"
		}
		if int64(len(b)) > sd.InlineMaxUpload {
			return nil, "", "", "", "media_too_large"
		}
		return b, src.Mime, src.FileName, "", ""
	default:
		id, code := resolveMsg(ctx, d.DB, MessageRefIn{Ref: src.MessageRef})
		if code != "" {
			return nil, "", "", "", code
		}
		md, fname, _, err := loadMedia(ctx, d.DB, id)
		if err != nil || md == nil {
			return nil, "", "", "", "not_found"
		}
		if md.State != "ready" {
			return nil, "", "", "", "media_unavailable"
		}
		p := sd.CASPath(md.SHA256)
		if p == "" {
			return nil, "", "", "", "media_unavailable"
		}
		st, err := os.Stat(p)
		if err != nil {
			return nil, "", "", "", "media_unavailable"
		}
		if st.Size() > sd.MaxUpload {
			return nil, "", "", "", "media_too_large"
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, "", "", "", "media_unavailable"
		}
		return b, md.MIME, fname, "", ""
	}
}

func checkMentions(to string, mentions []string, text string) bool {
	if len(mentions) == 0 {
		return true
	}
	if !strings.HasSuffix(to, "@g.us") || len(mentions) > 50 {
		return false
	}
	for _, m := range mentions {
		if !mentionRe.MatchString(m) || !strings.Contains(text, "@"+strings.SplitN(m, "@", 2)[0]) {
			return false
		}
	}
	return true
}

func newID(prefix string) string {
	b := make([]byte, 10)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

// ---------- registo ----------

func registerSend(s *mcp.Server, d *Deps) {
	sd := d.Send
	maxText := 4096

	addTool(s, d, "send_text",
		"Envia uma mensagem de texto como o dono, para UM destinatário (DM, grupo ou self-chat). Só quando o dono pediu. Sem confirmação; sujeito a limites, quota de destinatários novos, auditoria e kill switch.",
		"send", func(ctx context.Context, in SendTextIn) (SendOut, string) {
			if !validText(in.Text, maxText) || len(in.ClientRequestID) > 64 || !checkMentions(in.To, in.Mentions, in.Text) {
				return SendOut{}, "invalid_argument"
			}
			r := baseReq(ctx, "send_text", in.SendCommon)
			r.To, r.Kind, r.AllowNew, r.RepeatCheck = in.To, "text", true, true
			r.Preview, r.Hash, r.Bytes = send.Preview(in.Text), send.NormText(in.Text), int64(len(in.Text))
			r.ReqHash = send.Hash("send_text", in.To, in.Text, strings.Join(in.Mentions, ","))
			text, mentions := in.Text, in.Mentions
			r.Build = func(chat, id string) (wa.OutMessage, error) {
				return wa.OutMessage{Kind: "text", Text: text, Mentions: mentions}, nil
			}
			res, e := sd.Svc.Execute(ctx, r)
			return SendOut{Result: res}, errOut(ctx, e)
		})

	addTool(s, d, "reply_to_message",
		"Responde citando uma mensagem (no mesmo chat). Mesmas guardas de send_text.",
		"send", func(ctx context.Context, in ReplyIn) (SendOut, string) {
			if !validText(in.Text, maxText) || len(in.ClientRequestID) > 64 {
				return SendOut{}, "invalid_argument"
			}
			t, code := loadTarget(ctx, d.DB, in.Quoted)
			if code != "" {
				return SendOut{}, code
			}
			if in.To != "" && in.To != t.ChatJID {
				return SendOut{}, "invalid_argument"
			}
			if !checkMentions(t.ChatJID, in.Mentions, in.Text) {
				return SendOut{}, "invalid_argument"
			}
			r := baseReq(ctx, "reply_to_message", in.SendCommon)
			r.To, r.Kind, r.AllowNew, r.RepeatCheck = t.ChatJID, "text", false, true
			r.Preview, r.Hash, r.Bytes = send.Preview(in.Text), send.NormText(in.Text), int64(len(in.Text))
			r.ReqHash = send.Hash("reply_to_message", t.ChatJID, refOf(t.ID), in.Text)
			q, text, mentions := sd.quote(t), in.Text, in.Mentions
			r.Build = func(chat, id string) (wa.OutMessage, error) {
				return wa.OutMessage{Kind: "text", Text: text, Mentions: mentions, Quote: q}, nil
			}
			res, e := sd.Svc.Execute(ctx, r)
			return SendOut{Result: res, QuotedRef: refOf(t.ID)}, errOut(ctx, e)
		})

	addTool(s, d, "react_to_message",
		"Reage a uma mensagem com um emoji (vazio remove). Conta para o limite global e de reações.",
		"send", func(ctx context.Context, in ReactIn) (SendOut, string) {
			if !validEmoji(in.Emoji) || len(in.ClientRequestID) > 64 {
				return SendOut{}, "invalid_argument"
			}
			t, code := loadTarget(ctx, d.DB, in.MessageRefIn)
			if code != "" {
				return SendOut{}, code
			}
			r := baseReq(ctx, "react_to_message", in.SendCommon)
			r.To, r.Kind, r.TargetRef = t.ChatJID, "reaction", refOf(t.ID)
			r.Preview, r.Hash = in.Emoji, send.Hash(in.Emoji)
			r.ReqHash = send.Hash("react_to_message", refOf(t.ID), in.Emoji)
			emoji, tgt := in.Emoji, &wa.OutTarget{MessageID: t.WAID, SenderJID: t.Sender, FromMe: t.FromMe}
			r.Build = func(chat, id string) (wa.OutMessage, error) {
				return wa.OutMessage{Kind: "reaction", Emoji: emoji, Target: tgt}, nil
			}
			res, e := sd.Svc.Execute(ctx, r)
			return SendOut{Result: res}, errOut(ctx, e)
		})

	addTool(s, d, "edit_message",
		"Edita uma mensagem de TEXTO enviada pelo dono há no máximo 15 minutos. O arquivo guarda a revisão anterior.",
		"send", func(ctx context.Context, in EditIn) (SendOut, string) {
			if !validText(in.Text, maxText) || len(in.ClientRequestID) > 64 {
				return SendOut{}, "invalid_argument"
			}
			t, code := loadTarget(ctx, d.DB, in.MessageRefIn)
			if code != "" {
				return SendOut{}, code
			}
			win := sd.EditWindow
			if win == 0 {
				win = 15 * time.Minute
			}
			if !t.FromMe || t.Revoked || t.Type != "text" {
				setErr(ctx, 0, map[string]string{"rule": "only_own_text"})
				return SendOut{}, "invalid_argument"
			}
			if time.Since(time.UnixMilli(t.TS)) > win {
				setErr(ctx, 0, map[string]string{"rule": "edit_window_15min"})
				return SendOut{}, "invalid_argument"
			}
			r := baseReq(ctx, "edit_message", in.SendCommon)
			r.To, r.Kind, r.TargetRef = t.ChatJID, "edit", refOf(t.ID)
			r.Preview, r.Hash, r.Bytes = send.Preview(in.Text), send.NormText(in.Text), int64(len(in.Text))
			r.ReqHash = send.Hash("edit_message", refOf(t.ID), in.Text)
			text, tgt := in.Text, &wa.OutTarget{MessageID: t.WAID, SenderJID: t.Sender, FromMe: true}
			r.Build = func(chat, id string) (wa.OutMessage, error) {
				return wa.OutMessage{Kind: "edit", Text: text, Target: tgt}, nil
			}
			res, e := sd.Svc.Execute(ctx, r)
			return SendOut{Result: res}, errOut(ctx, e)
		})

	addTool(s, d, "mark_as_read",
		"Marca mensagens recebidas como lidas (o remetente pode ver os vistos azuis). Limite próprio por hora.",
		"send", func(ctx context.Context, in MarkReadIn) (MarkReadOut, string) {
			out := MarkReadOut{ChatJID: in.ChatJID}
			chatID, code := chatByJID(ctx, d.DB, in.ChatJID)
			if code != "" {
				return out, code
			}
			if in.UpTo != nil && len(in.MessageRefs) > 0 {
				return out, "invalid_argument"
			}
			type row struct {
				waID, sender string
				ts           int64
			}
			var rows []row
			if len(in.MessageRefs) > 0 {
				if len(in.MessageRefs) > 100 {
					return out, "invalid_argument"
				}
				for _, ref := range in.MessageRefs {
					id, code := resolveMsg(ctx, d.DB, MessageRefIn{Ref: ref})
					if code != "" {
						return out, code
					}
					var rr row
					var cid int64
					var fromMe int
					if d.DB.QueryRowContext(ctx, `SELECT wa_message_id, sender_jid, ts, chat_id, from_me FROM messages WHERE id=?`, id).Scan(&rr.waID, &rr.sender, &rr.ts, &cid, &fromMe) != nil || cid != chatID {
						return out, "invalid_argument"
					}
					if fromMe == 0 {
						rows = append(rows, rr)
					}
				}
			} else {
				upTS := time.Now().UnixMilli()
				if in.UpTo != nil {
					id, code := resolveMsg(ctx, d.DB, *in.UpTo)
					if code != "" {
						return out, code
					}
					var cid int64
					if d.DB.QueryRowContext(ctx, `SELECT ts, chat_id FROM messages WHERE id=?`, id).Scan(&upTS, &cid) != nil || cid != chatID {
						return out, "invalid_argument"
					}
				}
				q, err := d.DB.QueryContext(ctx, `SELECT wa_message_id, sender_jid, ts FROM messages WHERE chat_id=? AND from_me=0 AND ts<=? AND ts > ? - 7*86400000
					ORDER BY ts DESC LIMIT 50`, chatID, upTS, upTS)
				if err != nil {
					return out, "internal"
				}
				for q.Next() {
					var rr row
					_ = q.Scan(&rr.waID, &rr.sender, &rr.ts)
					rows = append(rows, rr)
				}
				q.Close()
			}
			if len(rows) == 0 {
				out.OK = true
				return out, ""
			}
			bySender := map[string]*send.ReadBatch{}
			var batches []send.ReadBatch
			order := []string{}
			for _, rr := range rows {
				b := bySender[rr.sender]
				if b == nil {
					b = &send.ReadBatch{SenderJID: rr.sender}
					bySender[rr.sender] = b
					order = append(order, rr.sender)
				}
				b.IDs = append(b.IDs, rr.waID)
				if t := time.UnixMilli(rr.ts); t.After(b.TS) {
					b.TS = t
				}
			}
			isGroup := strings.HasSuffix(in.ChatJID, "@g.us")
			for _, s := range order {
				b := *bySender[s]
				if !isGroup {
					b.SenderJID = ""
				}
				batches = append(batches, b)
			}
			r := send.Request{Tool: "mark_as_read", KeyID: keyIDFrom(ctx), IP: ipFrom(ctx), DryRun: in.DryRun, To: in.ChatJID, Kind: "read", Read: batches,
				Bytes: int64(len(rows)), ReqHash: send.Hash("mark_as_read", in.ChatJID)}
			res, e := sd.Svc.Execute(ctx, r)
			if e != nil {
				return out, errOut(ctx, e)
			}
			out.OK, out.DryRun, out.Marked, out.AuditID = true, res.DryRun, len(rows), res.AuditID
			return out, ""
		})

	// ---- 4b: média ----
	addTool(s, d, "create_upload",
		"Reserva um envio de ficheiro (para send_media/send_voice_note_audio): devolve URL assinada para PUT (corpo binário) ou POST multipart (campo file). Válida 15 min; o ficheiro é apagado 1 h depois.",
		"media", func(ctx context.Context, in CreateUploadIn) (CreateUploadOut, string) {
			out := CreateUploadOut{}
			mt, _, err := mime.ParseMediaType(in.Mime)
			if err != nil || in.FileName == "" || !allowedUploadMime(mt) {
				return out, "invalid_argument"
			}
			if in.SizeBytes <= 0 {
				return out, "invalid_argument"
			}
			if in.SizeBytes > sd.MaxUpload {
				return out, "media_too_large"
			}
			if in.SHA256 != "" && !regexp.MustCompile(`^[0-9a-fA-F]{64}$`).MatchString(in.SHA256) {
				return out, "invalid_argument"
			}
			method := strings.ToLower(in.Method)
			if method == "" {
				method = "put"
			}
			if method != "put" && method != "multipart" {
				return out, "invalid_argument"
			}
			id := newID("up_")
			now := time.Now()
			exp := now.Add(15 * time.Minute)
			if _, err := d.DB.ExecContext(ctx, `INSERT INTO uploads(upload_id,key_id,file_name,mime,expected_size,expected_sha256,state,created_ts,expires_ts) VALUES(?,?,?,?,?,?,'reserved',?,?)`,
				id, keyIDFrom(ctx), send.SanitizeFileName(in.FileName), mt, in.SizeBytes, nullStr(strings.ToLower(in.SHA256)), now.UnixMilli(), exp.UnixMilli()); err != nil {
				return out, "internal"
			}
			tok, _, err := sd.Signer.Sign(signedurl.Claims{Kind: "u", KeyID: keyIDFrom(ctx), Ref: id, MaxBytes: in.SizeBytes, MIME: mt}, 15*time.Minute)
			if err != nil {
				return out, "internal"
			}
			out.UploadID = id
			out.UploadURL = fmt.Sprintf("%s/u/%s?t=%s", strings.TrimRight(sd.PublicBaseURL, "/"), id, tok)
			out.ExpiresAt = contract.TS(exp.UnixMilli(), d.Loc)
			if method == "put" {
				out.Method, out.Headers = "PUT", map[string]string{"Content-Type": mt}
			} else {
				out.Method, out.Field, out.Headers = "POST", "file", map[string]string{"Content-Type": "multipart/form-data"}
			}
			return out, ""
		})

	addTool(s, d, "send_media",
		"Envia imagem, vídeo, documento, áudio (ficheiro) ou sticker para UM destinatário. Mesmas guardas de send_text; limite de média por hora.",
		"send", func(ctx context.Context, in SendMediaIn) (SendOut, string) {
			kinds := map[string]bool{"image": true, "video": true, "document": true, "audio": true, "sticker": true}
			if !kinds[in.Kind] || len(in.ClientRequestID) > 64 || len([]rune(in.Caption)) > 1024 {
				return SendOut{}, "invalid_argument"
			}
			if in.Caption != "" && (in.Kind == "audio" || in.Kind == "sticker") {
				return SendOut{}, "invalid_argument"
			}
			if in.ViewOnce && in.Kind != "image" && in.Kind != "video" {
				return SendOut{}, "invalid_argument"
			}
			var q *wa.OutQuote
			if in.Quoted != nil {
				t, code := loadTarget(ctx, d.DB, *in.Quoted)
				if code != "" {
					return SendOut{}, code
				}
				q = sd.quote(t)
			}
			data, mt, fname, uploadID, code := d.loadSource(ctx, in.Source)
			if code != "" {
				return SendOut{}, code
			}
			if in.FileName != "" {
				fname = in.FileName
			}
			strip := in.StripMetadata == nil || *in.StripMetadata
			p, e := sd.Conv.Prepare(ctx, in.Kind, data, mt, fname, strip)
			if e != nil {
				return SendOut{}, e.Code
			}
			sha := send.Hash(string(p.Data))
			r := baseReq(ctx, "send_media", in.SendCommon)
			r.To, r.Kind, r.AllowNew = in.To, in.Kind, true
			r.Preview = send.Preview(in.Caption)
			if r.Preview == "" {
				r.Preview = "[" + in.Kind + "]"
			}
			r.Hash, r.Bytes = sha, int64(len(p.Data))
			r.ReqHash = send.Hash("send_media", in.To, in.Kind, sha, in.Caption, fmt.Sprint(in.ViewOnce))
			kind, caption, viewOnce := in.Kind, in.Caption, in.ViewOnce
			r.Build = func(chat, id string) (wa.OutMessage, error) {
				return wa.OutMessage{Kind: kind, Quote: q, Media: &wa.OutMedia{Data: p.Data, Mime: p.Mime, FileName: p.FileName, Caption: caption, Seconds: p.Seconds,
					Width: p.Width, Height: p.Height, Thumb: p.Thumb, ViewOnce: viewOnce, Animated: p.Animated}}, nil
			}
			res, e := sd.Svc.Execute(ctx, r)
			if e == nil && !res.DryRun && uploadID != "" {
				_, _ = d.DB.ExecContext(ctx, `UPDATE uploads SET state='used' WHERE upload_id=?`, uploadID)
			}
			return SendOut{Result: res, Media: &SentMediaMeta{MIME: p.Mime, SizeBytes: len(p.Data), SHA256: mediaSHA(p.Data)}}, errOut(ctx, e)
		})

	addTool(s, d, "send_voice_note_audio",
		"Envia um áudio existente como NOTA DE VOZ (convertido para ogg/opus mono 48 kHz com forma de onda). Sem TTS. Mesmas guardas; limite de notas de voz por hora.",
		"send", func(ctx context.Context, in VoiceIn) (SendOut, string) {
			if len(in.ClientRequestID) > 64 {
				return SendOut{}, "invalid_argument"
			}
			var q *wa.OutQuote
			if in.Quoted != nil {
				t, code := loadTarget(ctx, d.DB, *in.Quoted)
				if code != "" {
					return SendOut{}, code
				}
				q = sd.quote(t)
			}
			data, mt, fname, uploadID, code := d.loadSource(ctx, in.Source)
			if code != "" {
				return SendOut{}, code
			}
			p, e := sd.Conv.Prepare(ctx, "ptt", data, mt, fname, true)
			if e != nil {
				return SendOut{}, e.Code
			}
			r := voiceReq(ctx, "send_voice_note_audio", in.To, in.SendCommon)
			r.ReqHash = send.Hash("send_voice_note_audio", in.To, send.Hash(string(data)))
			out, code := sd.sendVoice(ctx, r, q, p)
			if code == "" && !out.DryRun && uploadID != "" {
				_, _ = d.DB.ExecContext(ctx, `UPDATE uploads SET state='used' WHERE upload_id=?`, uploadID)
			}
			return out, code
		})

	addTool(s, d, "send_voice_note_tts",
		"Gera fala a partir de um texto (voz sintética, serviço local) e envia-a como NOTA DE VOZ para UM destinatário. Só quando o dono pediu. Mesmas guardas e limite por hora de send_voice_note_audio. Pode demorar minutos (textos longos ou modelo descarregado): use sempre client_request_id e, se a chamada expirar, repita com o MESMO. dry_run valida as guardas sem gerar áudio.",
		"send", func(ctx context.Context, in VoiceTTSIn) (VoiceTTSOut, string) {
			if !validText(in.Texto, maxText) || len(in.ClientRequestID) > 64 {
				return VoiceTTSOut{}, "invalid_argument"
			}
			if e := sd.TTS.Check(); e != nil {
				return VoiceTTSOut{}, d.ttsErr(ctx, e)
			}
			var q *wa.OutQuote
			if in.Quoted != nil {
				t, code := loadTarget(ctx, d.DB, *in.Quoted)
				if code != "" {
					return VoiceTTSOut{}, code
				}
				q = sd.quote(t)
			}
			r := voiceReq(ctx, "send_voice_note_tts", in.To, in.SendCommon)
			// hash do pedido e não do áudio, que varia entre gerações
			r.ReqHash = send.Hash("send_voice_note_tts", in.To, in.Texto)
			// guardas e idempotência antes de gastar GPU; a geração corre fora da fila de envio e, por isso,
			// sendVoice volta a verificar tudo
			pre := r
			pre.Preview, pre.DryRun, pre.Preflight = "[nota de voz TTS]", true, !in.DryRun
			res, e := sd.Svc.Execute(ctx, pre)
			if e != nil || in.DryRun || res.Duplicate {
				return VoiceTTSOut{SendOut: SendOut{Result: res}}, errOut(ctx, e)
			}
			au, te := sd.TTS.Speak(ctx, in.Texto)
			if te != nil {
				return VoiceTTSOut{}, d.ttsErr(ctx, te)
			}
			p, e := sd.Conv.Prepare(ctx, "ptt", au.Data, "audio/ogg", "", true)
			if e != nil {
				switch e.Code { // o áudio não veio do cliente: a culpa não é de um argumento
				case "invalid_argument":
					return VoiceTTSOut{}, d.ttsErr(ctx, &tts.Err{Code: "tts_error", Rule: "invalid_audio"})
				case "media_too_large":
					return VoiceTTSOut{}, d.ttsErr(ctx, &tts.Err{Code: "tts_text_too_long", Rule: "audio_too_large"})
				}
				return VoiceTTSOut{}, e.Code
			}
			out, code := sd.sendVoice(ctx, r, q, p)
			if out.Duplicate { // outro pedido igual enviou primeiro: este áudio não é o que foi enviado
				return VoiceTTSOut{SendOut: SendOut{Result: out.Result}}, code
			}
			return VoiceTTSOut{SendOut: out, TTSGenerationS: au.GenerationS, TTSCold: au.Cold}, code
		})

	// ---- administração ----
	addTool(s, d, "get_send_quota",
		"Limites de envio configurados, utilização atual e quando as janelas reabrem. Sem parâmetros.",
		"admin_read", func(ctx context.Context, _ NoIn) (send.QuotaReport, string) {
			rep := sd.Svc.Report(ctx)
			if sd.Groups != nil {
				rep.Groups = sd.Groups.Report(ctx)
			}
			return rep, ""
		})

	addTool(s, d, "get_audit_log",
		"Registo de todas as tentativas de envio (enviadas, bloqueadas, falhadas), mais recentes primeiro. content_preview (≤ 80 car.) vem em untrusted_content.",
		"admin_read", func(ctx context.Context, in AuditIn) (AuditOut, string) {
			out := AuditOut{Notice: contract.UntrustedNotice, Entries: []AuditEntry{}}
			limit := clampLimit(in.Limit, 50, 100)
			if limit < 0 {
				return out, "invalid_argument"
			}
			q := `SELECT id, ts, key_id, tool, to_jid, recipient_kind, message_id, content_kind, content_sha256, bytes, outcome, block_reason, limit_exempt, client_request_id, latency_ms, content_preview,
				participants, participants_new, targets FROM send_audit WHERE 1=1`
			var args []any
			if in.Since != "" {
				v, ok := parseTSIn(in.Since)
				if !ok {
					return out, "invalid_argument"
				}
				q += ` AND ts >= ?`
				args = append(args, v)
			}
			if in.Until != "" {
				v, ok := parseTSIn(in.Until)
				if !ok {
					return out, "invalid_argument"
				}
				q += ` AND ts <= ?`
				args = append(args, v)
			}
			if in.Outcome != "" {
				if in.Outcome != "sent" && in.Outcome != "blocked" && in.Outcome != "failed" && in.Outcome != "pending" {
					return out, "invalid_argument"
				}
				q += ` AND outcome=?`
				args = append(args, in.Outcome)
			}
			for col, v := range map[string]string{"to_jid": in.ChatJID, "tool": in.Tool, "key_id": in.KeyID} {
				if v != "" {
					q += ` AND ` + col + `=?`
					args = append(args, v)
				}
			}
			if in.Cursor != "" {
				c, ok := decCursor(in.Cursor)
				if !ok {
					return out, "invalid_argument"
				}
				q += ` AND id < ?`
				args = append(args, c.ID)
			}
			// a lista de exclusão também esconde a auditoria desses chats
			q += ` AND to_jid NOT IN (SELECT jid FROM chats WHERE mcp_denied=1) ORDER BY id DESC LIMIT ?`
			args = append(args, limit+1)
			denied := deniedJIDs(ctx, d.DB) // antes da consulta principal (não aninhar com a ligação ocupada)
			rows, err := d.DB.QueryContext(ctx, q, args...)
			if err != nil {
				return out, "internal"
			}
			defer rows.Close()
			for rows.Next() {
				var e AuditEntry
				var msgID sql.NullInt64
				var sha, reason, exempt, crid, preview, targets sql.NullString
				var bytes, lat, parts, partsNew sql.NullInt64
				var ts int64
				if err := rows.Scan(&e.AuditID, &ts, &e.KeyID, &e.Tool, &e.ChatJID, &e.RecipientKind, &msgID, &e.ContentKind, &sha, &bytes, &e.Outcome, &reason, &exempt, &crid, &lat, &preview,
					&parts, &partsNew, &targets); err != nil {
					return out, "internal"
				}
				e.Participants, e.ParticipantsNew = int(parts.Int64), int(partsNew.Int64)
				if targets.String != "" {
					for _, j := range strings.Split(targets.String, ",") {
						if denied[j] { // a lista de exclusão também esconde participantes de grupo
							j = "[excluído]"
						}
						e.Targets = append(e.Targets, j)
					}
				}
				e.TS = contract.TS(ts, d.Loc)
				if msgID.Valid {
					e.MessageRef = refOf(msgID.Int64)
				}
				e.ContentSHA256, e.BlockReason, e.LimitExempt, e.ClientRequestID = sha.String, reason.String, exempt.String, crid.String
				e.Bytes, e.LatencyMS = bytes.Int64, lat.Int64
				e.Untrusted.ContentPreview = preview.String
				out.Entries = append(out.Entries, e)
			}
			if len(out.Entries) > limit {
				out.Entries = out.Entries[:limit]
				last := out.Entries[limit-1]
				out.NextCursor = encCursor(cursorData{ID: last.AuditID})
			}
			return out, ""
		})

	addTool(s, d, "engage_kill_switch",
		"ATIVA o kill switch (bloqueia todos os envios imediatamente). Só ativa: desativar é local, feito pelo dono. mode=halt também desliga do WhatsApp.",
		"send", func(ctx context.Context, in KillIn) (KillOut, string) {
			mode := in.Mode
			if mode == "" {
				mode = "read_only"
			}
			if (mode != "read_only" && mode != "halt") || strings.TrimSpace(in.Reason) == "" || len([]rune(in.Reason)) > 200 {
				return KillOut{}, "invalid_argument"
			}
			st, err := d.KS.Engage(ctx, mode, in.Reason, "key:"+keyIDFrom(ctx))
			if err != nil {
				return KillOut{}, "internal"
			}
			if st.State == "halt" && sd.Halt != nil {
				sd.Halt()
			}
			if d.Log != nil {
				d.Log.Error("ALERTA CRÍTICO: kill switch ativado por chave API", "state", st.State, "key_id", keyIDFrom(ctx))
			}
			return KillOut{State: st.State, Since: contract.TS(st.Since, d.Loc), Reason: st.Reason}, ""
		})

	if sd.Groups != nil {
		registerGroupAdmin(s, d)
	}
}

// deniedJIDs: JIDs na lista de exclusão (para esconder participantes de grupo na auditoria).
func deniedJIDs(ctx context.Context, db *sql.DB) map[string]bool {
	out := map[string]bool{}
	rows, err := db.QueryContext(ctx, `SELECT jid FROM chats WHERE mcp_denied=1`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var j string
		if rows.Scan(&j) == nil {
			out[j] = true
		}
	}
	return out
}

func mediaSHA(b []byte) string {
	h := sha256Sum(b)
	return hex.EncodeToString(h[:])
}

func allowedUploadMime(mt string) bool {
	for _, p := range []string{"image/", "video/", "audio/", "application/", "text/"} {
		if strings.HasPrefix(mt, p) {
			return true
		}
	}
	return false
}

func sha256Sum(b []byte) [32]byte { return sha256pkg.Sum256(b) }
