package whatsmeow

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"

	"wa-mcp/internal/wa"
)

func TestSendErrorClassification(t *testing.T) {
	// as mesmas embalagens que SendMessage usa
	lid := func(err error) error {
		return fmt.Errorf("failed to get user info for %s to fill LID cache: %w", "15550001111@s.whatsapp.net", fmt.Errorf("failed to send usync query: %w", err))
	}
	ack := func(code int) error { return fmt.Errorf("%w %d", whatsmeow.ErrServerReturnedError, code) }
	for _, c := range []struct {
		err    error
		typ    string
		code   int
		reason string
	}{
		{fmt.Errorf("%w: no LID found for x from server", whatsmeow.ErrRecipientNotOnWhatsApp), "recipient_not_on_whatsapp", 0, wa.ReasonNotOnWhatsApp},
		{whatsmeow.ErrRecipientADJID, "invalid_recipient", 0, wa.ReasonInvalidRecipient},
		{fmt.Errorf("%w x", whatsmeow.ErrUnknownServer), "invalid_recipient", 0, wa.ReasonInvalidRecipient},
		{fmt.Errorf("failed to get group members: %w", whatsmeow.ErrNotInGroup), "group_refused", 0, wa.ReasonRefused},
		{lid(whatsmeow.ErrIQNotFound), "iq_error", 404, wa.ReasonLookupFailed},
		{lid(&whatsmeow.ElementMissingError{Tag: "list", In: "x"}), "incomplete_response", 0, wa.ReasonLookupFailed},
		{ack(403), "message_refused", 403, wa.ReasonRefused},
		{ack(479), "message_refused", 479, wa.ReasonRefused},
		// gerais: conta, sessão, servidor, ligação
		{ack(401), "message_refused", 401, ""},
		{ack(429), "message_refused", 429, ""},
		{ack(463), "message_refused", 463, ""},
		{ack(500), "message_refused", 500, ""},
		{lid(whatsmeow.ErrIQRateOverLimit), "iq_error", 429, ""},
		{lid(whatsmeow.ErrIQNotAuthorized), "iq_error", 401, ""},
		{lid(whatsmeow.ErrIQServiceUnavailable), "iq_error", 503, ""},
		{lid(&whatsmeow.IQError{}), "iq_error", 0, ""},
		{lid(whatsmeow.ErrIQTimedOut), "timeout", 0, ""},
		{whatsmeow.ErrMessageTimedOut, "timeout", 0, ""},
		{context.DeadlineExceeded, "timeout", 0, ""},
		{context.Canceled, "cancelled", 0, ""},
		{whatsmeow.ErrNotConnected, "disconnected", 0, ""},
		{&whatsmeow.DisconnectedError{Action: "message send"}, "disconnected", 0, ""},
		{whatsmeow.ErrNotLoggedIn, "not_logged_in", 0, ""},
		{errors.New("database is locked"), "other", 0, ""},
	} {
		var e *wa.SendError
		err := sendError(c.err)
		if !errors.As(err, &e) || e.Type != c.typ || e.Code != c.code || e.Reason != c.reason || !errors.Is(err, c.err) || err.Error() != c.err.Error() {
			t.Errorf("%v: %+v", c.err, e)
		}
	}
	if sendError(nil) != nil {
		t.Error("nil tem de continuar nil")
	}
	// o upload da média falha antes de haver destinatário
	var e *wa.SendError
	if !errors.As(contentError(fmt.Errorf("upload: %w", whatsmeow.ErrIQForbidden)), &e) || e.Reason != "" || e.Code != 403 {
		t.Errorf("upload: %+v", e)
	}
	// JID inválido: nunca chega à rede
	_, err := (&Adapter{}).Send(context.Background(), wa.OutMessage{ChatJID: "1:2:3@s.whatsapp.net"})
	if !errors.As(err, &e) || e.Reason != wa.ReasonInvalidRecipient {
		t.Errorf("JID inválido: %v", err)
	}
}

func TestResolvedJIDPrefersTheNumber(t *testing.T) {
	pn, lid := types.NewJID("15550001111", types.DefaultUserServer), types.NewJID("99900000077", types.HiddenUserServer)
	for _, c := range []struct {
		in   []types.IsOnWhatsAppResponse
		want string
	}{
		{nil, ""},
		{[]types.IsOnWhatsAppResponse{{JID: lid, PhoneNumber: pn}}, ""}, // IsIn=false
		{[]types.IsOnWhatsAppResponse{{JID: lid, PhoneNumber: pn, IsIn: true}}, pn.String()},
		{[]types.IsOnWhatsAppResponse{{JID: pn, IsIn: true}}, pn.String()},
		{[]types.IsOnWhatsAppResponse{{JID: lid, IsIn: true}}, lid.String()},
	} {
		if got, ok := resolvedJID(c.in); got != c.want || ok != (c.want != "") {
			t.Errorf("%+v: %q %v", c.in, got, ok)
		}
	}
}
