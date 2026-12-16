package whatsmeow

import (
	"fmt"

	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"google.golang.org/protobuf/proto"
)

// InspectHistory looks for a message id in a history sync blob and describes the STRUCTURE of the
// entries where it appears (key, stub, present fields) — never the content. Diagnostics.
func InspectHistory(blob []byte, id string) ([]string, error) {
	var h waHistorySync.HistorySync
	if err := proto.Unmarshal(blob, &h); err != nil {
		return nil, err
	}
	var out []string
	for _, c := range h.GetConversations() {
		for _, hm := range c.GetMessages() {
			w := hm.GetMessage()
			k := w.GetKey()
			m := w.GetMessage()
			hit := k.GetID() == id
			pm := m.GetProtocolMessage()
			if pm == nil {
				pm = m.GetEditedMessage().GetMessage().GetProtocolMessage()
			}
			if pm.GetKey().GetID() == id {
				hit = true
			}
			if !hit {
				continue
			}
			fields := ""
			if m != nil {
				fields = presentFields(m)
			}
			out = append(out, fmt.Sprintf("sync=%s conv=%s key=%s fromMe=%v ts=%d stub=%s status=%s fields=[%s] proto=%s target=%s",
				h.GetSyncType(), c.GetID(), k.GetID(), k.GetFromMe(), w.GetMessageTimestamp(), w.GetMessageStubType(), w.GetStatus(), fields, pm.GetType(), pm.GetKey().GetID()))
		}
	}
	return out, nil
}
