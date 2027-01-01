package wa

import (
	"context"
	"time"
)

// Etapa 4 — envio. O SendClient só é usado por internal/send, depois de TODAS as guardas
// (kill switch, validação, quotas, limites, auditoria). Nenhum outro pacote envia.

// OutQuote — mensagem citada (resposta).
type OutQuote struct {
	MessageID string
	SenderJID string // remetente da citada (o próprio, se from_me)
	Text      string // texto/legenda da citada (só para a pré-visualização da citação)
}

// OutTarget — alvo de reação/edição.
type OutTarget struct {
	MessageID string
	SenderJID string
	FromMe    bool
}

type OutMedia struct {
	Data     []byte
	Mime     string
	FileName string
	Caption  string
	Seconds  int
	Waveform []byte
	Width    int
	Height   int
	Thumb    []byte // JPEG
	ViewOnce bool
	Animated bool // sticker animado
}

// OutMessage — mensagem canónica a enviar. Kind: text|image|video|document|audio|ptt|sticker|reaction|edit.
type OutMessage struct {
	Kind     string
	ChatJID  string
	ID       string // gerado antes (fica no outbox: recuperação sem reenviar)
	Text     string
	Mentions []string
	Quote    *OutQuote
	Media    *OutMedia
	Target   *OutTarget
	Emoji    string
}

// SentMessage — resposta do servidor + bruto (formato events.Message) para gravar no arquivo.
type SentMessage struct {
	ID      string
	TS      time.Time
	ChatJID string
	Raw     Event // EvMessage pronto a gravar em raw_events (sent_via=wa-mcp)
}

type SendClient interface {
	NewMessageID() string
	Send(ctx context.Context, m OutMessage) (SentMessage, error)
	MarkRead(ctx context.Context, chatJID, senderJID string, ids []string, ts time.Time) error
	// Send, MarkRead e ResolvePhone devolvem *SendError quando a falha vem da biblioteca ou do servidor.
	// ResolvePhone: IsOnWhatsApp para um único número E.164 (conta para a quota de novos). Devolve o JID do número (PN)
	// quando o servidor o dá.
	ResolvePhone(ctx context.Context, e164 string) (jid string, onWA bool, err error)
	IsConnected() bool
	OwnJIDs() (pn, lid string)
}
