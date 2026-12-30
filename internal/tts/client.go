// Package tts — cliente do serviço local de texto para fala (repositório tts-gpu, POST /v1/tts).
//
// Só gera áudio: não envia nada. O texto, o áudio e a chave nunca entram em erros nem em logs; os erros trazem
// apenas um código do contrato, uma regra fixa e o status HTTP.
package tts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultTimeout = 5 * time.Minute // um pedido frio leva ~30 s; 4096 caracteres, perto de 3 min; mais a fila
	maxAudioBytes  = 16 << 20        // limite do serviço e das notas de voz
	maxTokenBytes  = 4096
	busyRetryS     = 30
)

// Client: URL e TokenFile vazios (ou inválidos) = não configurado.
type Client struct {
	URL       string // endpoint completo, ex. http://100.84.224.122:8096/v1/tts
	TokenFile string // lido em cada pedido: a troca da chave não exige reinício
	Timeout   time.Duration
}

type Audio struct {
	Data        []byte   // Ogg/Opus
	GenerationS *float64 // X-Generation-Seconds (fila + carga + geração + conversão); nil se ausente
	Cold        *bool    // X-Model-Was-Cold; nil se ausente
}

// Err — código do contrato mais detalhes fixos; nunca conteúdo.
type Err struct {
	Code       string // tts_not_configured | tts_unavailable | tts_error | tts_text_too_long | invalid_argument
	Rule       string
	Status     int // HTTP; 0 = sem resposta
	RetryAfter int
}

func (e *Err) Error() string { return e.Code + ": " + e.Rule }

// Sem proxy do ambiente (o texto não pode sair por terceiros) e sem seguir redirecionamentos (levariam a chave).
var httpClient = &http.Client{
	Transport: &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
		MaxIdleConns:        2,
		IdleConnTimeout:     30 * time.Second,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Check diz se o serviço está configurado, sem o contactar. Aceita c == nil.
func (c *Client) Check() *Err {
	_, err := c.token()
	return err
}

func (c *Client) token() (string, *Err) {
	fail := func(rule string) (string, *Err) { return "", &Err{Code: "tts_not_configured", Rule: rule} }
	if c == nil || c.URL == "" {
		return fail("url_missing")
	}
	if u, err := url.Parse(c.URL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fail("url_invalid")
	}
	if c.TokenFile == "" {
		return fail("token_file_missing")
	}
	f, err := os.Open(c.TokenFile)
	if err != nil {
		return fail("token_file_unreadable")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxTokenBytes+1))
	if err != nil {
		return fail("token_file_unreadable")
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" || len(b) > maxTokenBytes || strings.ContainsFunc(tok, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return fail("token_invalid")
	}
	return tok, nil
}

// Speak gera o áudio Ogg/Opus de um texto. Um único pedido, sem novas tentativas.
func (c *Client) Speak(ctx context.Context, text string) (*Audio, *Err) {
	tok, e := c.token()
	if e != nil {
		return nil, e
	}
	body, err := json.Marshal(map[string]string{"texto": text, "formato": "ogg"})
	if err != nil {
		return nil, &Err{Code: "tts_error", Rule: "request"}
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL, bytes.NewReader(body))
	if err != nil {
		return nil, &Err{Code: "tts_not_configured", Rule: "url_invalid"}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, transportErr(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, statusErr(resp)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAudioBytes+1))
	if err != nil {
		return nil, transportErr(err)
	}
	if len(data) > maxAudioBytes {
		return nil, &Err{Code: "tts_text_too_long", Rule: "audio_too_large", Status: resp.StatusCode}
	}
	if !bytes.HasPrefix(data, []byte("OggS")) {
		return nil, &Err{Code: "tts_error", Rule: "invalid_audio", Status: resp.StatusCode}
	}
	a := &Audio{Data: data}
	if v, err := strconv.ParseFloat(resp.Header.Get("X-Generation-Seconds"), 64); err == nil && v >= 0 && !math.IsInf(v, 0) {
		a.GenerationS = &v
	}
	if v, err := strconv.ParseBool(resp.Header.Get("X-Model-Was-Cold")); err == nil {
		a.Cold = &v
	}
	return a, nil
}

// transportErr: o erro original traz o URL e detalhes de rede; fica só a categoria.
func transportErr(err error) *Err {
	var ne net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return &Err{Code: "tts_unavailable", Rule: "cancelled"}
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()):
		return &Err{Code: "tts_unavailable", Rule: "timeout"}
	}
	return &Err{Code: "tts_unavailable", Rule: "connection"}
}

// statusErr: o corpo da resposta é ignorado de propósito.
func statusErr(resp *http.Response) *Err {
	e := &Err{Code: "tts_error", Rule: "http_status", Status: resp.StatusCode}
	switch resp.StatusCode {
	case http.StatusBadRequest: // ex.: só emojis, nada para falar
		e.Code, e.Rule = "invalid_argument", "tts_text_rejected"
	case http.StatusUnauthorized, http.StatusForbidden:
		e.Rule = "auth"
	case http.StatusRequestEntityTooLarge:
		e.Code, e.Rule = "tts_text_too_long", "text_or_audio_limit"
	case http.StatusServiceUnavailable:
		e.Code, e.Rule, e.RetryAfter = "tts_unavailable", "busy", busyRetryS
	case http.StatusBadGateway, http.StatusGatewayTimeout:
		e.Code = "tts_unavailable"
	}
	return e
}
