package whatsmeow

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

var dec = &Decoder{OwnPN: "1555900000000@s.whatsapp.net", OwnLID: "111@lid"}

func live(t *testing.T, info types.MessageInfo, m *waE2E.Message, isEdit bool) []byte {
	t.Helper()
	pb, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(rawMessage{Info: info, Message: pb, IsEdit: isEdit})
	return b
}

func info(id string) types.MessageInfo {
	return types.MessageInfo{ID: id, Timestamp: time.Unix(1_765_000_000, 0),
		MessageSource: types.MessageSource{Chat: types.NewJID("1555911111111", types.DefaultUserServer), Sender: types.NewADJID("1555911111111", 0, 3)}}
}

func TestDecodeTextAndDeviceStripped(t *testing.T) {
	p, err := dec.DecodeLive(live(t, info("A1"), &waE2E.Message{Conversation: proto.String("olá")}, false))
	if err != nil {
		t.Fatal(err)
	}
	if p.Msg == nil || p.Msg.Type != "text" || p.Msg.Text != "olá" || p.Info.SenderJID != "1555911111111@s.whatsapp.net" {
		t.Fatalf("%+v %+v", p.Info, p.Msg)
	}
}

func TestDecodeViewOnceImage(t *testing.T) {
	m := &waE2E.Message{ViewOnceMessageV2: &waE2E.FutureProofMessage{Message: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		Caption: proto.String("só uma vez"), Mimetype: proto.String("image/jpeg"), DirectPath: proto.String("/v/x"), MediaKey: []byte{1, 2}, FileSHA256: make([]byte, 32)}}}}
	p, err := dec.DecodeLive(live(t, info("V1"), m, false))
	if err != nil {
		t.Fatal(err)
	}
	if p.Msg == nil || p.Msg.Type != "image" || !p.Msg.IsViewOnce || p.Msg.Media == nil || p.Msg.Media.DirectPath != "/v/x" {
		t.Fatalf("%+v", p.Msg)
	}
}

func TestDecodeRevokeAndReaction(t *testing.T) {
	key := &waCommon.MessageKey{RemoteJID: proto.String("1555911111111@s.whatsapp.net"), FromMe: proto.Bool(false), ID: proto.String("T1")}
	p, err := dec.DecodeLive(live(t, info("R1"), &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: key}}, false))
	if err != nil {
		t.Fatal(err)
	}
	if p.Mut == nil || p.Mut.Kind != "revoke" || p.Mut.TargetID != "T1" {
		t.Fatalf("revoke: %+v", p.Mut)
	}
	p, _ = dec.DecodeLive(live(t, info("X1"), &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Key: key, Text: proto.String("👍"), SenderTimestampMS: proto.Int64(1)}}, false))
	if p.Mut == nil || p.Mut.Kind != "reaction" || p.Mut.Emoji != "👍" || p.Mut.TargetID != "T1" {
		t.Fatalf("reaction: %+v", p.Mut)
	}
	edit := &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(), Key: key,
		EditedMessage: &waE2E.Message{Conversation: proto.String("corrigido")}}}
	p, _ = dec.DecodeLive(live(t, info("E1"), edit, false))
	if p.Mut == nil || p.Mut.Kind != "edit" || p.Mut.Text != "corrigido" || p.Mut.TargetID != "T1" {
		t.Fatalf("edit: %+v", p.Mut)
	}
}

func TestDecodeHistory(t *testing.T) {
	h := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT.Enum(),
		PhoneNumberToLidMappings: []*waHistorySync.PhoneNumberToLIDMapping{{PnJID: proto.String("1555911111111@s.whatsapp.net"), LidJID: proto.String("222@lid")}},
		Conversations: []*waHistorySync.Conversation{{ID: proto.String("1555911111111@s.whatsapp.net"), Name: proto.String("Ana"),
			Messages: []*waHistorySync.HistorySyncMsg{
				{Message: &waWeb.WebMessageInfo{Key: &waCommon.MessageKey{ID: proto.String("H1"), FromMe: proto.Bool(true)}, MessageTimestamp: proto.Uint64(1_700_000_000),
					Message: &waE2E.Message{Conversation: proto.String("antiga")}, Status: waWeb.WebMessageInfo_READ.Enum()}},
				{Message: &waWeb.WebMessageInfo{Key: &waCommon.MessageKey{ID: proto.String("H2")}, MessageTimestamp: proto.Uint64(1_700_000_100),
					MessageStubType: waWeb.WebMessageInfo_REVOKE.Enum()}},
			}}}}
	b, _ := proto.Marshal(h)
	hb, err := dec.DecodeHistory(b)
	if err != nil {
		t.Fatal(err)
	}
	if len(hb.LIDMappings) != 1 || len(hb.Conversations) != 1 || len(hb.Conversations[0].Messages) != 2 {
		t.Fatalf("%+v", hb)
	}
	m0, m1 := hb.Conversations[0].Messages[0], hb.Conversations[0].Messages[1]
	if m0.Info.SenderJID != dec.OwnPN || m0.Msg.Status != "read" || m0.Msg.Text != "antiga" {
		t.Fatalf("m0 %+v %+v", m0.Info, m0.Msg)
	}
	if m1.Msg.Type != "revoked" || !m1.Msg.Revoked || m1.Info.SenderJID != "1555911111111@s.whatsapp.net" {
		t.Fatalf("m1 %+v", m1.Msg)
	}
}

func TestRedact(t *testing.T) {
	in := `Updating push name of 1555999998810@s.whatsapp.net from "Fulano" to 'Ciclano'`
	out := Redact(in)
	if strings.Contains(out, "Fulano") || strings.Contains(out, "Ciclano") || strings.Contains(out, "155599999") {
		t.Fatalf("não mascarou: %s", out)
	}
	if !strings.Contains(out, "…8810@s.whatsapp.net") {
		t.Fatalf("esperava os 4 últimos dígitos: %s", out)
	}
}

func TestDecodeSentVia(t *testing.T) {
	own, _ := types.ParseJID("1555900000001@s.whatsapp.net")
	info := types.MessageInfo{MessageSource: types.MessageSource{Chat: own, Sender: own, IsFromMe: true}, ID: "3EB0X", Timestamp: time.Now()}
	pb, _ := proto.Marshal(&waE2E.Message{Conversation: proto.String("[teste]")})
	b, _ := json.Marshal(rawMessage{Info: info, Message: pb, SentVia: "wa-mcp"})
	p, err := (&Decoder{OwnPN: own.String()}).DecodeLive(b)
	if err != nil || p.Info.SentVia != "wa-mcp" || !p.Info.FromMe || p.Msg == nil || p.Msg.Text != "[teste]" {
		t.Fatalf("%+v %v", p, err)
	}
}
