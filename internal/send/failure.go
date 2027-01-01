package send

// Falhas de envio: classificação (destinatário ou geral), registo do erro original e contagem para o kill switch
// automático. Ver docs/DECISIONS.md n.º 89.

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

// CodeRecipient: a falha é deste destinatário; os outros envios não são afetados.
const CodeRecipient = "destinatario_indisponivel"

const (
	maxFailures       = 3 // falhas gerais seguidas, ou destinatários diferentes a falhar seguidos → kill switch
	recipientStrikes  = 3 // falhas do mesmo destinatário → pausa só para ele
	recipientCooldown = 15 * time.Minute
	maxErrRunes       = 300
)

// failure — uma falha já classificada e pronta a registar (Msg sem conteúdo, segredos nem números completos).
type failure struct {
	Code   string // código da auditoria/outbox: timeout | not_connected | server_error | CodeRecipient | group_*…
	Reason string // wa.Reason*: só quando Code == CodeRecipient
	Type   string // tipo do erro original
	WACode int
	Msg    string
}

// newFailure classifica err. content: textos do pedido que nunca podem aparecer no registo.
func newFailure(err error, content ...string) failure {
	f := failure{Code: classify(err), Type: errType(err), Msg: sanitizeErr(err, content...)}
	var se *wa.SendError
	if errors.As(err, &se) {
		f.WACode = se.Code
		if se.Type != "" {
			f.Type = se.Type
		}
		if se.Reason != "" {
			f.Code, f.Reason = CodeRecipient, se.Reason
		}
	}
	return f
}

func (f failure) recipient() bool { return f.Code == CodeRecipient }

// detail — texto guardado em send_audit.block_reason: "código[:motivo] | tipo=… | wa_code=… | erro original".
func (f failure) detail() string {
	s := f.Code
	if f.Reason != "" {
		s += ":" + f.Reason
	}
	s += " | tipo=" + f.Type
	if f.WACode != 0 {
		s += fmt.Sprintf(" | wa_code=%d", f.WACode)
	}
	return s + " | " + f.Msg
}

// toolErr — erro devolvido ao chamador (só códigos; o erro original fica no log e na auditoria).
func (f failure) toolErr() *Err {
	switch f.Code {
	case CodeRecipient:
		e := recipientErr(f.Reason)
		if f.WACode != 0 {
			e.Extra = map[string]any{"wa_code": f.WACode}
		}
		return e
	case "not_connected":
		return E("not_connected")
	}
	return E("internal")
}

func recipientErr(rule string) *Err { return &Err{Code: CodeRecipient, Rule: rule} }

// errType: tipo Go do erro mais interno que não seja um simples embrulho de texto.
func errType(err error) string {
	for {
		in := errors.Unwrap(err)
		if in == nil {
			return fmt.Sprintf("%T", err)
		}
		err = in
	}
}

var (
	reURL   = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.\-]*://[^\s"'<>]+`)
	reToken = regexp.MustCompile(`[A-Za-z0-9+/_=\-]{32,}`) // chaves, tokens e base64
)

// sanitizeErr: texto do erro sem o conteúdo do pedido, URLs (levam tokens), chaves, nem números/JIDs completos.
func sanitizeErr(err error, content ...string) string {
	s := err.Error()
	for _, c := range content {
		if len([]rune(strings.TrimSpace(c))) >= 4 { // textos mais curtos apagariam partes do próprio erro
			s = strings.ReplaceAll(s, c, "[conteúdo]")
		}
	}
	s = reURL.ReplaceAllString(s, "[url]")
	s = logredact.Redact(s)
	s = reToken.ReplaceAllString(s, "[token]")
	s = strings.TrimSpace(spaceRe.ReplaceAllString(s, " "))
	if r := []rune(s); len(r) > maxErrRunes {
		s = string(r[:maxErrRunes]) + "…"
	}
	return s
}

// outContent: textos de uma mensagem a enviar que nunca podem chegar aos registos.
func outContent(m wa.OutMessage) []string {
	c := []string{m.Text}
	if m.Media != nil {
		c = append(c, m.Media.Caption, m.Media.FileName)
	}
	if m.Quote != nil {
		c = append(c, m.Quote.Text)
	}
	return c
}

func (s *Service) logFailure(msg, tool, to string, auditID int64, f failure) {
	s.log().Warn(msg, "tool", tool, "to", logredact.Redact(to), "code", f.Code, "reason", f.Reason, "audit_id", auditID,
		"err_type", f.Type, "wa_code", f.WACode, "err", f.Msg)
}

// finishFailed fecha a auditoria com o erro original; o outbox fica só com o código (usado nas repetições).
// Sem o cancelamento do pedido: se o cliente desistiu, a falha tem de ficar registada na mesma.
func (s *Service) finishFailed(ctx context.Context, auditID, outboxID int64, f failure, start time.Time) {
	ctx = context.WithoutCancel(ctx)
	s.finish(ctx, auditID, outboxID, "failed", f.Code, nil, start)
	if _, err := s.DB.ExecContext(ctx, `UPDATE send_audit SET block_reason=? WHERE id=?`, f.detail(), auditID); err != nil {
		s.log().Error("send_audit", "err", err)
	}
}

// ---------- contagem (protegida por s.mu) ----------

type strike struct {
	n   int
	exp time.Time
}

// noteFailure conta uma falha. Gerais: 3 seguidas ativam o kill switch. De destinatário: repetir o mesmo só o
// põe em pausa; 3 destinatários DIFERENTES sem nenhum envio com êxito pelo meio já é um problema geral.
func (s *Service) noteFailure(ctx context.Context, f failure, to string) {
	ctx = context.WithoutCancel(ctx)
	if !f.recipient() {
		s.consecFails++
		if s.consecFails >= maxFailures {
			s.engage(ctx, "read_only", "3 falhas de envio seguidas", "auto:send_failures")
		}
		return
	}
	s.strikeRecipient(to)
	if s.failedTo == nil {
		s.failedTo = map[string]bool{}
	}
	s.failedTo[to] = true
	if len(s.failedTo) >= maxFailures {
		s.failedTo = nil // depois de desativado, volta a exigir 3 destinatários
		s.engage(ctx, "read_only", "3 destinatários diferentes com falha de envio seguidos", "auto:send_failures")
	}
}

// noteSent: uma mensagem foi aceite; a sessão funciona e este destinatário também.
func (s *Service) noteSent(to string) {
	s.consecFails, s.failedTo = 0, nil
	delete(s.strikes, to)
}

func (s *Service) strikeRecipient(to string) {
	now := s.now()
	for k, v := range s.strikes { // o mapa só guarda os últimos 15 min
		if !now.Before(v.exp) {
			delete(s.strikes, k)
		}
	}
	if s.strikes == nil {
		s.strikes = map[string]strike{}
	}
	s.strikes[to] = strike{n: s.strikes[to].n + 1, exp: now.Add(recipientCooldown)}
}

// cooldown recusa o destinatário que já falhou 3 vezes, até passarem 15 min da última falha.
func (s *Service) cooldown(to string) *Err {
	k, ok := s.strikes[to]
	left := k.exp.Sub(s.now())
	if !ok || k.n < recipientStrikes || left <= 0 {
		return nil
	}
	e := recipientErr("recipient_cooldown")
	e.RetryAfter = max(1, int(left.Seconds()))
	return e
}
