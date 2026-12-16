package wa

import (
	"context"
	"time"
)

// Group management (MCP scope `groups`). Like SendClient, GroupAdminClient is only used by
// internal/send (GroupService), after ALL the guards: kill switch, validation, exclusion list,
// idempotency, limits and auditing. Tests use fakes of this interface — never WhatsApp.

// Participant actions (same as whatsmeow's: ParticipantChange).
const (
	GroupActionAdd     = "add"
	GroupActionRemove  = "remove"
	GroupActionPromote = "promote"
	GroupActionDemote  = "demote"
)

// GroupMember — participant as reported by the server. JID is the address the group uses (PN or LID);
// PhoneJID/LIDJID are the two forms when the server provides them.
type GroupMember struct {
	JID          string
	PhoneJID     string
	LIDJID       string
	IsAdmin      bool
	IsSuperAdmin bool
}

// GroupState — current state of a group, requested from the server (GetGroupInfo). Name/Topic are untrusted.
type GroupState struct {
	JID          string
	Name         string
	Topic        string
	Locked       bool // only admins edit name/description
	Announce     bool
	IsCommunity  bool
	Participants []GroupMember
}

// GroupParticipantResult — per-participant result of UpdateGroupParticipants/CreateGroup.
// Error = WhatsApp numeric code (0 = ok; 403 = privacy, 404 = does not exist, 409 = already in…).
// AddRequest = the server returned an invite (add_request) because privacy settings do not allow adding
// directly: the person can be INVITED (invite message), but the service never does that on its own.
type GroupParticipantResult struct {
	JID               string
	PhoneJID          string
	LIDJID            string
	IsAdmin           bool
	Error             int
	AddRequest        bool
	AddRequestExpires time.Time
}

// Canonical group-management errors (the adapter translates whatsmeow errors into these).
type GroupError string

func (e GroupError) Error() string { return string(e) }

const (
	ErrGroupNotFound  GroupError = "group_not_found"  // 404: group does not exist
	ErrGroupNotMember GroupError = "group_not_member" // the owner is not in the group
	ErrGroupForbidden GroupError = "group_forbidden"  // 401/403: no permission (typically not an admin)
	ErrGroupRejected  GroupError = "group_rejected"   // 406: request rejected (e.g. name too long)
	// ErrGroupInvalidImage: WhatsApp rejected the group photo image (whatsmeow.ErrInvalidImageFormat).
	ErrGroupInvalidImage GroupError = "group_invalid_image"
)

type GroupAdminClient interface {
	IsConnected() bool
	OwnJIDs() (pn, lid string)
	// GroupState reads the group's current state from the server (read request; changes nothing).
	GroupState(ctx context.Context, groupJID string) (*GroupState, error)
	// UpdateGroupParticipants: action ∈ GroupAction*. Returns one result per participant.
	UpdateGroupParticipants(ctx context.Context, groupJID string, participants []string, action string) ([]GroupParticipantResult, error)
	// GroupInviteLink: reset=false queries the current link; reset=true REVOKES the current one and generates another.
	GroupInviteLink(ctx context.Context, groupJID string, reset bool) (string, error)
	CreateGroup(ctx context.Context, name string, participants []string) (*GroupState, []GroupParticipantResult, error)
	SetGroupName(ctx context.Context, groupJID, name string) error
	// SetGroupTopic: an empty topic clears the description.
	SetGroupTopic(ctx context.Context, groupJID, topic string) error
	// SetGroupPhoto: jpeg = already processed JPEG (square, ≤ 640×640); nil REMOVES the photo.
	// Returns the id of the new image (or "remove" when removing).
	SetGroupPhoto(ctx context.Context, groupJID string, jpeg []byte) (string, error)
}
