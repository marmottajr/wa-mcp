package whatsmeow

import (
	"fmt"

	waLog "go.mau.fi/whatsmeow/util/log"

	"wa-mcp/internal/logredact"
)

// whatsmeow library logs: the texts may contain phone numbers, JIDs and, at DEBUG level,
// names and content coming from third parties (untrusted, private data). This wrapper always masks
// long numbers (only the last 4 digits remain), message ids and any text between quotes
// or XML element content. The logic lives in internal/logredact (the same as for the application's slog logs).
func Redact(s string) string { return logredact.Redact(s) }

type redactLogger struct{ l waLog.Logger }

// RedactingLogger wraps a waLog.Logger.
func RedactingLogger(l waLog.Logger) waLog.Logger { return &redactLogger{l} }

func (r *redactLogger) Errorf(m string, a ...any)   { r.l.Errorf("%s", Redact(fmt.Sprintf(m, a...))) }
func (r *redactLogger) Warnf(m string, a ...any)    { r.l.Warnf("%s", Redact(fmt.Sprintf(m, a...))) }
func (r *redactLogger) Infof(m string, a ...any)    { r.l.Infof("%s", Redact(fmt.Sprintf(m, a...))) }
func (r *redactLogger) Debugf(m string, a ...any)   { r.l.Debugf("%s", Redact(fmt.Sprintf(m, a...))) }
func (r *redactLogger) Sub(mod string) waLog.Logger { return &redactLogger{r.l.Sub(mod)} }
