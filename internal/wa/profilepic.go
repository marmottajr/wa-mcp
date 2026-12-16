package wa

import "context"

// Profile picture (MCP tool get_profile_picture, scope `read`). READ-ONLY: asks the WhatsApp
// server for the photo URL of a contact or group; changes nothing and sends no messages. The CDN URL
// never leaves the process: internal/profilepic downloads the image (with SSRF guards) and returns it inline.

// ProfilePictureInfo — server response (equivalent to whatsmeow's types.ProfilePictureInfo).
// URL is internal (never returned to the MCP client).
type ProfilePictureInfo struct {
	URL        string
	ID         string
	Type       string // "image" (high resolution) | "preview" (thumbnail)
	DirectPath string
}

// Canonical profile-picture errors (the adapter translates whatsmeow errors into these).
type ProfilePicError string

func (e ProfilePicError) Error() string { return string(e) }

const (
	ErrProfilePicNotSet       ProfilePicError = "profile_picture_not_set"      // contact/group has no photo
	ErrProfilePicUnauthorized ProfilePicError = "profile_picture_unauthorized" // privacy: the photo is hidden from the owner
	ErrProfilePicNotConnected ProfilePicError = "profile_picture_not_connected"
)

// ProfilePictureClient — implemented by the whatsmeow adapter; in tests, by fakes (never WhatsApp).
type ProfilePictureClient interface {
	IsConnected() bool
	// GetProfilePicture: contact jid (@s.whatsapp.net/@lid) or group jid (@g.us); preview=true requests the thumbnail.
	// (nil, nil) means "no photo".
	GetProfilePicture(ctx context.Context, jid string, preview bool) (*ProfilePictureInfo, error)
}
