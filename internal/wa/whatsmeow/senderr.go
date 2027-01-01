package whatsmeow

import (
	"context"
	"errors"
	"regexp"
	"strconv"

	"go.mau.fi/whatsmeow"

	"wa-mcp/internal/wa"
)

// A whatsmeow só dá o código da recusa de uma mensagem no texto ("server returned error 479").
var ackCodeRe = regexp.MustCompile(`server returned error (\d+)`)

// recipientCode: 4xx recusa o destinatário, exceto os que falam da sessão ou da conta inteira: 401 (sessão),
// 408 (timeout), 419 e 429 (limites) e 463 (conta restrita para contactos novos, especificacao.md, «Kill switch»).
func recipientCode(code int) bool {
	switch code {
	case 401, 408, 419, 429, 463:
		return false
	}
	return code >= 400 && code < 500
}

// sendError descreve um erro de SendMessage, MarkRead ou IsOnWhatsApp. Na dúvida a falha é geral.
func sendError(err error) error {
	if err == nil {
		return nil
	}
	e := &wa.SendError{Err: err}
	var iq *whatsmeow.IQError
	var missing *whatsmeow.ElementMissingError
	var disconnected *whatsmeow.DisconnectedError
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, whatsmeow.ErrIQTimedOut), errors.Is(err, whatsmeow.ErrMessageTimedOut):
		e.Type = "timeout"
	case errors.Is(err, context.Canceled):
		e.Type = "cancelled"
	case errors.Is(err, whatsmeow.ErrNotConnected), errors.As(err, &disconnected):
		e.Type = "disconnected"
	case errors.Is(err, whatsmeow.ErrNotLoggedIn):
		e.Type = "not_logged_in"
	case errors.Is(err, whatsmeow.ErrRecipientNotOnWhatsApp):
		e.Type, e.Reason = "recipient_not_on_whatsapp", wa.ReasonNotOnWhatsApp
	case errors.Is(err, whatsmeow.ErrRecipientADJID), errors.Is(err, whatsmeow.ErrUnknownServer), errors.Is(err, whatsmeow.ErrBroadcastListUnsupported):
		e.Type, e.Reason = "invalid_recipient", wa.ReasonInvalidRecipient
	case errors.Is(err, whatsmeow.ErrGroupNotFound), errors.Is(err, whatsmeow.ErrNotInGroup), errors.Is(err, whatsmeow.ErrNoPermissionInGroup):
		e.Type, e.Reason = "group_refused", wa.ReasonRefused
	case errors.Is(err, whatsmeow.ErrServerReturnedError):
		e.Type = "message_refused"
		if m := ackCodeRe.FindStringSubmatch(err.Error()); m != nil {
			e.Code, _ = strconv.Atoi(m[1])
		}
		if recipientCode(e.Code) {
			e.Reason = wa.ReasonRefused
		}
	case errors.As(err, &iq): // consulta do LID, dos dispositivos ou do grupo de destino
		e.Type, e.Code = "iq_error", iq.Code
		if recipientCode(e.Code) {
			e.Reason = wa.ReasonLookupFailed
		}
	case errors.As(err, &missing):
		e.Type, e.Reason = "incomplete_response", wa.ReasonLookupFailed
	default:
		e.Type = "other"
	}
	return e
}

// contentError: falha a preparar a mensagem (ex.: upload da média). Nunca é culpa do destinatário.
func contentError(err error) error {
	err = sendError(err)
	var e *wa.SendError
	if errors.As(err, &e) {
		e.Reason = ""
	}
	return err
}

func invalidJID(err error) error {
	return &wa.SendError{Type: "invalid_jid", Reason: wa.ReasonInvalidRecipient, Err: err}
}
