package whatsmeow

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"

	"wa-mcp/internal/wa"
)

var (
	_ wa.ProfilePictureClient = (*Adapter)(nil)
	_ wa.OwnProfileClient     = (*Adapter)(nil)
)

// profilePicTimeout: teto da consulta ao WhatsApp (o download da imagem tem o seu próprio teto).
const profilePicTimeout = 15 * time.Second

// profilePicErr traduz os erros da whatsmeow para os erros canónicos de wa (o resto passa tal como está).
func profilePicErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, whatsmeow.ErrProfilePictureNotSet):
		return fmt.Errorf("%w: %v", wa.ErrProfilePicNotSet, err)
	case errors.Is(err, whatsmeow.ErrProfilePictureUnauthorized):
		return fmt.Errorf("%w: %v", wa.ErrProfilePicUnauthorized, err)
	case errors.Is(err, whatsmeow.ErrInvalidImageFormat):
		return fmt.Errorf("%w: %v", wa.ErrProfilePicInvalidImage, err)
	case errors.Is(err, whatsmeow.ErrNotConnected), errors.Is(err, whatsmeow.ErrNotLoggedIn), errors.Is(err, whatsmeow.ErrClientIsNil):
		return fmt.Errorf("%w: %v", wa.ErrProfilePicNotConnected, err)
	}
	return err
}

// profilePicJID aceita só contactos (PN ou LID, sem dispositivo) e grupos.
func profilePicJID(s string) (types.JID, error) {
	j, err := types.ParseJID(s)
	if err != nil {
		return types.JID{}, err
	}
	switch j.Server {
	case types.DefaultUserServer, types.HiddenUserServer:
		return j.ToNonAD(), nil
	case types.GroupServer:
		return j, nil
	}
	return types.JID{}, fmt.Errorf("servidor de JID não suportado")
}

// GetProfilePicture: consulta (só leitura) a URL da foto de perfil de um contacto ou grupo.
// Sem foto → wa.ErrProfilePicNotSet; escondida pela privacidade → wa.ErrProfilePicUnauthorized.
func (a *Adapter) GetProfilePicture(ctx context.Context, jid string, preview bool) (*wa.ProfilePictureInfo, error) {
	j, err := profilePicJID(jid)
	if err != nil {
		return nil, err
	}
	if a.cli == nil {
		return nil, wa.ErrProfilePicNotConnected
	}
	ctx, cancel := context.WithTimeout(ctx, profilePicTimeout)
	defer cancel()
	info, err := a.cli.GetProfilePictureInfo(ctx, j, &whatsmeow.GetProfilePictureParams{Preview: preview})
	if err != nil {
		return nil, profilePicErr(err)
	}
	if info == nil {
		return nil, nil
	}
	return &wa.ProfilePictureInfo{URL: info.URL, ID: info.ID, Type: info.Type, DirectPath: info.DirectPath}, nil
}

// SetOwnProfilePhoto sets the photo of the logged-in account. whatsmeow has no dedicated method: SetGroupPhoto with
// an empty JID sends the w:profile:picture IQ without a target attribute, which WhatsApp applies to the sender's own
// account. An empty image is refused here because whatsmeow would REMOVE the photo.
func (a *Adapter) SetOwnProfilePhoto(ctx context.Context, jpeg []byte) (string, error) {
	if len(jpeg) == 0 {
		return "", wa.ErrProfilePicInvalidImage
	}
	if a.cli == nil {
		return "", wa.ErrProfilePicNotConnected
	}
	id, err := a.cli.SetGroupPhoto(ctx, types.EmptyJID, jpeg)
	if err != nil {
		return "", profilePicErr(err)
	}
	return id, nil
}
