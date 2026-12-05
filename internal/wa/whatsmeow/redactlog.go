package whatsmeow

import (
	"fmt"
	"regexp"

	waLog "go.mau.fi/whatsmeow/util/log"
)

// Logs da biblioteca whatsmeow: os textos podem conter números de telefone, JIDs e, em DEBUG,
// nomes e conteúdo vindos de terceiros (dados não confiáveis e privados). Este embrulho mascara
// sempre números longos (fica só os 4 últimos dígitos) e qualquer texto entre aspas.
var (
	reDigits = regexp.MustCompile(`\d{7,}`)
	reQuoted = regexp.MustCompile(`"[^"]*"|'[^']*'|“[^”]*”`)
)

func Redact(s string) string {
	s = reQuoted.ReplaceAllString(s, `"<redigido>"`)
	return reDigits.ReplaceAllStringFunc(s, func(d string) string { return "…" + d[len(d)-4:] })
}

type redactLogger struct{ l waLog.Logger }

// RedactingLogger embrulha um waLog.Logger.
func RedactingLogger(l waLog.Logger) waLog.Logger { return &redactLogger{l} }

func (r *redactLogger) Errorf(m string, a ...any)   { r.l.Errorf("%s", Redact(fmt.Sprintf(m, a...))) }
func (r *redactLogger) Warnf(m string, a ...any)    { r.l.Warnf("%s", Redact(fmt.Sprintf(m, a...))) }
func (r *redactLogger) Infof(m string, a ...any)    { r.l.Infof("%s", Redact(fmt.Sprintf(m, a...))) }
func (r *redactLogger) Debugf(m string, a ...any)   { r.l.Debugf("%s", Redact(fmt.Sprintf(m, a...))) }
func (r *redactLogger) Sub(mod string) waLog.Logger { return &redactLogger{r.l.Sub(mod)} }
