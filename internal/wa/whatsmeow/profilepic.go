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

var _ wa.ProfilePictureClient = (*Adapter)(nil)

// profilePicTimeout: ceiling for the WhatsApp query (the image download has its own ceiling).
const profilePicTimeout = 15 * time.Second

// profilePicErr translates whatsmeow errors into wa's canonical errors (the rest passes through as is).
func profilePicErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, whatsmeow.ErrProfilePictureNotSet):
		return fmt.Errorf("%w: %v", wa.ErrProfilePicNotSet, err)
	case errors.Is(err, whatsmeow.ErrProfilePictureUnauthorized):
		return fmt.Errorf("%w: %v", wa.ErrProfilePicUnauthorized, err)
	case errors.Is(err, whatsmeow.ErrNotConnected), errors.Is(err, whatsmeow.ErrNotLoggedIn), errors.Is(err, whatsmeow.ErrClientIsNil):
		return fmt.Errorf("%w: %v", wa.ErrProfilePicNotConnected, err)
	}
	return err
}

// profilePicJID accepts only contacts (PN or LID, without device) and groups.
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
	return types.JID{}, fmt.Errorf("unsupported JID server")
}

// GetProfilePicture: queries (read-only) the profile picture URL of a contact or group.
// No photo → wa.ErrProfilePicNotSet; hidden by privacy → wa.ErrProfilePicUnauthorized.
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
