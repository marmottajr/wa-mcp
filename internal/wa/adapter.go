// Package wa defines the WAAdapter layer (§1.4): the rest of the system never imports the library.
//
// DESIGN NOTE (Stage 1): this interface has NO message-sending methods.
// It structurally guarantees the "zero messages sent" criterion until Stage 4, where
// a separate SendAdapter will be introduced behind the guards of internal/send.
package wa

import (
	"context"
	"time"
)

// EventKind — canonical events (independent of the library).
type EventKind string

const (
	EvConnected         EventKind = "connected"
	EvDisconnected      EventKind = "disconnected"
	EvKeepAliveTimeout  EventKind = "keepalive_timeout"
	EvKeepAliveRestored EventKind = "keepalive_restored"
	EvLoggedOut         EventKind = "logged_out"
	EvStreamReplaced    EventKind = "stream_replaced"
	EvTemporaryBan      EventKind = "temp_ban"
	EvConnectFailure    EventKind = "connect_failure"
	EvClientOutdated    EventKind = "client_outdated"
	EvAppStateError     EventKind = "app_state_sync_error"
	EvOfflineSyncDone   EventKind = "offline_sync_completed"
	EvPairSuccess       EventKind = "pair_success"
	EvMessage           EventKind = "message"
	EvUndecryptable     EventKind = "undecryptable"
	EvReceipt           EventKind = "receipt"
	EvHistorySync       EventKind = "history_sync"
	EvOther             EventKind = "other" // stored in raw_events with the original type
)

// Event — canonical envelope. Payload is the serialised event (format in PayloadFormat).
type Event struct {
	Kind          EventKind
	Subtype       string // name of the original type (e.g. "events.GroupInfo")
	WAMessageID   string
	ChatJID       string
	SenderJID     string
	EventTS       time.Time
	Payload       []byte // serialised (not compressed); ingestion compresses it
	PayloadFormat string
	Detail        string // reason/code (no message content)
	IsLogout      bool   // ConnectFailure with a logout code
	BanExpire     time.Duration
	LastSuccess   time.Time // KeepAliveTimeout: last keepalive that got a response
	// History sync
	HistoryType     string
	HistoryChunk    int
	HistoryProgress int
	HistoryConvs    int
	HistoryMsgs     int
	AppStateName    string
	// DedupeSuffix distinguishes message events with the same id but different content (sender key vs. content).
	DedupeSuffix string
}

// Handler is called SYNCHRONOUSLY; the adapter only acknowledges (ack) to WhatsApp after
// the handler returns (SynchronousAck) → the event is stored before the ack (no losses).
type Handler func(ctx context.Context, ev Event) error

type QRItem struct {
	Code    string // QR content (not a long-lived secret, but equivalent to owning the account while valid)
	Timeout time.Duration
	Event   string // "code" | "success" | "timeout" | "error" | ...
}

type Adapter interface {
	IsPaired() bool
	OwnJID() string
	SetHandler(h Handler)
	// StartPairing starts QR pairing. The channel emits codes until success/timeout.
	StartPairing(ctx context.Context) (<-chan QRItem, error)
	// PairPhone requests an 8-character code (alternative to QR); requires an active StartPairing.
	PairPhone(ctx context.Context, phoneE164 string) (string, error)
	Connect(ctx context.Context) error
	Disconnect()
	IsConnected() bool
	RequestAppStateRecovery(ctx context.Context, name string) error
	Version() string
	Close() error
}

// MediaClient — media and metadata operations used by the Stage 2 workers.
// Still has no MESSAGE-sending method at all (the media retry request is a protocol
// receipt asking the phone to re-upload the media; it is not shown to anyone).
type MediaClient interface {
	DownloadMedia(ctx context.Context, ref MediaDownloadRef) ([]byte, error)
	SendMediaRetry(ctx context.Context, ref MediaDownloadRef) error
	DecryptMediaRetry(raw []byte, mediaKey []byte) (directPath string, err error)
	GroupInfo(ctx context.Context, jid string) (*GroupMeta, error)
	IsConnected() bool
}

// Canonical download errors.
type MediaError string

func (e MediaError) Error() string { return string(e) }

const (
	ErrMediaGone        MediaError = "media_gone"         // 403/404/410 on the CDN → media retry
	ErrMediaCorrupt     MediaError = "media_corrupt"      // invalid hash/MAC
	ErrMediaNotOnPhone  MediaError = "media_not_on_phone" // media retry response: no longer exists
	ErrMediaNoReference MediaError = "media_no_reference" // no direct_path/media_key
)
