package whatsmeow

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"wa-mcp/internal/wa"
)

// Decoder converte os payloads brutos (raw_events / blobs de history sync) em tipos canónicos.
// Puro (sem rede): o mesmo bruto produz sempre o mesmo resultado → `reprocess` reproduz as tabelas.
type Decoder struct {
	OwnPN  string // <número>@s.whatsapp.net
	OwnLID string // …@lid (pode estar vazio)
}

func (a *Adapter) Decoder() *Decoder {
	d := &Decoder{}
	if a.cli.Store.ID != nil {
		d.OwnPN = a.cli.Store.ID.ToNonAD().String()
	}
	if !a.cli.Store.LID.IsEmpty() {
		d.OwnLID = a.cli.Store.LID.ToNonAD().String()
	}
	return d
}

func js(j types.JID) string {
	if j.IsEmpty() {
		return ""
	}
	return j.ToNonAD().String()
}

func parseJID(s string) string {
	if s == "" {
		return ""
	}
	j, err := types.ParseJID(s)
	if err != nil {
		return ""
	}
	return js(j)
}

// DecodeLive descodifica um raw_event kind=message (formato events.Message/json+pb/v1).
func (d *Decoder) DecodeLive(payload []byte) (*wa.Parsed, error) {
	var rm rawMessage
	if err := json.Unmarshal(payload, &rm); err != nil {
		return nil, fmt.Errorf("json: %w", err)
	}
	var m waE2E.Message
	if err := proto.Unmarshal(rm.Message, &m); err != nil {
		return nil, fmt.Errorf("pb: %w", err)
	}
	evt := &events.Message{Info: rm.Info, RawMessage: &m, IsEdit: rm.IsEdit}
	evt.UnwrapRaw()
	info := wa.MsgInfo{
		ChatJID: js(rm.Info.Chat), SenderJID: js(rm.Info.Sender), SenderAltJID: js(rm.Info.SenderAlt),
		FromMe: rm.Info.IsFromMe, IsGroup: rm.Info.IsGroup, IsBroadcast: rm.Info.Chat.Server == types.BroadcastServer,
		WAMessageID: rm.Info.ID, TS: rm.Info.Timestamp, PushName: rm.Info.PushName, SenderDevice: int(rm.Info.Sender.Device),
		SentVia: rm.SentVia,
	}
	if !rm.Info.IsGroup {
		info.ChatAltJID = js(rm.Info.RecipientAlt)
		if !rm.Info.IsFromMe && info.ChatAltJID == "" {
			info.ChatAltJID = info.SenderAltJID
		}
	}
	p := d.classify(info, evt.Message, evt.IsViewOnce, evt.IsEphemeral)
	if rm.IsEdit && p.Mut == nil && p.Msg != nil { // edição já desembrulhada pela biblioteca
		p.Mut = &wa.Mutation{Kind: "edit", TargetChat: info.ChatJID, TargetID: info.WAMessageID, TargetFromMe: info.FromMe,
			TargetSender: info.SenderJID, Text: p.Msg.Text, Caption: p.Msg.Caption}
		p.Msg = nil
	}
	return p, nil
}

// DecodeReceipt descodifica um raw_event kind=receipt.
func DecodeReceipt(payload []byte) (*wa.Receipt, error) {
	var r events.Receipt
	if err := json.Unmarshal(payload, &r); err != nil {
		return nil, err
	}
	t := "other"
	switch r.Type {
	case types.ReceiptTypeDelivered:
		t = "delivered"
	case types.ReceiptTypeRead, types.ReceiptTypeReadSelf:
		t = "read"
	case types.ReceiptTypePlayed, types.ReceiptTypePlayedSelf:
		t = "played"
	}
	out := &wa.Receipt{ChatJID: js(r.Chat), SenderJID: js(r.Sender), FromMe: r.IsFromMe, Type: t, TS: r.Timestamp}
	for _, id := range r.MessageIDs {
		out.IDs = append(out.IDs, string(id))
	}
	return out, nil
}

// DecodeHistory descodifica um blob waHistorySync.HistorySync (já descomprimido).
func (d *Decoder) DecodeHistory(blob []byte) (*wa.HistoryBatch, error) {
	var h waHistorySync.HistorySync
	if err := proto.Unmarshal(blob, &h); err != nil {
		return nil, err
	}
	out := &wa.HistoryBatch{SyncType: h.GetSyncType().String()}
	for _, pn := range h.GetPushnames() {
		if j := parseJID(pn.GetID()); j != "" && pn.GetPushname() != "" {
			out.PushNames = append(out.PushNames, wa.PushName{JID: j, Name: pn.GetPushname()})
		}
	}
	for _, m := range h.GetPhoneNumberToLidMappings() {
		lid, pn := parseJID(m.GetLidJID()), parseJID(m.GetPnJID())
		if lid != "" && pn != "" {
			out.LIDMappings = append(out.LIDMappings, [2]string{lid, pn})
		}
	}
	for _, c := range h.GetConversations() {
		chat := parseJID(c.GetID())
		if chat == "" {
			continue
		}
		hc := wa.HistoryConversation{ChatJID: chat, Name: c.GetName(), EphemeralSeconds: int(c.GetEphemeralExpiration()),
			Archived: c.GetArchived(), Pinned: c.GetPinned() > 0, UnreadCount: int(c.GetUnreadCount()),
			LastMsgTS: int64(c.GetConversationTimestamp()) * 1000}
		if hc.Name == "" {
			hc.Name = c.GetDisplayName()
		}
		if mt := c.GetMuteEndTime(); mt > 0 {
			hc.MutedUntilMS = int64(mt) * 1000
		}
		if strings.HasSuffix(chat, "@lid") {
			hc.ChatAltJID = parseJID(c.GetPnJID())
		} else if strings.HasSuffix(chat, "@s.whatsapp.net") {
			hc.ChatAltJID = parseJID(c.GetLidJID())
		}
		if hc.ChatAltJID != "" {
			if strings.HasSuffix(chat, "@lid") {
				out.LIDMappings = append(out.LIDMappings, [2]string{chat, hc.ChatAltJID})
			} else {
				out.LIDMappings = append(out.LIDMappings, [2]string{hc.ChatAltJID, chat})
			}
		}
		for _, gp := range c.GetParticipant() {
			role := "member"
			switch gp.GetRank() {
			case waHistorySync.GroupParticipant_ADMIN:
				role = "admin"
			case waHistorySync.GroupParticipant_SUPERADMIN:
				role = "superadmin"
			}
			if j := parseJID(gp.GetUserJID()); j != "" {
				hc.Participants = append(hc.Participants, wa.Participant{JID: j, Role: role})
			}
		}
		for _, hm := range c.GetMessages() {
			p, err := d.decodeWeb(chat, hm.GetMessage())
			if err != nil || p == nil {
				hc.Errors++
				continue
			}
			hc.Messages = append(hc.Messages, *p)
		}
		out.Conversations = append(out.Conversations, hc)
	}
	return out, nil
}

func (d *Decoder) decodeWeb(chat string, w *waWeb.WebMessageInfo) (*wa.Parsed, error) {
	if w == nil || w.GetKey() == nil {
		return nil, fmt.Errorf("sem chave")
	}
	k := w.GetKey()
	chatJID, _ := types.ParseJID(chat)
	info := wa.MsgInfo{ChatJID: chat, FromMe: k.GetFromMe(), IsGroup: chatJID.Server == types.GroupServer,
		IsBroadcast: w.GetBroadcast() || chatJID.Server == types.BroadcastServer,
		WAMessageID: k.GetID(), TS: time.Unix(int64(w.GetMessageTimestamp()), 0), PushName: w.GetPushName()}
	switch {
	case info.FromMe:
		if s := w.GetOriginalSelfAuthorUserJIDString(); s != "" {
			info.SenderJID = parseJID(s)
		} else if chatJID.Server == types.HiddenUserServer && d.OwnLID != "" {
			info.SenderJID = d.OwnLID
		} else {
			info.SenderJID = d.OwnPN
		}
	case chatJID.Server == types.DefaultUserServer || chatJID.Server == types.HiddenUserServer || chatJID.Server == types.BotServer || chatJID.Server == types.NewsletterServer:
		info.SenderJID = chat
	case w.GetParticipant() != "":
		info.SenderJID = parseJID(w.GetParticipant())
	case k.GetParticipant() != "":
		info.SenderJID = parseJID(k.GetParticipant())
	}
	if info.SenderJID == "" {
		return nil, fmt.Errorf("remetente desconhecido")
	}
	if info.WAMessageID == "" {
		return nil, fmt.Errorf("sem id")
	}
	var p *wa.Parsed
	if st := w.GetMessageStubType(); st != 0 && w.GetMessage() == nil {
		p = &wa.Parsed{Info: info}
		if st == waWeb.WebMessageInfo_REVOKE {
			p.Msg = &wa.Message{Type: "revoked", Revoked: true}
		} else {
			b, _ := json.Marshal(map[string]any{"stub": st.String(), "params": w.GetMessageStubParameters()})
			p.Msg = &wa.Message{Type: "system", SystemEventJSON: string(b)}
		}
	} else {
		evt := &events.Message{RawMessage: w.GetMessage()}
		evt.UnwrapRaw()
		p = d.classify(info, evt.Message, evt.IsViewOnce, evt.IsEphemeral)
		if p.Mut != nil && p.Mut.Kind == "edit" && p.Mut.TargetID == "" {
			p.Mut.TargetID = info.WAMessageID
		}
	}
	if p.Msg != nil {
		switch w.GetStatus() {
		case waWeb.WebMessageInfo_PENDING:
			p.Msg.Status = "pending"
		case waWeb.WebMessageInfo_SERVER_ACK:
			p.Msg.Status = "server_ack"
		case waWeb.WebMessageInfo_DELIVERY_ACK:
			p.Msg.Status = "delivered"
		case waWeb.WebMessageInfo_READ:
			p.Msg.Status = "read"
		case waWeb.WebMessageInfo_PLAYED:
			p.Msg.Status = "played"
		}
		p.Msg.Starred = w.GetStarred()
		if w.GetEphemeralDuration() > 0 && p.Msg.EphemeralSeconds == 0 {
			p.Msg.EphemeralSeconds = int(w.GetEphemeralDuration())
		}
		for _, r := range w.GetReactions() {
			rj := ""
			if r.GetKey().GetFromMe() {
				rj = d.OwnPN
			} else if r.GetKey().GetParticipant() != "" {
				rj = parseJID(r.GetKey().GetParticipant())
			} else {
				rj = parseJID(r.GetKey().GetRemoteJID())
			}
			if rj != "" {
				p.Msg.Reactions = append(p.Msg.Reactions, wa.Reaction{ReactorJID: rj, Emoji: r.GetText(), TS: time.UnixMilli(r.GetSenderTimestampMS())})
			}
		}
	}
	return p, nil
}

type ctxHolder interface{ GetContextInfo() *waE2E.ContextInfo }

// classify mapeia a mensagem desembrulhada para o tipo canónico (§3.4 passo 2).
func (d *Decoder) classify(info wa.MsgInfo, m *waE2E.Message, viewOnce, ephemeral bool) *wa.Parsed {
	p := &wa.Parsed{Info: info}
	if m == nil {
		p.Ignored = "empty"
		return p
	}
	p.RawProto, _ = proto.Marshal(m)
	msg := &wa.Message{IsViewOnce: viewOnce}
	var ci *waE2E.ContextInfo
	media := func(kind, mime string, sha, enc, key []byte, path string, kts int64, length uint64) *wa.Media {
		return &wa.Media{Kind: kind, Mimetype: mime, FileSHA256: sha, FileEncSHA256: enc, MediaKey: key, DirectPath: path, MediaKeyTS: kts, FileLength: int64(length)}
	}
	switch {
	case m.Conversation != nil:
		msg.Type, msg.Text = "text", m.GetConversation()
	case m.ExtendedTextMessage != nil:
		x := m.GetExtendedTextMessage()
		msg.Type, msg.Text, ci = "text", x.GetText(), x.GetContextInfo()
		if x.GetMatchedText() != "" || x.GetTitle() != "" {
			b, _ := json.Marshal(map[string]string{"url": x.GetMatchedText(), "title": x.GetTitle(), "description": x.GetDescription()})
			msg.LinkPreviewJSON = string(b)
		}
	case m.ImageMessage != nil:
		x := m.GetImageMessage()
		msg.Type, msg.Caption, ci = "image", x.GetCaption(), x.GetContextInfo()
		msg.Media = media("image", x.GetMimetype(), x.GetFileSHA256(), x.GetFileEncSHA256(), x.GetMediaKey(), x.GetDirectPath(), x.GetMediaKeyTimestamp(), x.GetFileLength())
		msg.Media.Width, msg.Media.Height, msg.Media.Thumbnail = int(x.GetWidth()), int(x.GetHeight()), x.GetJPEGThumbnail()
		msg.IsViewOnce = msg.IsViewOnce || x.GetViewOnce()
	case m.VideoMessage != nil || m.PtvMessage != nil:
		x, kind := m.GetVideoMessage(), "video"
		if x == nil {
			x, kind = m.GetPtvMessage(), "ptv"
		} else if x.GetGifPlayback() {
			kind = "gif"
		}
		msg.Type, msg.Caption, ci = kind, x.GetCaption(), x.GetContextInfo()
		msg.Media = media(kind, x.GetMimetype(), x.GetFileSHA256(), x.GetFileEncSHA256(), x.GetMediaKey(), x.GetDirectPath(), x.GetMediaKeyTimestamp(), x.GetFileLength())
		msg.Media.Width, msg.Media.Height, msg.Media.DurationS, msg.Media.Thumbnail = int(x.GetWidth()), int(x.GetHeight()), int(x.GetSeconds()), x.GetJPEGThumbnail()
		msg.IsViewOnce = msg.IsViewOnce || x.GetViewOnce()
	case m.AudioMessage != nil:
		x, kind := m.GetAudioMessage(), "audio"
		if x.GetPTT() {
			kind = "ptt"
		}
		msg.Type, ci = kind, x.GetContextInfo()
		msg.Media = media(kind, x.GetMimetype(), x.GetFileSHA256(), x.GetFileEncSHA256(), x.GetMediaKey(), x.GetDirectPath(), x.GetMediaKeyTimestamp(), x.GetFileLength())
		msg.Media.DurationS, msg.Media.Waveform = int(x.GetSeconds()), x.GetWaveform()
		msg.IsViewOnce = msg.IsViewOnce || x.GetViewOnce()
	case m.DocumentMessage != nil:
		x := m.GetDocumentMessage()
		msg.Type, msg.Caption, ci = "document", x.GetCaption(), x.GetContextInfo()
		msg.Media = media("document", x.GetMimetype(), x.GetFileSHA256(), x.GetFileEncSHA256(), x.GetMediaKey(), x.GetDirectPath(), x.GetMediaKeyTimestamp(), x.GetFileLength())
		msg.Media.FileName, msg.Media.PageCount, msg.Media.Thumbnail = x.GetFileName(), int(x.GetPageCount()), x.GetJPEGThumbnail()
		if msg.Media.FileName == "" {
			msg.Media.FileName = x.GetTitle()
		}
	case m.StickerMessage != nil:
		x := m.GetStickerMessage()
		msg.Type, ci = "sticker", x.GetContextInfo()
		msg.Media = media("sticker", x.GetMimetype(), x.GetFileSHA256(), x.GetFileEncSHA256(), x.GetMediaKey(), x.GetDirectPath(), x.GetMediaKeyTimestamp(), x.GetFileLength())
		msg.Media.Width, msg.Media.Height, msg.Media.IsAnimated = int(x.GetWidth()), int(x.GetHeight()), x.GetIsAnimated()
	case m.LocationMessage != nil:
		x := m.GetLocationMessage()
		msg.Type, ci = "location", x.GetContextInfo()
		msg.Location = &wa.Location{Lat: x.GetDegreesLatitude(), Lon: x.GetDegreesLongitude(), AccuracyM: float64(x.GetAccuracyInMeters()),
			Name: x.GetName(), Address: x.GetAddress(), URL: x.GetURL(), IsLive: x.GetIsLive()}
		msg.Text = x.GetComment()
	case m.LiveLocationMessage != nil:
		x := m.GetLiveLocationMessage()
		msg.Type, msg.Caption, ci = "live_location", x.GetCaption(), x.GetContextInfo()
		msg.Location = &wa.Location{Lat: x.GetDegreesLatitude(), Lon: x.GetDegreesLongitude(), AccuracyM: float64(x.GetAccuracyInMeters()), IsLive: true}
	case m.ContactMessage != nil:
		x := m.GetContactMessage()
		msg.Type, ci = "contact", x.GetContextInfo()
		msg.Contacts = []wa.ContactCard{{DisplayName: x.GetDisplayName(), VCard: x.GetVcard()}}
	case m.ContactsArrayMessage != nil:
		x := m.GetContactsArrayMessage()
		msg.Type, ci = "contacts", x.GetContextInfo()
		for _, c := range x.GetContacts() {
			msg.Contacts = append(msg.Contacts, wa.ContactCard{DisplayName: c.GetDisplayName(), VCard: c.GetVcard()})
		}
	case pollOf(m) != nil:
		x := pollOf(m)
		msg.Type, ci = "poll", x.GetContextInfo()
		msg.Poll = &wa.Poll{Question: x.GetName(), SelectableCount: int(x.GetSelectableOptionsCount())}
		for _, o := range x.GetOptions() {
			msg.Poll.Options = append(msg.Poll.Options, o.GetOptionName())
		}
	case m.ReactionMessage != nil:
		x := m.GetReactionMessage()
		p.Mut = &wa.Mutation{Kind: "reaction", TargetChat: parseJID(x.GetKey().GetRemoteJID()), TargetID: x.GetKey().GetID(),
			TargetFromMe: x.GetKey().GetFromMe(), TargetSender: parseJID(x.GetKey().GetParticipant()), Emoji: x.GetText()}
		d.fixTarget(p)
		return p
	case m.ProtocolMessage != nil:
		x := m.GetProtocolMessage()
		switch x.GetType() {
		case waE2E.ProtocolMessage_REVOKE:
			p.Mut = &wa.Mutation{Kind: "revoke", TargetChat: parseJID(x.GetKey().GetRemoteJID()), TargetID: x.GetKey().GetID(),
				TargetFromMe: x.GetKey().GetFromMe(), TargetSender: parseJID(x.GetKey().GetParticipant())}
			d.fixTarget(p)
		case waE2E.ProtocolMessage_MESSAGE_EDIT:
			em := x.GetEditedMessage()
			tmp := &events.Message{RawMessage: em}
			tmp.UnwrapRaw()
			inner := d.classify(info, tmp.Message, false, false)
			mu := &wa.Mutation{Kind: "edit", TargetChat: parseJID(x.GetKey().GetRemoteJID()), TargetID: x.GetKey().GetID(),
				TargetFromMe: x.GetKey().GetFromMe(), TargetSender: parseJID(x.GetKey().GetParticipant())}
			if inner.Msg != nil {
				mu.Text, mu.Caption = inner.Msg.Text, inner.Msg.Caption
			}
			p.Mut = mu
			d.fixTarget(p)
			if x.GetTimestampMS() > 0 {
				p.EditTS = time.UnixMilli(x.GetTimestampMS())
			}
		case waE2E.ProtocolMessage_EPHEMERAL_SETTING:
			b, _ := json.Marshal(map[string]any{"ephemeral_setting_s": x.GetEphemeralExpiration()})
			msg.Type, msg.SystemEventJSON = "system", string(b)
			p.Msg = msg
		default:
			p.Ignored = "protocol:" + x.GetType().String()
		}
		return p
	case m.EncReactionMessage != nil || m.PollUpdateMessage != nil || m.EncEventResponseMessage != nil || m.EncCommentMessage != nil:
		p.Mut = &wa.Mutation{Kind: "unsupported", Detail: "encrypted_update"}
		return p
	case m.SenderKeyDistributionMessage != nil || m.MessageContextInfo != nil && onlyContext(m):
		p.Ignored = "sender_key_distribution"
		return p
	case m.KeepInChatMessage != nil || m.PinInChatMessage != nil:
		p.Ignored = "keep_or_pin"
		return p
	default:
		msg.Type = "unknown"
		b, _ := json.Marshal(map[string]string{"proto_fields": presentFields(m)})
		msg.SystemEventJSON = string(b)
	}
	if ci == nil {
		if h, ok := any(m).(ctxHolder); ok {
			ci = h.GetContextInfo()
		}
	}
	if ci != nil {
		msg.QuotedID = ci.GetStanzaID()
		msg.QuotedSender = parseJID(ci.GetParticipant())
		if qm := ci.GetQuotedMessage(); qm != nil {
			msg.QuotedSnapshot, _ = proto.Marshal(qm)
		}
		for _, mj := range ci.GetMentionedJID() {
			if j := parseJID(mj); j != "" {
				msg.Mentions = append(msg.Mentions, j)
			}
		}
		msg.IsForwarded = ci.GetIsForwarded()
		msg.ForwardingScore = int(ci.GetForwardingScore())
		if ci.GetExpiration() > 0 {
			msg.EphemeralSeconds = int(ci.GetExpiration())
		}
	}
	if ephemeral && msg.EphemeralSeconds == 0 {
		msg.EphemeralSeconds = -1 // temporária, duração desconhecida
	}
	p.Msg = msg
	return p
}

// fixTarget: o remetente da mensagem alvo de uma mutação.
func (d *Decoder) fixTarget(p *wa.Parsed) {
	mu := p.Mut
	if mu.TargetChat == "" {
		mu.TargetChat = p.Info.ChatJID
	}
	if mu.TargetSender == "" {
		switch {
		case mu.TargetFromMe && p.Info.FromMe:
			mu.TargetSender = p.Info.SenderJID
		case mu.TargetFromMe:
			mu.TargetSender = "" // meu: a ingestão resolve (PN ou LID próprio)
		case !p.Info.IsGroup:
			if p.Info.FromMe {
				mu.TargetSender = mu.TargetChat
			} else {
				mu.TargetSender = p.Info.SenderJID
			}
		}
	}
}

func pollOf(m *waE2E.Message) *waE2E.PollCreationMessage {
	for _, x := range []*waE2E.PollCreationMessage{m.GetPollCreationMessage(), m.GetPollCreationMessageV2(), m.GetPollCreationMessageV3(),
		m.GetPollCreationMessageV4().GetMessage().GetPollCreationMessage(), m.GetPollCreationMessageV5(), m.GetPollCreationMessageV6()} {
		if x != nil {
			return x
		}
	}
	return nil
}

func onlyContext(m *waE2E.Message) bool {
	n := 0
	m.ProtoReflect().Range(func(_ protoreflect.FieldDescriptor, _ protoreflect.Value) bool { n++; return true })
	return n <= 2
}

func presentFields(m *waE2E.Message) string {
	var names []string
	m.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
		names = append(names, string(fd.Name()))
		return true
	})
	return strings.Join(names, ",")
}

// PresentFieldsOf lista os nomes dos campos presentes numa waE2E.Message serializada (só nomes, sem valores).
func PresentFieldsOf(raw []byte) string {
	var m waE2E.Message
	if proto.Unmarshal(raw, &m) != nil {
		return "?"
	}
	return presentFields(&m)
}
