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

// Os erros são montados como a whatsmeow os devolve (send.go, user.go).
func TestSendErrClassification(t *testing.T) {
	iq := func(code int) error { return &whatsmeow.IQError{Code: code, Text: "x"} }
	lidFetch := func(err error) error {
		return fmt.Errorf("failed to get user info for 15550001111@s.whatsapp.net to fill LID cache: %w", fmt.Errorf("failed to send usync query: %w", err))
	}
	ack := func(code int) error { return fmt.Errorf("%w %d", whatsmeow.ErrServerReturnedError, code) }
	cases := []struct {
		name, reason, typ string
		code              int
		err               error
	}{
		{"sem LID", wa.ReasonNotOnWhatsApp, "ErrRecipientNotOnWhatsApp", 0, fmt.Errorf("%w: no LID found", whatsmeow.ErrRecipientNotOnWhatsApp)},
		{"usync recusado", wa.ReasonLIDUnresolved, "IQError", 404, lidFetch(iq(404))},
		{"usync inesperado", wa.ReasonLIDUnresolved, "IQError", 0, lidFetch(iq(0))},
		{"usync incompleto", wa.ReasonLIDUnresolved, "ElementMissingError", 0, lidFetch(&whatsmeow.ElementMissingError{Tag: "list", In: "usync"})},
		{"usync 503", "", "IQError", 503, lidFetch(iq(503))},
		{"usync timeout", "", "ErrIQTimedOut", 0, lidFetch(whatsmeow.ErrIQTimedOut)},
		{"ack 400", wa.ReasonRefused, "ErrServerReturnedError", 400, ack(400)},
		{"ack 406", wa.ReasonRefused, "ErrServerReturnedError", 406, ack(406)},
		{"ack 401", "", "ErrServerReturnedError", 401, ack(401)},
		{"ack 429", "", "ErrServerReturnedError", 429, ack(429)},
		{"ack 463 (conta restrita)", "", "ErrServerReturnedError", 463, ack(463)},
		{"ack 500", "", "ErrServerReturnedError", 500, ack(500)},
		{"fora do grupo", wa.ReasonRefused, "ErrNotInGroup", 0, fmt.Errorf("failed to get group members: %w", whatsmeow.ErrNotInGroup)},
		{"servidor desconhecido", wa.ReasonInvalidJID, "ErrUnknownServer", 0, fmt.Errorf("%w x", whatsmeow.ErrUnknownServer)},
		{"sessão de cifra", wa.ReasonNoSession, "ErrNoSession", 0, fmt.Errorf("%w with x", whatsmeow.ErrNoSession)},
		{"sem ligação", "", "ErrNotConnected", 0, whatsmeow.ErrNotConnected},
		{"ligação caiu", "", "DisconnectedError", 0, &whatsmeow.DisconnectedError{Action: "message send"}},
		{"sem resposta", "", "ErrMessageTimedOut", 0, whatsmeow.ErrMessageTimedOut},
		{"prazo", "", "context.DeadlineExceeded", 0, context.DeadlineExceeded},
		{"desconhecido", "", "", 0, errors.New("database is locked")},
	}
	for _, c := range cases {
		var e *wa.SendError
		got := sendErr(c.err)
		if !errors.As(got, &e) {
			t.Fatalf("%s: %T", c.name, got)
		}
		if e.Reason != c.reason || e.Type != c.typ || e.Code != c.code {
			t.Errorf("%s: %+v", c.name, e)
		}
		if !errors.Is(got, c.err) || got.Error() != c.err.Error() {
			t.Errorf("%s: erro original perdido: %v", c.name, got)
		}
	}
	if sendErr(nil) != nil {
		t.Error("nil tem de continuar nil")
	}
	// upload/montagem: um 4xx não é do destinatário
	var e *wa.SendError
	if up := describeErr(fmt.Errorf("upload: %w", iq(403))); !errors.As(sendErr(up), &e) || e.Code != 403 {
		t.Errorf("upload: %+v", e)
	}
}

func TestGroupErrKeepsOriginal(t *testing.T) {
	err := groupErr(&whatsmeow.IQError{Code: 403, Text: "forbidden"})
	var e *wa.SendError
	if !errors.Is(err, wa.ErrGroupForbidden) || !errors.As(err, &e) || e.Code != 403 || e.Type != "IQError" || e.Reason != "" {
		t.Fatalf("%+v", err)
	}
	if groupErr(nil) != nil {
		t.Fatal("nil tem de continuar nil")
	}
}

func TestResolvedJIDPrefersPhone(t *testing.T) {
	pn := types.NewJID("15550001111", types.DefaultUserServer)
	lid := types.NewJID("88800000000001", types.HiddenUserServer)
	if got := resolvedJID(types.IsOnWhatsAppResponse{JID: lid, PhoneNumber: pn}); got != pn {
		t.Errorf("%s", got)
	}
	if got := resolvedJID(types.IsOnWhatsAppResponse{JID: lid}); got != lid {
		t.Errorf("sem número: %s", got)
	}
}
