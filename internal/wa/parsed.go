package wa

import "time"

// Canonical types produced by the adapter's decoder (internal/wa/whatsmeow/decode.go)
// and consumed by ingestion (internal/ingest/process). No other package sees protobufs.
//
// All text here (Text, Caption, FileName, PushName, names…) is UNTRUSTED CONTENT: ingestion
// only stores it; it never interprets it or uses it to decide actions.

// MsgInfo — trusted metadata (comes from the protocol, not from the content).
type MsgInfo struct {
	ChatJID      string
	ChatAltJID   string // DM: the chat's alternative JID (PN↔LID), if known
	SenderJID    string
	SenderAltJID string
	FromMe       bool
	IsGroup      bool
	IsBroadcast  bool
	WAMessageID  string
	TS           time.Time
	PushName     string // untrusted
	SenderDevice int    // 0 = primary phone
	FromHistory  bool   // set by ingestion for history sync items
	SentVia      string // "wa-mcp" if it was sent by this service (Stage 4)
}

// Media — reference for downloading (media_key is sensitive; never leaves via MCP).
type Media struct {
	Kind          string // image|video|gif|ptv|audio|ptt|document|sticker
	Mimetype      string
	FileName      string
	FileLength    int64
	FileSHA256    []byte
	FileEncSHA256 []byte
	MediaKey      []byte
	DirectPath    string
	MediaKeyTS    int64
	Width         int
	Height        int
	DurationS     int
	PageCount     int
	Waveform      []byte
	IsAnimated    bool
	Thumbnail     []byte
}

type Location struct {
	Lat, Lon  float64
	AccuracyM float64
	Name      string
	Address   string
	URL       string
	IsLive    bool
}

type ContactCard struct {
	DisplayName string
	VCard       string
}

type Poll struct {
	Question        string
	Options         []string
	SelectableCount int
}

type Reaction struct {
	ReactorJID string
	Emoji      string // "" = removed
	TS         time.Time
}

// Message — message with content (or system event) to store in messages.
type Message struct {
	Type             string // text|image|video|gif|ptv|audio|ptt|document|sticker|location|live_location|contact|contacts|poll|system|revoked|unknown
	Text             string
	Caption          string
	QuotedID         string
	QuotedSender     string
	QuotedSnapshot   []byte // protobuf of the quoted message (copy)
	Mentions         []string
	IsForwarded      bool
	ForwardingScore  int
	IsViewOnce       bool
	EphemeralSeconds int
	LinkPreviewJSON  string
	SystemEventJSON  string
	Media            *Media
	Location         *Location
	Contacts         []ContactCard
	Poll             *Poll
	// History sync only:
	Status    string // pending|server_ack|delivered|read|played
	Starred   bool
	Revoked   bool // "deleted for everyone" stub
	Reactions []Reaction
}

// Mutation — changes an existing message (may arrive before it: out of order).
type Mutation struct {
	Kind         string // edit|revoke|reaction|ephemeral_setting|unsupported
	TargetChat   string
	TargetSender string // sender of the target message (empty = infer)
	TargetFromMe bool
	TargetID     string
	Text         string // edit
	Caption      string // edit
	Emoji        string // reaction ("" = removed)
	Seconds      int    // ephemeral_setting
	Detail       string // unsupported: type name
}

// Parsed — result of decoding a message (live or from history).
type Parsed struct {
	Info     MsgInfo
	Msg      *Message  // non-nil if it is a message to store
	Mut      *Mutation // non-nil if it is a mutation
	Ignored  string    // protocol message with no archival value (e.g. "sender_key_distribution")
	Edited   bool      // live: events.Message.IsEdit
	EditTS   time.Time
	RawProto []byte // protobuf of the unwrapped message (for reprocessing/inspection)
}

// Receipt — delivery/read receipt.
type Receipt struct {
	ChatJID   string
	SenderJID string // who read/received it
	FromMe    bool   // receipt emitted by another of my own devices (read on the phone)
	IDs       []string
	Type      string // delivered|read|played|other
	TS        time.Time
}

// HistoryConversation — a chat from the history sync.
type HistoryConversation struct {
	ChatJID          string
	ChatAltJID       string // PN↔LID of the chat, if WhatsApp provided it
	Name             string // untrusted
	EphemeralSeconds int
	Archived         bool
	Pinned           bool
	MutedUntilMS     int64
	UnreadCount      int
	LastMsgTS        int64
	Participants     []Participant
	Messages         []Parsed
	Errors           int // messages that could not be decoded
}

type Participant struct {
	JID  string
	Role string // member|admin|superadmin
}

type HistoryBatch struct {
	SyncType      string
	Conversations []HistoryConversation
	PushNames     []PushName
	LIDMappings   [][2]string // {lid, pn}
}

type PushName struct {
	JID  string
	Name string // untrusted
}

// OtherInfo — "other" events useful to ingestion (contacts, names, groups, media retry).
type OtherInfo struct {
	Kind        string // contact|push_name|group_info|media_retry|picture|unknown
	JID         string
	AltJID      string
	Name        string // untrusted
	FirstName   string
	Removed     bool    // contact: the contact left the address book (empty action)
	GroupName   *string // untrusted
	GroupTopic  *string // untrusted
	Join, Leave []string
	Promote     []string
	Demote      []string
	TS          time.Time
	MediaRetry  *MediaRetry
}

// ContactEntry — what the library knows about a contact (untrusted names).
// AgendaName/AgendaFirst come from the primary phone's app state (address-book name).
type ContactEntry struct {
	JID          string `json:"jid"`
	AltJID       string `json:"alt_jid,omitempty"` // LID↔PN of the same contact, if the library maps it
	AgendaName   string `json:"agenda_name,omitempty"`
	AgendaFirst  string `json:"agenda_first,omitempty"`
	BusinessName string `json:"business_name,omitempty"`
	PushName     string `json:"push_name,omitempty"`
}

// ContactsSnapshot — a batch of the library's contact state (stored as raw
// "other:ContactsSnapshot"; ingestion applies it like any other event).
type ContactsSnapshot struct {
	TakenNS  int64          `json:"taken_ns"` // makes each batch unique (raw storage dedupes by content)
	Contacts []ContactEntry `json:"contacts"`
}

// MediaRetry — the phone's response to a re-upload request (§1.10, media retry).
type MediaRetry struct {
	MessageID string
	ChatJID   string
	SenderJID string
	FromMe    bool
	Raw       []byte // serialised event: the adapter decrypts it with the media_key
}

// GroupMeta — group information requested from the server.
type GroupMeta struct {
	JID          string
	Name         string // untrusted
	Topic        string // untrusted
	CreatedTS    int64
	CreatorJID   string
	Announce     bool
	EphemeralSec int
	ParentJID    string
	IsCommunity  bool
	Participants []Participant
}

// MediaDownloadRef — what is needed to download a media item.
type MediaDownloadRef struct {
	Kind          string
	DirectPath    string
	MediaKey      []byte
	FileSHA256    []byte
	FileEncSHA256 []byte
	FileLength    int64
	// For media retry:
	MessageID string
	ChatJID   string
	SenderJID string
	FromMe    bool
	IsGroup   bool
}

// Source: "history_sync" for mutations coming from history (marked by the decoder), otherwise "live".
func (i MsgInfo) Source() string {
	if i.FromHistory {
		return "history_sync"
	}
	return "live"
}
