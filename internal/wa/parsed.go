package wa

import "time"

// Tipos canónicos produzidos pelo descodificador do adaptador (internal/wa/whatsmeow/decode.go)
// e consumidos pela ingestão (internal/ingest/process). Nenhum outro pacote vê protobufs.
//
// Todo o texto aqui (Text, Caption, FileName, PushName, nomes…) é CONTEÚDO NÃO CONFIÁVEL: a ingestão
// só o grava; nunca o interpreta nem o usa para decidir ações.

// MsgInfo — metadados confiáveis (vêm do protocolo, não do conteúdo).
type MsgInfo struct {
	ChatJID      string
	ChatAltJID   string // DM: o JID alternativo do chat (PN↔LID), se conhecido
	SenderJID    string
	SenderAltJID string
	FromMe       bool
	IsGroup      bool
	IsBroadcast  bool
	WAMessageID  string
	TS           time.Time
	PushName     string // não confiável
	SenderDevice int    // 0 = telemóvel principal
	FromHistory  bool   // definido pela ingestão para itens do history sync
	SentVia      string // "wa-mcp" se foi enviada por este serviço (Etapa 4)
}

// Media — referência para descarregar (media_key é sensível; nunca sai pelo MCP).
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
	Emoji      string // "" = removida
	TS         time.Time
}

// Message — mensagem com conteúdo (ou evento de sistema) a guardar em messages.
type Message struct {
	Type             string // text|image|video|gif|ptv|audio|ptt|document|sticker|location|live_location|contact|contacts|poll|system|revoked|unknown
	Text             string
	Caption          string
	QuotedID         string
	QuotedSender     string
	QuotedSnapshot   []byte // protobuf da mensagem citada (cópia)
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
	// Só no history sync:
	Status    string // pending|server_ack|delivered|read|played
	Starred   bool
	Revoked   bool // stub de "apagada para todos"
	Reactions []Reaction
}

// Mutation — altera uma mensagem existente (pode chegar antes dela: fora de ordem).
type Mutation struct {
	Kind         string // edit|revoke|reaction|ephemeral_setting|unsupported
	TargetChat   string
	TargetSender string // remetente da mensagem alvo (vazio = deduzir)
	TargetFromMe bool
	TargetID     string
	Text         string // edit
	Caption      string // edit
	Emoji        string // reaction ("" = removida)
	Seconds      int    // ephemeral_setting
	Detail       string // unsupported: nome do tipo
}

// Parsed — resultado da descodificação de uma mensagem (ao vivo ou do histórico).
type Parsed struct {
	Info     MsgInfo
	Msg      *Message  // não nil se é mensagem a guardar
	Mut      *Mutation // não nil se é mutação
	Ignored  string    // protocolo sem valor de arquivo (ex.: "sender_key_distribution")
	Edited   bool      // ao vivo: events.Message.IsEdit
	EditTS   time.Time
	RawProto []byte // protobuf da mensagem desembrulhada (para reprocessar/inspecionar)
}

// Receipt — recibo de entrega/leitura.
type Receipt struct {
	ChatJID   string
	SenderJID string // quem leu/recebeu
	FromMe    bool   // recibo emitido por outro dispositivo meu (li no telemóvel)
	IDs       []string
	Type      string // delivered|read|played|other
	TS        time.Time
}

// HistoryConversation — um chat do history sync.
type HistoryConversation struct {
	ChatJID          string
	ChatAltJID       string // PN↔LID do chat, se o WhatsApp o deu
	Name             string // não confiável
	EphemeralSeconds int
	Archived         bool
	Pinned           bool
	MutedUntilMS     int64
	UnreadCount      int
	LastMsgTS        int64
	Participants     []Participant
	Messages         []Parsed
	Errors           int // mensagens que não foi possível descodificar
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
	Name string // não confiável
}

// OtherInfo — eventos "other" úteis à ingestão (contactos, nomes, grupos, media retry).
type OtherInfo struct {
	Kind        string // contact|push_name|group_info|media_retry|picture|unknown
	JID         string
	AltJID      string
	Name        string // não confiável
	FirstName   string
	Removed     bool    // contact: o contacto saiu da agenda (ação vazia)
	GroupName   *string // não confiável
	GroupTopic  *string // não confiável
	Join, Leave []string
	Promote     []string
	Demote      []string
	TS          time.Time
	MediaRetry  *MediaRetry
}

// ContactEntry — o que a biblioteca sabe de um contacto (nomes não confiáveis).
// AgendaName/AgendaFirst vêm do app state do telemóvel principal (nome na agenda).
type ContactEntry struct {
	JID          string `json:"jid"`
	AltJID       string `json:"alt_jid,omitempty"` // LID↔PN do mesmo contacto, se a biblioteca o mapeia
	AgendaName   string `json:"agenda_name,omitempty"`
	AgendaFirst  string `json:"agenda_first,omitempty"`
	BusinessName string `json:"business_name,omitempty"`
	PushName     string `json:"push_name,omitempty"`
}

// ContactsSnapshot — um lote do estado de contactos da biblioteca (gravado como bruto
// "other:ContactsSnapshot"; a ingestão aplica-o como qualquer outro evento).
type ContactsSnapshot struct {
	TakenNS  int64          `json:"taken_ns"` // torna cada lote único (o bruto deduplica por conteúdo)
	Contacts []ContactEntry `json:"contacts"`
}

// MediaRetry — resposta do telemóvel a um pedido de re-upload (§1.10, media retry).
type MediaRetry struct {
	MessageID string
	ChatJID   string
	SenderJID string
	FromMe    bool
	Raw       []byte // evento serializado: o adaptador decifra com a media_key
}

// GroupMeta — informação de grupo pedida ao servidor.
type GroupMeta struct {
	JID          string
	Name         string // não confiável
	Topic        string // não confiável
	CreatedTS    int64
	CreatorJID   string
	Announce     bool
	EphemeralSec int
	ParentJID    string
	IsCommunity  bool
	Participants []Participant
}

// MediaDownloadRef — o necessário para descarregar uma média.
type MediaDownloadRef struct {
	Kind          string
	DirectPath    string
	MediaKey      []byte
	FileSHA256    []byte
	FileEncSHA256 []byte
	FileLength    int64
	// Para media retry:
	MessageID string
	ChatJID   string
	SenderJID string
	FromMe    bool
	IsGroup   bool
}

// Source: "history_sync" para mutações vindas do histórico (marcadas pelo descodificador), senão "live".
func (i MsgInfo) Source() string {
	if i.FromHistory {
		return "history_sync"
	}
	return "live"
}
