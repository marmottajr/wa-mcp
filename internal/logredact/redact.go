// Package logredact masks personal data in the service logs: phone numbers, JIDs
// (only the last 4 digits are kept), WhatsApp message ids and free text/names
// (replaced by "[text len=N h=xxxxxxxx]", with N = number of characters and h = sha256 prefix).
//
// Used by two paths:
//   - Handler: wraps the process's slog.Handler (the application's JSON logs);
//   - Redact: applied line by line to the output of the whatsmeow library (see internal/wa/whatsmeow).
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
	// Quoted text (includes the attributes of the XML stanzas that whatsmeow prints: from=, notify=, id=…).
	reQuoted = regexp.MustCompile(`"[^"\n]*"|“[^”\n]*”|(^|[\s(\[{=:,])'[^'\n]*'`)
	// Content of XML elements: <tag>text</tag> or <tag>text<child…>
	reXMLText = regexp.MustCompile(`(<[A-Za-z_][\w:.-]*(?:\s[^<>]*)?>)([^<>]+)(<)`)
	// "Got push name <name> for <jid>" / "Push name of <jid> changed from <a> to <b>, dispatching event"
	rePushGot     = regexp.MustCompile(`(?i)(\bpush name )(.+?)( for \S+)`)
	reNameChanged = regexp.MustCompile(`(?i)(\b(?:push|business) name of \S+ changed from )(.+?)( to )(.+?)(, dispatching event)`)
	// JID: user[:device]@server. The user may be a PN, LID or group (<creator>-<ts>).
	reJID = regexp.MustCompile(`([0-9A-Za-z._+\-]+?)(:\d{1,3})?@(s\.whatsapp\.net|c\.us|g\.us|lid|broadcast|newsletter|hosted|hosted\.lid|bot|msgr)\b`)
	// Long digit sequences (phone numbers, group ids) outside a JID.
	reDigits = regexp.MustCompile(`\d{7,}`)
	// Phone number written with separators: +55 11 95555-1234, (11) 95555-1234, 11 95555 1234.
	rePhoneSep = regexp.MustCompile(`\+?\(?\d{1,3}\)?[\s.\-]\(?\d{2,3}\)?[\s.\-]\d{3,5}[\s.\-]\d{4}\b|\+\d{1,3}[\s.\-]\d{4,5}[\s.\-]\d{4}\b`)
	// WhatsApp message ids: 16–32 hex with at least one letter A–F (digits only falls under the rule above).
	reMsgID = regexp.MustCompile(`\b[0-9A-Fa-f]{16,32}\b`)
)

// textMark returns "[text len=N h=xxxxxxxx]" (sha256 truncated to 8 hex, to correlate without revealing).
func textMark(s string) string {
	if s == "" {
		return `""`
	}
	sum := sha256.Sum256([]byte(s))
	return fmt.Sprintf("[text len=%d h=%s]", utf8.RuneCountInString(s), hex.EncodeToString(sum[:4]))
}

// maskDigits keeps only the last 4 digits of each sequence of ≥ 7 digits.
func maskDigits(s string) string {
	return reDigits.ReplaceAllStringFunc(s, func(d string) string { return "…" + d[len(d)-4:] })
}

// Redact masks a log line/value.
func Redact(s string) string {
	if s == "" {
		return s
	}
	// 1) Quoted text.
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
	// 2) Content of XML elements (does not touch children or comments).
	s = reXMLText.ReplaceAllStringFunc(s, func(m string) string {
		g := reXMLText.FindStringSubmatch(m)
		body := g[2]
		if strings.TrimSpace(body) == "" || isMark(body) || strings.HasPrefix(strings.TrimSpace(body), "<!--") {
			return m
		}
		return g[1] + textMark(body) + g[3]
	})
	// 3) Names in known whatsmeow phrases (DEBUG).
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
	// 4) JIDs: masks the user part (long digits), keeps device and server.
	s = reJID.ReplaceAllStringFunc(s, func(m string) string {
		g := reJID.FindStringSubmatch(m)
		return maskDigits(g[1]) + g[2] + "@" + g[3]
	})
	// 5) Message ids (hex).
	s = reMsgID.ReplaceAllStringFunc(s, func(m string) string {
		if !strings.ContainsAny(m, "abcdefABCDEF") {
			return m
		}
		return "…" + m[len(m)-4:]
	})
	// 6) Phone numbers with separators (ISO dates like 2026-12-07 do not have the 4-group format and stay intact).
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
	// 7) Other long numbers.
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
	return strings.HasPrefix(s, "[text len=") && strings.HasSuffix(s, "]")
}

// sensitiveKeys: slog attributes whose value is always treated as free text (names, message text).
var sensitiveKeys = map[string]bool{
	"text": true, "body": true, "content": true, "caption": true, "preview": true, "query": true,
	"push_name": true, "pushname": true, "chat_name": true, "sender_name": true,
	"untrusted": true, "untrusted_content": true, "transcript": true, "transcription": true,
}

// Handler wraps a slog.Handler and masks the message and all attributes (strings, errors, groups).
type Handler struct{ inner slog.Handler }

// NewHandler returns a Handler that masks before delegating to inner.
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
