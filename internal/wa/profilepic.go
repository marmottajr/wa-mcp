package wa

import "context"

// Foto de perfil (ferramenta MCP get_profile_picture, escopo `read`). Só LEITURA: pede ao servidor do
// WhatsApp a URL da foto de um contacto ou grupo; não altera nada nem envia mensagens. A URL do CDN
// nunca sai do processo: internal/profilepic descarrega a imagem (com guardas SSRF) e devolve-a inline.

// ProfilePictureInfo — resposta do servidor (equivalente a types.ProfilePictureInfo da whatsmeow).
// URL é interna (nunca devolvida ao cliente MCP).
type ProfilePictureInfo struct {
	URL        string
	ID         string
	Type       string // "image" (alta resolução) | "preview" (miniatura)
	DirectPath string
}

// Erros canónicos da foto de perfil (o adaptador traduz os erros da whatsmeow para estes).
type ProfilePicError string

func (e ProfilePicError) Error() string { return string(e) }

const (
	ErrProfilePicNotSet       ProfilePicError = "profile_picture_not_set"      // contacto/grupo sem foto
	ErrProfilePicUnauthorized ProfilePicError = "profile_picture_unauthorized" // privacidade: a foto está escondida para o dono
	ErrProfilePicNotConnected ProfilePicError = "profile_picture_not_connected"
	ErrProfilePicInvalidImage ProfilePicError = "profile_picture_invalid_image" // WhatsApp refused the image (own photo only)
	ErrProfileRejected        ProfilePicError = "profile_rejected"              // o WhatsApp recusou o nome ou o recado
)

// ProfilePictureClient — implementado pelo adaptador whatsmeow; nos testes, por fakes (nunca o WhatsApp).
type ProfilePictureClient interface {
	IsConnected() bool
	// GetProfilePicture: jid de contacto (@s.whatsapp.net/@lid) ou grupo (@g.us); preview=true pede a miniatura.
	// (nil, nil) significa "sem foto".
	GetProfilePicture(ctx context.Context, jid string, preview bool) (*ProfilePictureInfo, error)
}

// OwnProfileClient — the account's OWN profile photo, for internal/ownphoto (local CLI request).
type OwnProfileClient interface {
	ProfilePictureClient
	OwnJID() string // "" when not paired
	// SetOwnProfilePhoto replaces the photo of the logged-in account and returns the new picture id. It takes no JID
	// on purpose. jpeg must be already processed (square, ≤ 640×640); empty is an error, it never removes the photo.
	SetOwnProfilePhoto(ctx context.Context, jpeg []byte) (pictureID string, err error)
}

// OwnProfileAdminClient — alterações ao perfil da PRÓPRIA conta (ferramentas MCP do escopo `profile`), só chamadas por
// internal/send.ProfileService. Nenhum método aceita um JID, de propósito.
type OwnProfileAdminClient interface {
	IsConnected() bool
	OwnJIDs() (pn, lid string)
	SetOwnProfilePhoto(ctx context.Context, jpeg []byte) (pictureID string, err error) // ver OwnProfileClient
	// SetOwnPushName muda e guarda o nome; announced=false se só o anúncio imediato (presença) falhou.
	SetOwnPushName(ctx context.Context, name string) (announced bool, err error)
	SetOwnStatusMessage(ctx context.Context, text string) error // recado (about); vazio é erro
}
