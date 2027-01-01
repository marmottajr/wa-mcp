package send

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"wa-mcp/internal/logredact"
	"wa-mcp/internal/wa"
)

// Falhas de envio: o que fica registado, o que o chamador recebe e o que conta para o kill switch automático
// (docs/DECISIONS.md, 89).

// CodeRecipientUnavailable: o problema é com aquele destinatário, não com o serviço.
const CodeRecipientUnavailable = "destinatario_indisponivel"

const (
	maxConsecFails    = 3                // falhas gerais seguidas, ou destinatários diferentes a falhar seguidos
	maxRecipientFails = 3                // falhas do mesmo destinatário antes da pausa
	recipientCooldown = 15 * time.Minute // duração da pausa; também o tempo que uma falha fica na memória
	maxErrorRunes     = 200
)

type failure struct {
	code   string // auditoria/outbox: timeout | not_connected | server_error | destinatario_indisponivel | códigos de grupo/perfil
	reason string // wa.Reason*; vazio = falha geral
	typ    string
	waCode int
	msg    string // erro original, mascarado
}

// classifyFailure: private são os textos do pedido, para o caso de um erro os repetir.
func classifyFailure(err error, private ...string) failure {
	f := failure{code: classify(err), msg: sanitizeError(err, private...)}
	var se *wa.SendError
	if errors.As(err, &se) {
		f.typ, f.waCode, f.reason = se.Type, se.Code, se.Reason
		if f.reason != "" {
			f.code = CodeRecipientUnavailable
		}
		return f
	}
	root := err
	for u := errors.Unwrap(root); u != nil; u = errors.Unwrap(root) {
		root = u
	}
	f.typ = fmt.Sprintf("%T", root)
	return f
}

// detail: "tipo=iq_error codigo=404 erro=…" (send_audit.block_reason, depois do código).
func (f failure) detail() string {
	d := "tipo=" + f.typ
	if f.waCode != 0 {
		d += fmt.Sprintf(" codigo=%d", f.waCode)
	}
	return d + " erro=" + f.msg
}

func (f failure) auditReason() string { return f.code + ": " + f.detail() }

func (f failure) logAttrs() []any {
	scope := "geral"
	if f.reason != "" {
		scope = "destinatario"
	}
	return []any{"code", f.code, "scope", scope, "err_type", f.typ, "err_code", f.waCode, "err", f.msg}
}

// toolErr: erro para o chamador, sem o texto do erro original.
func (f failure) toolErr() *Err {
	switch {
	case f.reason != "":
		x := map[string]any{"reason": f.reason}
		if f.waCode != 0 {
			x["wa_code"] = f.waCode
		}
		return &Err{Code: CodeRecipientUnavailable, Extra: x}
	case f.code == "not_connected":
		return E("not_connected")
	}
	return E("internal")
}

var (
	errURLRe    = regexp.MustCompile(`[a-z]+://[^\s"]+`)
	errSecretRe = regexp.MustCompile(`(?i)\b(auth|token|secret|password|key)=[^\s"&]+`)
)

// sanitizeError: uma linha curta, sem números completos, texto entre aspas, URLs, segredos nem textos do pedido.
func sanitizeError(err error, private ...string) string {
	m := err.Error()
	for _, p := range private {
		if len([]rune(p)) >= 4 { // mais curto apagaria palavras do próprio erro
			m = strings.ReplaceAll(m, p, "[conteúdo]")
		}
	}
	m = errURLRe.ReplaceAllString(m, "[url]")
	m = errSecretRe.ReplaceAllString(m, "$1=[oculto]")
	m = strings.TrimSpace(spaceRe.ReplaceAllString(logredact.Redact(m), " "))
	if r := []rune(m); len(r) > maxErrorRunes {
		m = string(r[:maxErrorRunes]) + "…"
	}
	return m
}

func privateTexts(m wa.OutMessage) []string {
	out := []string{m.Text}
	if m.Media != nil {
		out = append(out, m.Media.Caption, m.Media.FileName)
	}
	if m.Quote != nil {
		out = append(out, m.Quote.Text)
	}
	return out
}

// ---------- contagem (em memória, sempre com Service.mu) ----------

// failStreak: falhas desde o último envio com sucesso.
type failStreak struct {
	general int
	to      map[string]bool // destinos que falharam, por qualquer motivo
}

type recipientFails struct {
	n    int
	last time.Time
}

// noteFailure conta uma falha para o kill switch automático. Repetir a falha de um só destinatário nunca chega para o
// ativar; falhas gerais contam todas, e vários destinatários diferentes a falhar são um problema geral.
func (s *Service) noteFailure(ctx context.Context, to string, general bool) {
	if s.streak.to == nil {
		s.streak.to = map[string]bool{}
	}
	s.streak.to[to] = true
	if general {
		s.streak.general++
	}
	reason := ""
	switch {
	case s.streak.general >= maxConsecFails:
		reason = "3 falhas de envio seguidas"
	case len(s.streak.to) >= maxConsecFails:
		reason = "falhas de envio seguidas com 3 destinatários diferentes"
	}
	if reason != "" && s.KS != nil && s.engage(ctx, "read_only", reason, "auto:send_failures") {
		s.streak = failStreak{} // contado: depois de o dono o desligar, recomeça do zero
	}
}

func (s *Service) noteSendFailure(ctx context.Context, to string, f failure) {
	if f.reason != "" {
		s.noteRecipientFailure(to)
	}
	s.noteFailure(ctx, to, f.reason == "")
}

func (s *Service) noteSuccess(to string) {
	s.streak = failStreak{}
	delete(s.recipients, to)
}

func (s *Service) noteRecipientFailure(to string) {
	now := s.now()
	if s.recipients == nil {
		s.recipients = map[string]recipientFails{}
	}
	for k, v := range s.recipients {
		if now.Sub(v.last) >= recipientCooldown {
			delete(s.recipients, k)
		}
	}
	s.recipients[to] = recipientFails{n: s.recipients[to].n + 1, last: now}
}

// inCooldown recusa um destinatário que acabou de falhar várias vezes, sem afetar os outros.
func (s *Service) inCooldown(to string) *Err {
	v := s.recipients[to]
	left := recipientCooldown - s.now().Sub(v.last)
	if v.n < maxRecipientFails || left <= 0 {
		return nil
	}
	return &Err{Code: CodeRecipientUnavailable, Rule: "recipient_cooldown", RetryAfter: max(1, int(left.Seconds()))}
}
