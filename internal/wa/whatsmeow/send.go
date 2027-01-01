package whatsmeow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"

	"wa-mcp/internal/wa"
)

// Envio (Etapa 4). Só chamado por internal/send depois das guardas.

func (a *Adapter) NewMessageID() string { return string(a.cli.GenerateMessageID()) }

func (a *Adapter) OwnJIDs() (string, string) {
	d := a.Decoder()
	return d.OwnPN, d.OwnLID
}

func (a *Adapter) ResolvePhone(ctx context.Context, e164 string) (string, bool, error) {
	r, err := a.cli.IsOnWhatsApp(ctx, []string{strings.TrimPrefix(e164, "+")})
	if err != nil {
		return "", false, sendErr(err)
	}
	if len(r) == 0 || !r[0].IsIn {
		return "", false, nil
	}
	return resolvedJID(r[0]).String(), true, nil
}

// resolvedJID prefere o JID do número: o servidor pode responder com o LID, mas o arquivo, a auditoria e as quotas
// identificam as pessoas pelo PN (a whatsmeow já guardou o mapa PN→LID e troca-o ao enviar).
func resolvedJID(r types.IsOnWhatsAppResponse) types.JID {
	if r.PhoneNumber.Server == types.DefaultUserServer && r.PhoneNumber.User != "" {
		return r.PhoneNumber.ToNonAD()
	}
	return r.JID.ToNonAD()
}

func (a *Adapter) MarkRead(ctx context.Context, chat, sender string, ids []string, ts time.Time) error {
	c, err := types.ParseJID(chat)
	if err != nil {
		return invalidJID(err)
	}
	var s types.JID
	if sender != "" {
		if s, err = types.ParseJID(sender); err != nil {
			return err
		}
	}
	mids := make([]types.MessageID, len(ids))
	for i, id := range ids {
		mids[i] = types.MessageID(id)
	}
	return sendErr(a.cli.MarkRead(ctx, mids, ts, c, s))
}

func invalidJID(err error) error {
	return &wa.SendError{Reason: wa.ReasonInvalidJID, Type: "ParseJID", Err: err}
}

func ctxInfo(m wa.OutMessage) *waE2E.ContextInfo {
	if m.Quote == nil && len(m.Mentions) == 0 {
		return nil
	}
	ci := &waE2E.ContextInfo{MentionedJID: m.Mentions}
	if q := m.Quote; q != nil {
		ci.StanzaID = proto.String(q.MessageID)
		ci.Participant = proto.String(q.SenderJID)
		ci.QuotedMessage = &waE2E.Message{Conversation: proto.String(q.Text)}
	}
	return ci
}

func (a *Adapter) build(ctx context.Context, chat types.JID, m wa.OutMessage) (*waE2E.Message, error) {
	switch m.Kind {
	case "text":
		ci := ctxInfo(m)
		if ci == nil {
			return &waE2E.Message{Conversation: proto.String(m.Text)}, nil
		}
		return &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String(m.Text), ContextInfo: ci}}, nil
	case "reaction":
		t := m.Target
		sender, err := types.ParseJID(t.SenderJID)
		if err != nil {
			return nil, err
		}
		if t.FromMe {
			sender = a.cli.Store.ID.ToNonAD()
		}
		return a.cli.BuildReaction(chat, sender, types.MessageID(t.MessageID), m.Emoji), nil
	case "edit":
		return a.cli.BuildEdit(chat, types.MessageID(m.Target.MessageID), &waE2E.Message{Conversation: proto.String(m.Text)}), nil
	}
	md := m.Media
	if md == nil {
		return nil, errors.New("média em falta")
	}
	up, err := a.cli.Upload(ctx, md.Data, mediaType(m.Kind))
	if err != nil {
		return nil, fmt.Errorf("upload: %w", err)
	}
	now := proto.Int64(time.Now().Unix())
	ci := ctxInfo(m)
	opt := func(s string) *string {
		if s == "" {
			return nil
		}
		return proto.String(s)
	}
	u32 := func(v int) *uint32 {
		if v <= 0 {
			return nil
		}
		return proto.Uint32(uint32(v))
	}
	switch m.Kind {
	case "image":
		return &waE2E.Message{ImageMessage: &waE2E.ImageMessage{URL: proto.String(up.URL), DirectPath: proto.String(up.DirectPath), MediaKey: up.MediaKey,
			Mimetype: proto.String(md.Mime), FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: proto.Uint64(up.FileLength),
			MediaKeyTimestamp: now, Caption: opt(md.Caption), Width: u32(md.Width), Height: u32(md.Height), JPEGThumbnail: md.Thumb,
			ViewOnce: proto.Bool(md.ViewOnce), ContextInfo: ci}}, nil
	case "video":
		return &waE2E.Message{VideoMessage: &waE2E.VideoMessage{URL: proto.String(up.URL), DirectPath: proto.String(up.DirectPath), MediaKey: up.MediaKey,
			Mimetype: proto.String(md.Mime), FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: proto.Uint64(up.FileLength),
			MediaKeyTimestamp: now, Caption: opt(md.Caption), Width: u32(md.Width), Height: u32(md.Height), Seconds: u32(md.Seconds), JPEGThumbnail: md.Thumb,
			ViewOnce: proto.Bool(md.ViewOnce), ContextInfo: ci}}, nil
	case "document":
		return &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{URL: proto.String(up.URL), DirectPath: proto.String(up.DirectPath), MediaKey: up.MediaKey,
			Mimetype: proto.String(md.Mime), FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: proto.Uint64(up.FileLength),
			MediaKeyTimestamp: now, FileName: opt(md.FileName), Title: opt(md.FileName), Caption: opt(md.Caption), ContextInfo: ci}}, nil
	case "audio", "ptt":
		am := &waE2E.AudioMessage{URL: proto.String(up.URL), DirectPath: proto.String(up.DirectPath), MediaKey: up.MediaKey,
			Mimetype: proto.String(md.Mime), FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: proto.Uint64(up.FileLength),
			MediaKeyTimestamp: now, Seconds: u32(md.Seconds), ContextInfo: ci}
		if m.Kind == "ptt" {
			am.PTT = proto.Bool(true)
			am.Waveform = md.Waveform
		}
		return &waE2E.Message{AudioMessage: am}, nil
	case "sticker":
		return &waE2E.Message{StickerMessage: &waE2E.StickerMessage{URL: proto.String(up.URL), DirectPath: proto.String(up.DirectPath), MediaKey: up.MediaKey,
			Mimetype: proto.String("image/webp"), FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: proto.Uint64(up.FileLength),
			MediaKeyTimestamp: now, Width: u32(md.Width), Height: u32(md.Height), IsAnimated: proto.Bool(md.Animated), ContextInfo: ci}}, nil
	}
	return nil, fmt.Errorf("tipo %q não suportado", m.Kind)
}

func (a *Adapter) Send(ctx context.Context, m wa.OutMessage) (wa.SentMessage, error) {
	chat, err := types.ParseJID(m.ChatJID)
	if err != nil {
		return wa.SentMessage{}, invalidJID(err)
	}
	if a.cli.Store.ID == nil {
		return wa.SentMessage{}, describeErr(fmt.Errorf("não emparelhado: %w", whatsmeow.ErrNotLoggedIn))
	}
	msg, err := a.build(ctx, chat, m)
	if err != nil {
		return wa.SentMessage{}, describeErr(err) // upload/montagem: nunca é do destinatário
	}
	resp, err := a.cli.SendMessage(ctx, chat, msg, whatsmeow.SendRequestExtra{ID: types.MessageID(m.ID)})
	if err != nil {
		return wa.SentMessage{}, sendErr(err)
	}
	own := a.cli.Store.ID.ToNonAD()
	info := types.MessageInfo{
		MessageSource: types.MessageSource{Chat: chat, Sender: own, IsFromMe: true, IsGroup: chat.Server == types.GroupServer},
		ID:            resp.ID, Timestamp: resp.Timestamp,
	}
	pb, _ := proto.Marshal(msg)
	b, _ := json.Marshal(rawMessage{Info: info, Message: pb, IsEdit: m.Kind == "edit", SentVia: "wa-mcp"})
	ev := wa.Event{Kind: wa.EvMessage, WAMessageID: string(resp.ID), ChatJID: chat.String(), SenderJID: own.String(), EventTS: resp.Timestamp,
		Payload: b, PayloadFormat: "events.Message/json+pb/v1"}
	return wa.SentMessage{ID: string(resp.ID), TS: resp.Timestamp, ChatJID: chat.String(), Raw: ev}, nil
}
