package whatsmeow

import (
	"context"
	"errors"
	"fmt"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"

	"wa-mcp/internal/wa"
)

// Group management. Only called by internal/send.GroupService after the guards (scope `groups`).

var _ wa.GroupAdminClient = (*Adapter)(nil)

// groupErr translates whatsmeow errors into wa's canonical errors (the rest passes through as is
// and is classified as timeout/not_connected/server_error by the service).
func groupErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, whatsmeow.ErrInvalidImageFormat): // before ErrIQNotAcceptable (whatsmeow wraps the 406)
		return fmt.Errorf("%w: %v", wa.ErrGroupInvalidImage, err)
	case errors.Is(err, whatsmeow.ErrGroupNotFound), errors.Is(err, whatsmeow.ErrIQNotFound):
		return fmt.Errorf("%w: %v", wa.ErrGroupNotFound, err)
	case errors.Is(err, whatsmeow.ErrNotInGroup):
		return fmt.Errorf("%w: %v", wa.ErrGroupNotMember, err)
	case errors.Is(err, whatsmeow.ErrGroupInviteLinkUnauthorized), errors.Is(err, whatsmeow.ErrIQNotAuthorized), errors.Is(err, whatsmeow.ErrIQForbidden):
		return fmt.Errorf("%w: %v", wa.ErrGroupForbidden, err)
	case errors.Is(err, whatsmeow.ErrIQNotAcceptable):
		return fmt.Errorf("%w: %v", wa.ErrGroupRejected, err)
	}
	return err
}

func groupJID(s string) (types.JID, error) {
	j, err := types.ParseJID(s)
	if err != nil {
		return types.JID{}, err
	}
	if j.Server != types.GroupServer {
		return types.JID{}, fmt.Errorf("not a group JID")
	}
	return j, nil
}

func userJIDs(in []string) ([]types.JID, error) {
	out := make([]types.JID, 0, len(in))
	for _, s := range in {
		j, err := types.ParseJID(s)
		if err != nil {
			return nil, err
		}
		if j.Server != types.DefaultUserServer && j.Server != types.HiddenUserServer {
			return nil, fmt.Errorf("participant with unexpected server")
		}
		out = append(out, j.ToNonAD())
	}
	return out, nil
}

func groupState(g *types.GroupInfo) *wa.GroupState {
	st := &wa.GroupState{JID: js(g.JID), Name: g.Name, Topic: g.Topic, Locked: g.IsLocked, Announce: g.IsAnnounce, IsCommunity: g.IsParent}
	for _, p := range g.Participants {
		if p.Error != 0 {
			continue // CreateGroup: participants that failed are not in the group
		}
		st.Participants = append(st.Participants, wa.GroupMember{JID: js(p.JID), PhoneJID: js(p.PhoneNumber), LIDJID: js(p.LID),
			IsAdmin: p.IsAdmin || p.IsSuperAdmin, IsSuperAdmin: p.IsSuperAdmin})
	}
	return st
}

func participantResults(ps []types.GroupParticipant) []wa.GroupParticipantResult {
	out := make([]wa.GroupParticipantResult, 0, len(ps))
	for _, p := range ps {
		r := wa.GroupParticipantResult{JID: js(p.JID), PhoneJID: js(p.PhoneNumber), LIDJID: js(p.LID), IsAdmin: p.IsAdmin || p.IsSuperAdmin, Error: p.Error}
		if p.AddRequest != nil {
			r.AddRequest, r.AddRequestExpires = true, p.AddRequest.Expiration
		}
		out = append(out, r)
	}
	return out
}

func (a *Adapter) GroupState(ctx context.Context, jid string) (*wa.GroupState, error) {
	j, err := groupJID(jid)
	if err != nil {
		return nil, err
	}
	g, err := a.cli.GetGroupInfo(ctx, j)
	if err != nil {
		return nil, groupErr(err)
	}
	return groupState(g), nil
}

func (a *Adapter) UpdateGroupParticipants(ctx context.Context, jid string, participants []string, action string) ([]wa.GroupParticipantResult, error) {
	j, err := groupJID(jid)
	if err != nil {
		return nil, err
	}
	var change whatsmeow.ParticipantChange
	switch action {
	case wa.GroupActionAdd:
		change = whatsmeow.ParticipantChangeAdd
	case wa.GroupActionRemove:
		change = whatsmeow.ParticipantChangeRemove
	case wa.GroupActionPromote:
		change = whatsmeow.ParticipantChangePromote
	case wa.GroupActionDemote:
		change = whatsmeow.ParticipantChangeDemote
	default:
		return nil, fmt.Errorf("unknown group action")
	}
	us, err := userJIDs(participants)
	if err != nil {
		return nil, err
	}
	res, err := a.cli.UpdateGroupParticipants(ctx, j, us, change)
	if err != nil {
		return nil, groupErr(err)
	}
	return participantResults(res), nil
}

func (a *Adapter) GroupInviteLink(ctx context.Context, jid string, reset bool) (string, error) {
	j, err := groupJID(jid)
	if err != nil {
		return "", err
	}
	link, err := a.cli.GetGroupInviteLink(ctx, j, reset)
	return link, groupErr(err)
}

func (a *Adapter) CreateGroup(ctx context.Context, name string, participants []string) (*wa.GroupState, []wa.GroupParticipantResult, error) {
	us, err := userJIDs(participants)
	if err != nil {
		return nil, nil, err
	}
	g, err := a.cli.CreateGroup(ctx, whatsmeow.ReqCreateGroup{Name: name, Participants: us})
	if err != nil {
		return nil, nil, groupErr(err)
	}
	return groupState(g), participantResults(g.Participants), nil
}

func (a *Adapter) SetGroupName(ctx context.Context, jid, name string) error {
	j, err := groupJID(jid)
	if err != nil {
		return err
	}
	return groupErr(a.cli.SetGroupName(ctx, j, name))
}

func (a *Adapter) SetGroupTopic(ctx context.Context, jid, topic string) error {
	j, err := groupJID(jid)
	if err != nil {
		return err
	}
	// empty previousID/newID: whatsmeow reads the current topic id and generates a new one.
	return groupErr(a.cli.SetGroupTopic(ctx, j, "", "", topic))
}

// SetGroupPhoto: jpeg nil removes the photo (whatsmeow returns "remove"); otherwise returns the id of the new image.
func (a *Adapter) SetGroupPhoto(ctx context.Context, jid string, jpeg []byte) (string, error) {
	j, err := groupJID(jid)
	if err != nil {
		return "", err
	}
	id, err := a.cli.SetGroupPhoto(ctx, j, jpeg)
	return id, groupErr(err)
}
