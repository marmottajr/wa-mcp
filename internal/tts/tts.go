// Package tts — cliente do serviço local de texto para fala (repositório tts-gpu, POST /v1/tts).
//
// O texto, o áudio e a chave nunca vão para logs nem para mensagens de erro: os erros só trazem códigos fixos e o status.
package tts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	MaxChars       = 4096     // limite do serviço
	maxAudioBytes  = 16 << 20 // limite do serviço e das notas de voz
	defaultTimeout = 5 * time.Minute
)

// Códigos de erro (textos em internal/contract).
const (
	CodeNotConfigured = "tts_not_configured"
	CodeUnavailable   = "tts_unavailable"
	CodeError         = "tts_error"
	CodeTextTooLong   = "tts_text_too_long"
	CodeInvalidText   = "invalid_argument"
)

// Error — só metadados.
type Error struct {
	Code       string
	Rule       string
	Status     int // status HTTP do serviço; 0 = sem resposta
	RetryAfter int
}

func (e *Error) Error() string { return e.Code }

// Client chama o serviço. A chave é lida do ficheiro em cada pedido (rodar a chave não exige reinício).
type Client struct {
	URL       string // URL completa do endpoint
	TokenFile string
	Timeout   time.Duration // 0 = 5 min
}

type Audio struct {
	Data        []byte
	MIME        string
	GenerationS *float64 // nil = o serviço não informou
	Cold        *bool
}

func (c *Client) token() string {
	if c == nil || c.TokenFile == "" {
		return ""
	}
	u, err := url.Parse(c.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	b, err := os.ReadFile(c.TokenFile)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// Configured: URL válida e ficheiro da chave legível e não vazio.
func (c *Client) Configured() bool { return c.token() != "" }

// Sem proxy (o texto só vai ao endereço configurado) e sem seguir redirecionamentos (levariam o texto a outro destino).
var httpClient = &http.Client{
	Transport:     &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 2, IdleConnTimeout: 90 * time.Second},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Synthesize gera um ogg/opus. Nunca devolve áudio parcial.
func (c *Client) Synthesize(ctx context.Context, text string) (*Audio, *Error) {
	tok := c.token()
	if tok == "" {
		return nil, &Error{Code: CodeNotConfigured}
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	body, err := json.Marshal(map[string]string{"texto": text, "formato": "ogg"})
	if err != nil {
		return nil, &Error{Code: CodeError}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL, bytes.NewReader(body))
	if err != nil {
		return nil, &Error{Code: CodeNotConfigured}
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, netErr(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, statusErr(resp.StatusCode) // sem o corpo
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAudioBytes+1))
	if err != nil {
		return nil, netErr(err)
	}
	mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if len(data) == 0 || len(data) > maxAudioBytes || (mt != "audio/ogg" && mt != "application/ogg") {
		return nil, &Error{Code: CodeError, Rule: "invalid_audio", Status: resp.StatusCode}
	}
	a := &Audio{Data: data, MIME: mt}
	if v, err := strconv.ParseFloat(resp.Header.Get("X-Generation-Seconds"), 64); err == nil && v >= 0 && v < 1e6 {
		a.GenerationS = &v
	}
	if v, err := strconv.ParseBool(resp.Header.Get("X-Model-Was-Cold")); err == nil {
		a.Cold = &v
	}
	return a, nil
}

func netErr(err error) *Error {
	e := &Error{Code: CodeUnavailable, Rule: "network"}
	if errors.Is(err, context.DeadlineExceeded) {
		e.Rule = "timeout"
	}
	return e
}

func statusErr(status int) *Error {
	switch status {
	case http.StatusBadRequest: // texto sem letras nem números
		return &Error{Code: CodeInvalidText, Rule: "tts_rejected_text", Status: status}
	case http.StatusRequestEntityTooLarge:
		return &Error{Code: CodeTextTooLong, Status: status}
	case http.StatusServiceUnavailable:
		return &Error{Code: CodeUnavailable, Rule: "queue_full", Status: status, RetryAfter: 60}
	case http.StatusUnauthorized, http.StatusForbidden:
		return &Error{Code: CodeError, Rule: "tts_auth", Status: status}
	}
	return &Error{Code: CodeError, Status: status}
}
