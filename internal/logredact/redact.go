// Package logredact mascara dados pessoais nos logs do serviço: números de telefone, JIDs
// (fica só os 4 últimos dígitos), ids de mensagem do WhatsApp e texto livre/nomes
// (substituídos por "[texto len=N h=xxxxxxxx]", com N = nº de caracteres e h = prefixo do sha256).
//
// Usado por dois caminhos:
//   - Handler: embrulha o slog.Handler do processo (logs JSON da aplicação);
//   - Redact: aplicado linha a linha à saída da biblioteca whatsmeow (ver internal/wa/whatsmeow).
package logredact

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"unicode/utf8"
)

var (
	// Texto entre aspas (inclui os atributos das stanzas XML que o whatsmeow imprime: from=, notify=, id=…).
	reQuoted = regexp.MustCompile(`"[^"\n]*"|“[^”\n]*”|(^|[\s(\[{=:,])'[^'\n]*'`)
	// Conteúdo de elementos XML: <tag>texto</tag> ou <tag>texto<filho…>
	reXMLText = regexp.MustCompile(`(<[A-Za-z_][\w:.-]*(?:\s[^<>]*)?>)([^<>]+)(<)`)
	// "Got push name <nome> for <jid>" / "Push name of <jid> changed from <a> to <b>, dispatching event"
	rePushGot     = regexp.MustCompile(`(?i)(\bpush name )(.+?)( for \S+)`)
	reNameChanged = regexp.MustCompile(`(?i)(\b(?:push|business) name of \S+ changed from )(.+?)( to )(.+?)(, dispatching event)`)
	// JID: utilizador[:dispositivo]@servidor. O utilizador pode ser PN, LID ou grupo (<criador>-<ts>).
	reJID = regexp.MustCompile(`([0-9A-Za-z._+\-]+?)(:\d{1,3})?@(s\.whatsapp\.net|c\.us|g\.us|lid|broadcast|newsletter|hosted|hosted\.lid|bot|msgr)\b`)
	// Sequências longas de dígitos (telefones, ids de grupo) fora de um JID.
	reDigits = regexp.MustCompile(`\d{7,}`)
	// Telefone escrito com separadores: +55 11 95555-1234, (11) 95555-1234, 11 95555 1234.
	rePhoneSep = regexp.MustCompile(`\+?\(?\d{1,3}\)?[\s.\-]\(?\d{2,3}\)?[\s.\-]\d{3,5}[\s.\-]\d{4}\b|\+\d{1,3}[\s.\-]\d{4,5}[\s.\-]\d{4}\b`)
	// Ids de mensagem do WhatsApp: 16–32 hex com pelo menos uma letra A–F (só dígitos cai na regra acima).
	reMsgID = regexp.MustCompile(`\b[0-9A-Fa-f]{16,32}\b`)
)

// textMark devolve "[texto len=N h=xxxxxxxx]" (sha256 truncado a 8 hex, para correlacionar sem revelar).
func textMark(s string) string {
	if s == "" {
		return `""`
	}
	sum := sha256.Sum256([]byte(s))
	return fmt.Sprintf("[texto len=%d h=%s]", utf8.RuneCountInString(s), hex.EncodeToString(sum[:4]))
}

// maskDigits deixa só os 4 últimos dígitos de cada sequência de ≥ 7 dígitos.
func maskDigits(s string) string {
	return reDigits.ReplaceAllStringFunc(s, func(d string) string { return "…" + d[len(d)-4:] })
}

// Redact mascara uma linha/valor de log.
func Redact(s string) string {
	if s == "" {
		return s
	}
	// 1) Texto entre aspas.
	s = reQuoted.ReplaceAllStringFunc(s, func(q string) string {
		lead := ""
		if !strings.ContainsAny(q[:1], `"'“`) {
			lead, q = q[:1], q[1:]
		}
		inner := q[1 : len(q)-1]
		if isMark(inner) {
			return lead + q
		}
		return lead + textMark(inner)
	})
	// 2) Conteúdo de elementos XML (não mexe em filhos nem em comentários).
	s = reXMLText.ReplaceAllStringFunc(s, func(m string) string {
		g := reXMLText.FindStringSubmatch(m)
		body := g[2]
		if strings.TrimSpace(body) == "" || isMark(body) || strings.HasPrefix(strings.TrimSpace(body), "<!--") {
			return m
		}
		return g[1] + textMark(body) + g[3]
	})
	// 3) Nomes em frases conhecidas do whatsmeow (DEBUG).
	s = rePushGot.ReplaceAllStringFunc(s, func(m string) string {
		g := rePushGot.FindStringSubmatch(m)
		if isMark(g[2]) {
			return m
		}
		return g[1] + textMark(g[2]) + g[3]
	})
	s = reNameChanged.ReplaceAllStringFunc(s, func(m string) string {
		g := reNameChanged.FindStringSubmatch(m)
		a, b := g[2], g[4]
		if !isMark(a) {
			a = textMark(a)
		}
		if !isMark(b) {
			b = textMark(b)
		}
		return g[1] + a + g[3] + b + g[5]
	})
	// 4) JIDs: mascara a parte do utilizador (dígitos longos), mantém dispositivo e servidor.
	s = reJID.ReplaceAllStringFunc(s, func(m string) string {
		g := reJID.FindStringSubmatch(m)
		return maskDigits(g[1]) + g[2] + "@" + g[3]
	})
	// 5) Ids de mensagem (hex).
	s = reMsgID.ReplaceAllStringFunc(s, func(m string) string {
		if !strings.ContainsAny(m, "abcdefABCDEF") {
			return m
		}
		return "…" + m[len(m)-4:]
	})
	// 6) Telefones com separadores (datas ISO 2026-12-07 não têm o formato de 4 grupos e ficam intactas).
	s = rePhoneSep.ReplaceAllStringFunc(s, func(m string) string {
		d := onlyDigits(m)
		if len(d) < 8 {
			return m
		}
		prefix := ""
		if strings.HasPrefix(m, "+") {
			prefix = "+"
		}
		return prefix + "…" + d[len(d)-4:]
	})
	// 7) Outros números longos.
	return maskDigits(s)
}

func onlyDigits(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isMark(s string) bool {
	return strings.HasPrefix(s, "[texto len=") && strings.HasSuffix(s, "]")
}

// sensitiveKeys: atributos slog cujo valor é sempre tratado como texto livre (nomes, texto de mensagens).
var sensitiveKeys = map[string]bool{
	"text": true, "body": true, "content": true, "caption": true, "preview": true, "query": true,
	"push_name": true, "pushname": true, "chat_name": true, "sender_name": true,
	"untrusted": true, "untrusted_content": true, "transcript": true, "transcription": true,
}

// Handler embrulha um slog.Handler e mascara a mensagem e todos os atributos (strings, erros, grupos).
type Handler struct{ inner slog.Handler }

// NewHandler devolve um Handler que mascara antes de delegar em inner.
func NewHandler(inner slog.Handler) *Handler { return &Handler{inner: inner} }

func (h *Handler) Enabled(ctx context.Context, l slog.Level) bool { return h.inner.Enabled(ctx, l) }

func (h *Handler) Handle(ctx context.Context, r slog.Record) error {
	nr := slog.NewRecord(r.Time, r.Level, Redact(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		nr.AddAttrs(redactAttr(a))
		return true
	})
	return h.inner.Handle(ctx, nr)
}

func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		out[i] = redactAttr(a)
	}
	return &Handler{inner: h.inner.WithAttrs(out)}
}

func (h *Handler) WithGroup(name string) slog.Handler {
	return &Handler{inner: h.inner.WithGroup(name)}
}

func redactAttr(a slog.Attr) slog.Attr {
	v := a.Value.Resolve()
	if sensitiveKeys[strings.ToLower(a.Key)] {
		switch v.Kind() {
		case slog.KindString:
			return slog.String(a.Key, textMark(v.String()))
		case slog.KindAny:
			return slog.String(a.Key, textMark(fmt.Sprint(v.Any())))
		}
	}
	switch v.Kind() {
	case slog.KindString:
		return slog.String(a.Key, Redact(v.String()))
	case slog.KindGroup:
		g := v.Group()
		out := make([]slog.Attr, len(g))
		for i, ga := range g {
			out[i] = redactAttr(ga)
		}
		return slog.Attr{Key: a.Key, Value: slog.GroupValue(out...)}
	case slog.KindAny:
		switch x := v.Any().(type) {
		case error:
			return slog.String(a.Key, Redact(x.Error()))
		case fmt.Stringer:
			return slog.String(a.Key, Redact(x.String()))
		case []byte:
			return slog.String(a.Key, Redact(string(x)))
		}
	}
	return slog.Attr{Key: a.Key, Value: v}
}
