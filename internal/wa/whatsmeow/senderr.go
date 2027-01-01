package whatsmeow

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"

	"go.mau.fi/whatsmeow"

	"wa-mcp/internal/wa"
)

// namedErrs: erros-sentinela da whatsmeow que interessa reconhecer na auditoria (o tipo Go seria só *errors.errorString).
var namedErrs = []struct {
	err  error
	name string
}{
	{whatsmeow.ErrRecipientNotOnWhatsApp, "ErrRecipientNotOnWhatsApp"},
	{whatsmeow.ErrServerReturnedError, "ErrServerReturnedError"},
	{whatsmeow.ErrMessageTimedOut, "ErrMessageTimedOut"},
	{whatsmeow.ErrIQTimedOut, "ErrIQTimedOut"},
	{whatsmeow.ErrNotConnected, "ErrNotConnected"},
	{whatsmeow.ErrNotLoggedIn, "ErrNotLoggedIn"},
	{whatsmeow.ErrNoSession, "ErrNoSession"},
	{whatsmeow.ErrUnknownServer, "ErrUnknownServer"},
	{whatsmeow.ErrRecipientADJID, "ErrRecipientADJID"},
	{whatsmeow.ErrBroadcastListUnsupported, "ErrBroadcastListUnsupported"},
	{whatsmeow.ErrGroupNotFound, "ErrGroupNotFound"},
	{whatsmeow.ErrNotInGroup, "ErrNotInGroup"},
	{whatsmeow.ErrNoPermissionInGroup, "ErrNoPermissionInGroup"},
	{whatsmeow.ErrInvalidImageFormat, "ErrInvalidImageFormat"},
	{context.DeadlineExceeded, "context.DeadlineExceeded"},
	{context.Canceled, "context.Canceled"},
}

// ackCodeRe: SendMessage só dá o código do servidor no texto ("server returned error 463").
var ackCodeRe = regexp.MustCompile(`server returned error (\d{1,5})\b`)

// describeErr embrulha err com o tipo e o código do WhatsApp, sem o classificar (Reason vazio = geral).
func describeErr(err error) error {
	var done *wa.SendError
	if err == nil || errors.As(err, &done) {
		return err
	}
	e := &wa.SendError{Err: err}
	for _, n := range namedErrs {
		if errors.Is(err, n.err) {
			e.Type = n.name
			break
		}
	}
	var iq *whatsmeow.IQError
	var disc *whatsmeow.DisconnectedError
	var missing *whatsmeow.ElementMissingError
	switch {
	case errors.As(err, &iq):
		e.Code = iq.Code
		if e.Type == "" {
			e.Type = "IQError"
		}
	case errors.As(err, &disc):
		e.Type = "DisconnectedError"
	case errors.As(err, &missing):
		e.Type = "ElementMissingError"
	case e.Type == "ErrServerReturnedError":
		if m := ackCodeRe.FindStringSubmatch(err.Error()); m != nil {
			e.Code, _ = strconv.Atoi(m[1])
		}
	}
	return e
}

// sendErr descreve um erro de SendMessage/IsOnWhatsApp e diz se é do destinatário. Na dúvida fica geral: um erro
// desconhecido tem de continuar a contar para o kill switch automático.
func sendErr(err error) error {
	d := describeErr(err)
	var e *wa.SendError
	if d == nil || !errors.As(d, &e) || e.Reason != "" {
		return d
	}
	e.Reason = recipientReason(err, e)
	return d
}

func recipientReason(err error, e *wa.SendError) string {
	switch e.Type {
	case "ErrRecipientNotOnWhatsApp":
		return wa.ReasonNotOnWhatsApp
	case "ErrUnknownServer", "ErrRecipientADJID", "ErrBroadcastListUnsupported":
		return wa.ReasonInvalidJID
	case "ErrGroupNotFound", "ErrNotInGroup", "ErrNoPermissionInGroup":
		return wa.ReasonRefused
	case "ErrNoSession":
		return wa.ReasonNoSession
	case "IQError", "ErrServerReturnedError", "ElementMissingError":
		// SendMessage pede os dados do número (usync) quando não conhece o LID dele
		lid := strings.Contains(err.Error(), "to fill LID cache")
		switch {
		case lid && (e.Code == 0 || recipientCode(e.Code)):
			return wa.ReasonLIDUnresolved
		case recipientCode(e.Code):
			return wa.ReasonRefused
		}
	}
	return ""
}

// recipientCode: 4xx que dizem respeito ao destinatário. Ficam de fora os que falam da conta ou da sessão:
// 401 (sessão), 408 (timeout), 419/429 (limites do servidor) e 463 (conta restrita, especificacao.md §4.8).
func recipientCode(n int) bool {
	switch n {
	case 401, 408, 419, 429, 463:
		return false
	}
	return n >= 400 && n < 500
}
