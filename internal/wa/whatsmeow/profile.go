package whatsmeow

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types"

	"wa-mcp/internal/wa"
)

// Nome e recado da própria conta. Só chamado por internal/send.ProfileService depois das guardas (escopo `profile`).
// A foto está em profilepic.go (SetOwnProfilePhoto), partilhada com a CLI local.

var _ wa.OwnProfileAdminClient = (*Adapter)(nil)

func profileErr(err error) error {
	for _, e := range []error{whatsmeow.ErrIQBadRequest, whatsmeow.ErrIQNotAuthorized, whatsmeow.ErrIQForbidden, whatsmeow.ErrIQNotAllowed, whatsmeow.ErrIQNotAcceptable} {
		if errors.Is(err, e) {
			return fmt.Errorf("%w: %v", wa.ErrProfileRejected, err)
		}
	}
	return profilePicErr(err)
}

// patchAccepted: SendAppState falhou, mas só a reler o estado DEPOIS de o servidor aceitar a alteração
// (a whatsmeow não tem um erro próprio para isto).
func patchAccepted(err error) bool {
	return err != nil && strings.HasPrefix(err.Error(), "failed to fetch app state after sending update")
}

// SetOwnPushName muda o nome no app state da conta (sincroniza com o telemóvel e os outros dispositivos) e garante-o no
// session.db: é Store.PushName que a whatsmeow põe em cada presença. Depois envia uma presença para o servidor passar
// já a usar o nome novo; é "unavailable" para não mostrar o dono online nem calar as notificações do telemóvel.
// announced=false: o nome mudou, mas essa presença falhou.
func (a *Adapter) SetOwnPushName(ctx context.Context, name string) (announced bool, err error) {
	if name == "" {
		return false, wa.ErrProfileRejected
	}
	if a.cli == nil || a.cli.Store.ID == nil {
		return false, wa.ErrProfilePicNotConnected
	}
	if err := a.cli.SendAppState(ctx, appstate.BuildSettingPushName(name)); err != nil && !patchAccepted(err) {
		return false, profileErr(err)
	}
	if a.cli.Store.PushName != name { // normalmente já atualizado e gravado por SendAppState
		a.cli.Store.PushName = name
		if err := a.cli.Store.Save(context.WithoutCancel(ctx)); err != nil {
			return false, fmt.Errorf("guardar o nome: %w", err)
		}
	}
	return a.cli.SendPresence(ctx, types.PresenceUnavailable) == nil, nil
}

// SetOwnStatusMessage muda o recado (about), sem emoji nem duração.
func (a *Adapter) SetOwnStatusMessage(ctx context.Context, text string) error {
	if text == "" {
		return wa.ErrProfileRejected
	}
	if a.cli == nil || a.cli.Store.ID == nil {
		return wa.ErrProfilePicNotConnected
	}
	return profileErr(a.cli.SetStatusMessage(ctx, types.SetStatusInput{Text: &text}))
}
