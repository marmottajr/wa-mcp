package whatsmeow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"github.com/marmottajr/whatsapp-mcp/internal/wa"
)

func mediaType(kind string) whatsmeow.MediaType {
	switch kind {
	case "image", "sticker":
		return whatsmeow.MediaImage
	case "video", "gif", "ptv":
		return whatsmeow.MediaVideo
	case "audio", "ptt":
		return whatsmeow.MediaAudio
	default:
		return whatsmeow.MediaDocument
	}
}

func (a *Adapter) DownloadMedia(ctx context.Context, r wa.MediaDownloadRef) ([]byte, error) {
	if r.DirectPath == "" || len(r.MediaKey) == 0 {
		return nil, wa.ErrMediaNoReference
	}
	data, err := a.cli.DownloadMediaWithPath(ctx, r.DirectPath, r.FileEncSHA256, r.FileSHA256, r.MediaKey, mediaType(r.Kind), "", false)
	switch {
	case err == nil:
		return data, nil
	case errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403), errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404), errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410):
		return nil, wa.ErrMediaGone
	case errors.Is(err, whatsmeow.ErrInvalidMediaSHA256), errors.Is(err, whatsmeow.ErrInvalidMediaEncSHA256), errors.Is(err, whatsmeow.ErrInvalidMediaHMAC):
		return nil, wa.ErrMediaCorrupt
	}
	return nil, err
}

func (a *Adapter) SendMediaRetry(ctx context.Context, r wa.MediaDownloadRef) error {
	chat, err := types.ParseJID(r.ChatJID)
	if err != nil {
		return err
	}
	info := &types.MessageInfo{ID: r.MessageID, MessageSource: types.MessageSource{Chat: chat, IsFromMe: r.FromMe, IsGroup: r.IsGroup}}
	if r.IsGroup {
		if s, err := types.ParseJID(r.SenderJID); err == nil {
			info.Sender = s
		}
	}
	return a.cli.SendMediaRetryReceipt(ctx, info, r.MediaKey)
}

func (a *Adapter) DecryptMediaRetry(raw []byte, mediaKey []byte) (string, error) {
	var e events.MediaRetry
	if err := json.Unmarshal(raw, &e); err != nil {
		return "", err
	}
	n, err := whatsmeow.DecryptMediaRetryNotification(&e, mediaKey)
	if err != nil {
		if errors.Is(err, whatsmeow.ErrMediaNotAvailableOnPhone) {
			return "", wa.ErrMediaNotOnPhone
		}
		return "", err
	}
	if n.GetResult().String() != "SUCCESS" || n.GetDirectPath() == "" {
		return "", fmt.Errorf("%w: %s", wa.ErrMediaNotOnPhone, n.GetResult().String())
	}
	return n.GetDirectPath(), nil
}

func (a *Adapter) GroupInfo(ctx context.Context, jid string) (*wa.GroupMeta, error) {
	j, err := types.ParseJID(jid)
	if err != nil {
		return nil, err
	}
	g, err := a.cli.GetGroupInfo(ctx, j)
	if err != nil {
		return nil, err
	}
	out := &wa.GroupMeta{JID: js(g.JID), Name: g.Name, Topic: g.Topic, CreatedTS: g.GroupCreated.UnixMilli(), CreatorJID: js(g.OwnerJID),
		Announce: g.IsAnnounce, ParentJID: js(g.LinkedParentJID), IsCommunity: g.IsParent}
	if g.IsEphemeral {
		out.EphemeralSec = int(g.DisappearingTimer)
	}
	for _, p := range g.Participants {
		role := "member"
		if p.IsSuperAdmin {
			role = "superadmin"
		} else if p.IsAdmin {
			role = "admin"
		}
		out.Participants = append(out.Participants, wa.Participant{JID: js(p.JID), Role: role})
	}
	return out, nil
}

// RequestHistory pede ao telemóvel `count` mensagens anteriores à âncora (history sync on demand).
// Só é chamado pela ferramenta request_history_backfill (desligada por defeito).
func (a *Adapter) RequestHistory(ctx context.Context, chatJID, anchorID, anchorSender string, anchorFromMe bool, anchorTS int64, count int) error {
	chat, err := types.ParseJID(chatJID)
	if err != nil {
		return err
	}
	info := &types.MessageInfo{ID: anchorID, Timestamp: time.UnixMilli(anchorTS),
		MessageSource: types.MessageSource{Chat: chat, IsFromMe: anchorFromMe, IsGroup: chat.Server == types.GroupServer}}
	if s, err := types.ParseJID(anchorSender); err == nil {
		info.Sender = s
	}
	_, err = a.cli.SendPeerMessage(ctx, a.cli.BuildHistorySyncRequest(info, count))
	return err
}
