package whatsmeow

import (
	"fmt"

	waLog "go.mau.fi/whatsmeow/util/log"

	"wa-mcp/internal/logredact"
)

// Logs da biblioteca whatsmeow: os textos podem conter números de telefone, JIDs e, em DEBUG,
// nomes e conteúdo vindos de terceiros (dados não confiáveis e privados). Este embrulho mascara
// sempre números longos (fica só os 4 últimos dígitos), ids de mensagem e qualquer texto entre aspas
// ou conteúdo de elementos XML. A lógica está em internal/logredact (a mesma dos logs slog da aplicação).
func Redact(s string) string { return logredact.Redact(s) }

type redactLogger struct{ l waLog.Logger }

// RedactingLogger embrulha um waLog.Logger.
func RedactingLogger(l waLog.Logger) waLog.Logger { return &redactLogger{l} }

func (r *redactLogger) Errorf(m string, a ...any)   { r.l.Errorf("%s", Redact(fmt.Sprintf(m, a...))) }
func (r *redactLogger) Warnf(m string, a ...any)    { r.l.Warnf("%s", Redact(fmt.Sprintf(m, a...))) }
func (r *redactLogger) Infof(m string, a ...any)    { r.l.Infof("%s", Redact(fmt.Sprintf(m, a...))) }
func (r *redactLogger) Debugf(m string, a ...any)   { r.l.Debugf("%s", Redact(fmt.Sprintf(m, a...))) }
func (r *redactLogger) Sub(mod string) waLog.Logger { return &redactLogger{r.l.Sub(mod)} }
