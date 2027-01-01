package wa

// Motivos de SendError.Reason: a falha é do DESTINATÁRIO (ou do chat), não da sessão nem do servidor.
const (
	ReasonNotOnWhatsApp = "not_on_whatsapp"   // o número não está no WhatsApp
	ReasonLIDUnresolved = "lid_unresolved"    // o servidor não deu o LID/dados deste número
	ReasonInvalidJID    = "invalid_jid"       // JID malformado ou de um servidor que não aceita mensagens
	ReasonRefused       = "recipient_refused" // recusa 4xx do servidor para este destinatário
	ReasonNoSession     = "no_session"        // não foi possível abrir sessão de cifra com os dispositivos dele
)

// SendError embrulha o erro original da biblioteca com o que o adaptador sabe dele. Só o adaptador conhece os
// tipos da whatsmeow; internal/send decide com estes campos (quem conta para o kill switch, o que se audita).
type SendError struct {
	Reason string // Reason* = falha ligada a um destinatário; vazio = falha geral (ou desconhecida)
	Type   string // nome do erro da whatsmeow (ex.: ErrRecipientNotOnWhatsApp, IQError); vazio = desconhecido
	Code   int    // código numérico do WhatsApp (0 = sem código)
	Err    error
}

func (e *SendError) Error() string { return e.Err.Error() }
func (e *SendError) Unwrap() error { return e.Err }
