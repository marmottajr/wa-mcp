package wa

// Motivos por que um envio falhou só para um destinatário (SendError.Reason).
const (
	ReasonNotOnWhatsApp    = "not_on_whatsapp"     // o número não tem conta (ou o servidor não devolveu o LID)
	ReasonInvalidRecipient = "invalid_recipient"   // JID inválido ou de um tipo que não recebe mensagens
	ReasonRefused          = "refused_by_whatsapp" // o servidor recusou a mensagem para este destinatário (4xx)
	ReasonLookupFailed     = "lookup_failed"       // a consulta do número, do LID ou dos dispositivos foi recusada ou veio incompleta
)

// SendError — falha de uma chamada ao WhatsApp, descrita pelo adaptador (o único que conhece os tipos da biblioteca).
// Reason preenchido = o problema é do destinatário; vazio = falha geral (ligação, sessão, servidor, conta).
type SendError struct {
	Type   string // classe estável do erro original (ex.: iq_error)
	Code   int    // código do servidor; 0 = sem código
	Reason string
	Err    error // erro original: pode trazer números e JIDs, mascarar antes de registar
}

func (e *SendError) Error() string { return e.Err.Error() }
func (e *SendError) Unwrap() error { return e.Err }
