// Package wa define a camada WAAdapter (§1.4): o resto do sistema nunca importa a biblioteca.
//
// NOTA DE DESENHO (Etapa 1): esta interface NÃO tem métodos de envio de mensagens.
// Garante estruturalmente o critério "zero mensagens enviadas" até à Etapa 4, onde
// um SendAdapter separado será introduzido atrás das guardas de internal/send.
package wa

import (
	"context"
	"time"
)

// EventKind — eventos canónicos (independentes da biblioteca).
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
	EvOther             EventKind = "other" // gravado em raw_events com o tipo original
)

// Event — envelope canónico. Payload é o evento serializado (formato em PayloadFormat).
type Event struct {
	Kind          EventKind
	Subtype       string // nome do tipo original (ex.: "events.GroupInfo")
	WAMessageID   string
	ChatJID       string
	SenderJID     string
	EventTS       time.Time
	Payload       []byte // serializado (não comprimido); a ingestão comprime
	PayloadFormat string
	Detail        string // motivo/código (sem conteúdo de mensagens)
	IsLogout      bool   // ConnectFailure com código de logout
	BanExpire     time.Duration
	LastSuccess   time.Time // KeepAliveTimeout: último keepalive que obteve resposta
	// History sync
	HistoryType     string
	HistoryChunk    int
	HistoryProgress int
	HistoryConvs    int
	HistoryMsgs     int
	AppStateName    string
	// DedupeSuffix distingue eventos de mensagem com o mesmo id mas conteúdo diferente (chave de remetente vs. conteúdo).
	DedupeSuffix string
}

// Handler é chamado de forma SÍNCRONA; o adapter só confirma (ack) ao WhatsApp depois de
// o handler devolver (SynchronousAck) → o evento está gravado antes do ack (sem perdas).
type Handler func(ctx context.Context, ev Event) error

type QRItem struct {
	Code    string // conteúdo do QR (não é segredo duradouro, mas equivale a posse da conta enquanto válido)
	Timeout time.Duration
	Event   string // "code" | "success" | "timeout" | "error" | ...
}

type Adapter interface {
	IsPaired() bool
	OwnJID() string
	SetHandler(h Handler)
	// StartPairing inicia o emparelhamento por QR. O canal emite códigos até sucesso/timeout.
	StartPairing(ctx context.Context) (<-chan QRItem, error)
	// PairPhone pede código de 8 caracteres (alternativa ao QR); exige StartPairing ativo.
	PairPhone(ctx context.Context, phoneE164 string) (string, error)
	Connect(ctx context.Context) error
	Disconnect()
	IsConnected() bool
	RequestAppStateRecovery(ctx context.Context, name string) error
	Version() string
	Close() error
}

// MediaClient — operações de média e metadados usadas pelos workers da Etapa 2.
// Continua sem qualquer método de envio de MENSAGENS (o pedido de media retry é um recibo de
// protocolo para o telemóvel voltar a carregar a média; não aparece a ninguém).
type MediaClient interface {
	DownloadMedia(ctx context.Context, ref MediaDownloadRef) ([]byte, error)
	SendMediaRetry(ctx context.Context, ref MediaDownloadRef) error
	DecryptMediaRetry(raw []byte, mediaKey []byte) (directPath string, err error)
	GroupInfo(ctx context.Context, jid string) (*GroupMeta, error)
	IsConnected() bool
}

// Erros canónicos de download.
type MediaError string

func (e MediaError) Error() string { return string(e) }

const (
	ErrMediaGone        MediaError = "media_gone"         // 403/404/410 no CDN → media retry
	ErrMediaCorrupt     MediaError = "media_corrupt"      // hash/MAC inválido
	ErrMediaNotOnPhone  MediaError = "media_not_on_phone" // resposta do media retry: já não existe
	ErrMediaNoReference MediaError = "media_no_reference" // sem direct_path/media_key
)
