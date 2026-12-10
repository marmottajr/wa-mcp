package wa

import (
	"context"
	"time"
)

// Gestão de grupos (escopo MCP `groups`). Tal como o SendClient, o GroupAdminClient só é usado por
// internal/send (GroupService), depois de TODAS as guardas: kill switch, validação, lista de exclusão,
// idempotência, limites e auditoria. Os testes usam fakes desta interface — nunca o WhatsApp.

// Ações sobre participantes (iguais às da whatsmeow: ParticipantChange).
const (
	GroupActionAdd     = "add"
	GroupActionRemove  = "remove"
	GroupActionPromote = "promote"
	GroupActionDemote  = "demote"
)

// GroupMember — participante segundo o servidor. JID é o endereço que o grupo usa (PN ou LID);
// PhoneJID/LIDJID são as duas formas quando o servidor as dá.
type GroupMember struct {
	JID          string
	PhoneJID     string
	LIDJID       string
	IsAdmin      bool
	IsSuperAdmin bool
}

// GroupState — estado atual de um grupo, pedido ao servidor (GetGroupInfo). Name/Topic são não confiáveis.
type GroupState struct {
	JID          string
	Name         string
	Topic        string
	Locked       bool // só admins editam nome/descrição
	Announce     bool
	IsCommunity  bool
	Participants []GroupMember
}

// GroupParticipantResult — resultado por participante de UpdateGroupParticipants/CreateGroup.
// Error = código numérico do WhatsApp (0 = ok; 403 = privacidade, 404 = não existe, 409 = já está…).
// AddRequest = o servidor devolveu um convite (add_request) porque a privacidade não deixa adicionar
// diretamente: é possível CONVIDAR a pessoa (mensagem de convite), mas o serviço nunca o faz sozinho.
type GroupParticipantResult struct {
	JID               string
	PhoneJID          string
	LIDJID            string
	IsAdmin           bool
	Error             int
	AddRequest        bool
	AddRequestExpires time.Time
}

// Erros canónicos de gestão de grupos (o adaptador traduz os erros da whatsmeow para estes).
type GroupError string

func (e GroupError) Error() string { return string(e) }

const (
	ErrGroupNotFound  GroupError = "group_not_found"  // 404: grupo inexistente
	ErrGroupNotMember GroupError = "group_not_member" // o dono não está no grupo
	ErrGroupForbidden GroupError = "group_forbidden"  // 401/403: sem permissão (tipicamente não é admin)
	ErrGroupRejected  GroupError = "group_rejected"   // 406: pedido recusado (ex.: nome demasiado longo)
	// ErrGroupInvalidImage: o WhatsApp recusou a imagem da foto do grupo (whatsmeow.ErrInvalidImageFormat).
	ErrGroupInvalidImage GroupError = "group_invalid_image"
)

type GroupAdminClient interface {
	IsConnected() bool
	OwnJIDs() (pn, lid string)
	// GroupState lê o estado atual do grupo no servidor (pedido de leitura; não altera nada).
	GroupState(ctx context.Context, groupJID string) (*GroupState, error)
	// UpdateGroupParticipants: action ∈ GroupAction*. Devolve um resultado por participante.
	UpdateGroupParticipants(ctx context.Context, groupJID string, participants []string, action string) ([]GroupParticipantResult, error)
	// GroupInviteLink: reset=false consulta o link atual; reset=true REVOGA o atual e gera outro.
	GroupInviteLink(ctx context.Context, groupJID string, reset bool) (string, error)
	CreateGroup(ctx context.Context, name string, participants []string) (*GroupState, []GroupParticipantResult, error)
	SetGroupName(ctx context.Context, groupJID, name string) error
	// SetGroupTopic: topic vazio apaga a descrição.
	SetGroupTopic(ctx context.Context, groupJID, topic string) error
	// SetGroupPhoto: jpeg = JPEG já processado (quadrado, ≤ 640×640); nil REMOVE a foto.
	// Devolve o id da nova imagem (ou "remove" ao remover).
	SetGroupPhoto(ctx context.Context, groupJID string, jpeg []byte) (string, error)
}
