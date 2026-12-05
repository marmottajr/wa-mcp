package whatsmeow

import (
	"encoding/json"

	"go.mau.fi/whatsmeow/types/events"

	"github.com/marmottajr/whatsapp-mcp/internal/wa"
)

// DecodeOther descodifica os raw_events "other:<Tipo>" úteis à ingestão. Tipos desconhecidos → nil.
func DecodeOther(subtype string, payload []byte) (*wa.OtherInfo, error) {
	switch subtype {
	case "Contact":
		var e events.Contact
		if err := json.Unmarshal(payload, &e); err != nil {
			return nil, err
		}
		o := &wa.OtherInfo{Kind: "contact", JID: js(e.JID), TS: e.Timestamp}
		if e.Action != nil {
			o.Name, o.FirstName = e.Action.GetFullName(), e.Action.GetFirstName()
			if l := parseJID(e.Action.GetLidJID()); l != "" && l != o.JID {
				o.AltJID = l
			} else if p := parseJID(e.Action.GetPnJID()); p != "" && p != o.JID {
				o.AltJID = p
			}
		}
		return o, nil
	case "PushName":
		var e events.PushName
		if err := json.Unmarshal(payload, &e); err != nil {
			return nil, err
		}
		o := &wa.OtherInfo{Kind: "push_name", JID: js(e.JID), AltJID: js(e.JIDAlt), Name: e.NewPushName}
		if e.Message != nil {
			o.TS = e.Message.Timestamp
		}
		return o, nil
	case "GroupInfo":
		var e events.GroupInfo
		if err := json.Unmarshal(payload, &e); err != nil {
			return nil, err
		}
		o := &wa.OtherInfo{Kind: "group_info", JID: js(e.JID), TS: e.Timestamp}
		if e.Name != nil {
			n := e.Name.Name
			o.GroupName = &n
		}
		if e.Topic != nil {
			t := e.Topic.Topic
			o.GroupTopic = &t
		}
		for _, j := range e.Join {
			o.Join = append(o.Join, js(j))
		}
		for _, j := range e.Leave {
			o.Leave = append(o.Leave, js(j))
		}
		for _, j := range e.Promote {
			o.Promote = append(o.Promote, js(j))
		}
		for _, j := range e.Demote {
			o.Demote = append(o.Demote, js(j))
		}
		return o, nil
	case "JoinedGroup":
		var e events.JoinedGroup
		if err := json.Unmarshal(payload, &e); err != nil {
			return nil, err
		}
		n, t := e.GroupInfo.Name, e.GroupInfo.Topic
		o := &wa.OtherInfo{Kind: "group_info", JID: js(e.JID), GroupName: &n, GroupTopic: &t}
		for _, p := range e.Participants {
			o.Join = append(o.Join, js(p.JID))
		}
		return o, nil
	case "MediaRetry":
		var e events.MediaRetry
		if err := json.Unmarshal(payload, &e); err != nil {
			return nil, err
		}
		return &wa.OtherInfo{Kind: "media_retry", TS: e.Timestamp, MediaRetry: &wa.MediaRetry{MessageID: string(e.MessageID),
			ChatJID: js(e.ChatID), SenderJID: js(e.SenderID), FromMe: e.FromMe, Raw: payload}}, nil
	}
	return nil, nil
}
