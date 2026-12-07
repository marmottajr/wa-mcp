package mcpserver

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/text/runes"
	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"

	"wa-mcp/internal/contract"
)

// ---------- cursores (opacos, válidos 24 h; os filtros são sempre reaplicados) ----------

type cursorData struct {
	TS  int64 `json:"t,omitempty"`
	ID  int64 `json:"i,omitempty"`
	Off int   `json:"o,omitempty"`
	Exp int64 `json:"e"`
}

func encCursor(c cursorData) string {
	c.Exp = time.Now().Add(24 * time.Hour).Unix()
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decCursor(s string) (*cursorData, bool) {
	if s == "" {
		return nil, true
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(b) > 256 {
		return nil, false
	}
	var c cursorData
	if json.Unmarshal(b, &c) != nil || c.Exp < time.Now().Unix() || c.Off < 0 {
		return nil, false
	}
	return &c, true
}

// ---------- timestamps de entrada: ISO-8601 com offset ou epoch ms ----------

func parseTSIn(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, true
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
		return n, true
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0, false
	}
	return t.UnixMilli(), true
}

func clampLimit(n, def, max int) int {
	if n <= 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}

// ---------- refs ----------

func refOf(id int64) string { return "m_" + strconv.FormatInt(id, 10) }

func parseRef(s string) (int64, bool) {
	if !strings.HasPrefix(s, "m_") {
		return 0, false
	}
	n, err := strconv.ParseInt(s[2:], 10, 64)
	return n, err == nil && n > 0
}

// MessageRefIn — {ref} ou {chat_jid, message_id[, sender_jid]}.
type MessageRefIn struct {
	Ref       string `json:"ref,omitempty" jsonschema:"ref opaca devolvida pelas outras ferramentas (ex. m_123)"`
	ChatJID   string `json:"chat_jid,omitempty" jsonschema:"alternativa ao ref: JID do chat"`
	MessageID string `json:"message_id,omitempty" jsonschema:"alternativa ao ref: ID WhatsApp da mensagem"`
	SenderJID string `json:"sender_jid,omitempty" jsonschema:"opcional: remetente, se houver ambiguidade num grupo"`
}

// resolveMsg devolve messages.id respeitando a lista de exclusão.
func resolveMsg(ctx context.Context, db *sql.DB, r MessageRefIn) (int64, string) {
	var id int64
	var denied int
	var err error
	switch {
	case r.Ref != "":
		n, ok := parseRef(r.Ref)
		if !ok {
			return 0, "invalid_argument"
		}
		err = db.QueryRowContext(ctx, `SELECT m.id, c.mcp_denied FROM messages m JOIN chats c ON c.id=m.chat_id WHERE m.id=?`, n).Scan(&id, &denied)
	case r.ChatJID != "" && r.MessageID != "":
		q := `SELECT m.id, c.mcp_denied FROM messages m JOIN chats c ON c.id=m.chat_id WHERE c.jid=? AND m.wa_message_id=?`
		args := []any{r.ChatJID, r.MessageID}
		if r.SenderJID != "" {
			q += ` AND m.sender_jid=?`
			args = append(args, r.SenderJID)
		}
		err = db.QueryRowContext(ctx, q+` ORDER BY m.id LIMIT 1`, args...).Scan(&id, &denied)
	default:
		return 0, "invalid_argument"
	}
	if err == sql.ErrNoRows {
		return 0, "not_found"
	}
	if err != nil {
		return 0, "internal"
	}
	if denied == 1 {
		return 0, "chat_denied"
	}
	return id, ""
}

// chatByJID devolve chats.id respeitando a lista de exclusão.
func chatByJID(ctx context.Context, db *sql.DB, jid string) (int64, string) {
	if !validJID(jid) {
		return 0, "invalid_argument"
	}
	var id int64
	var denied int
	err := db.QueryRowContext(ctx, `SELECT id, mcp_denied FROM chats WHERE jid=?`, jid).Scan(&id, &denied)
	if err == sql.ErrNoRows {
		return 0, "not_found"
	}
	if err != nil {
		return 0, "internal"
	}
	if denied == 1 {
		return 0, "chat_denied"
	}
	return id, ""
}

func validJID(s string) bool {
	if len(s) < 5 || len(s) > 128 || strings.ContainsAny(s, " \t\n:") {
		return false
	}
	at := strings.IndexByte(s, '@')
	return at > 0 && at < len(s)-1
}

func phoneOf(jid string) string {
	if strings.HasSuffix(jid, "@s.whatsapp.net") {
		return "+" + strings.SplitN(jid, "@", 2)[0]
	}
	return ""
}

func tsPtr(v sql.NullInt64, loc *time.Location) *contract.Timestamp {
	if !v.Valid || v.Int64 <= 0 {
		return nil
	}
	t := contract.TS(v.Int64, loc)
	return &t
}

func ns(v sql.NullString) string { return v.String }

// fold: minúsculas sem acentos (pesquisa por nome).
// Os transformadores de golang.org/x/text guardam estado interno e NÃO podem ser usados por
// várias goroutines ao mesmo tempo (cada pedido MCP corre na sua goroutine). Usa-se um sync.Pool:
// cada chamada tira um transformador exclusivo e devolve-o no fim. transform.String faz Reset().
var folderPool = sync.Pool{New: func() any {
	return transform.Chain(norm.NFD, runes.Remove(runes.In(unicode.Mn)), norm.NFC)
}}

func fold(s string) string {
	t := folderPool.Get().(transform.Transformer)
	defer folderPool.Put(t)
	out, _, err := transform.String(t, strings.ToLower(s))
	if err != nil {
		return strings.ToLower(s)
	}
	return out
}

func digits(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}
