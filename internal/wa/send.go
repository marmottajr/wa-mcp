package wa

import (
	"context"
	"time"
)

// Stage 4 — sending. SendClient is only used by internal/send, after ALL the guards
// (kill switch, validation, quotas, limits, auditing). No other package sends.

// OutQuote — quoted message (reply).
type OutQuote struct {
	MessageID string
	SenderJID string // sender of the quoted message (self, if from_me)
	Text      string // text/caption of the quoted message (only for the quote preview)
}

// OutTarget — target of a reaction/edit.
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
	Animated bool // animated sticker
}

// OutMessage — canonical message to send. Kind: text|image|video|document|audio|ptt|sticker|reaction|edit.
type OutMessage struct {
	Kind     string
	ChatJID  string
	ID       string // generated beforehand (kept in the outbox: recovery without resending)
	Text     string
	Mentions []string
	Quote    *OutQuote
	Media    *OutMedia
	Target   *OutTarget
	Emoji    string
}

// SentMessage — server response + raw (events.Message format) to store in the archive.
type SentMessage struct {
	ID      string
	TS      time.Time
	ChatJID string
	Raw     Event // EvMessage ready to store in raw_events (sent_via=wa-mcp)
}

type SendClient interface {
	NewMessageID() string
	Send(ctx context.Context, m OutMessage) (SentMessage, error)
	MarkRead(ctx context.Context, chatJID, senderJID string, ids []string, ts time.Time) error
	// ResolvePhone: IsOnWhatsApp for a single E.164 number (counts toward the new-contacts quota).
	ResolvePhone(ctx context.Context, e164 string) (jid string, onWA bool, err error)
	IsConnected() bool
	OwnJIDs() (pn, lid string)
}
