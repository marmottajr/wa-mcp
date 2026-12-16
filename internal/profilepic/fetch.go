// Package profilepic: foto de perfil de contactos/grupos (ferramenta MCP get_profile_picture).
//
// Fluxo: Service.Get → cache em memória (TTL, limite de entradas/bytes) → pedido único por chave
// (singleflight) → limite por hora de chamadas ao WhatsApp → wa.ProfilePictureClient (URL do CDN) →
// Fetcher (download com guardas SSRF) → imagem validada pelo conteúdo. A URL do CDN nunca sai daqui.
package profilepic

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// MaxImageBytes: teto absoluto do download (acima → ErrTooLarge, sem ler o resto).
	MaxImageBytes = 5 << 20
	// FetchTimeout: teto total do download (inclui redirecionamentos).
	FetchTimeout = 15 * time.Second
	// MaxRedirects: número máximo de redirecionamentos (cada um revalidado).
	MaxRedirects = 3
)

// allowedSuffixes: o host tem de terminar exatamente num destes (com o ponto inicial).
var allowedSuffixes = []string{".whatsapp.net", ".fbcdn.net", ".whatsapp.com"}

var (
	ErrURLRejected  = errors.New("profilepic: url recusada")
	ErrDialRejected = errors.New("profilepic: endereço de destino recusado")
	ErrTooLarge     = errors.New("profilepic: imagem acima do limite")
	ErrBadImage     = errors.New("profilepic: conteúdo não é jpeg/png/webp")
	ErrHTTPStatus   = errors.New("profilepic: resposta http inesperada")
)

// ValidateURL: só https, sem userinfo, porta ausente ou 443, host por nome (nunca IP literal) com
// sufixo permitido (comparação exata por sufixo com ponto, sem distinguir maiúsculas).
func ValidateURL(u *url.URL) error {
	if u == nil || !strings.EqualFold(u.Scheme, "https") || u.Opaque != "" || u.User != nil {
		return ErrURLRejected
	}
	if p := u.Port(); p != "" && p != "443" {
		return ErrURLRejected
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || strings.HasSuffix(host, ".") || strings.ContainsAny(host, "%@\\ ") {
		return ErrURLRejected
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return ErrURLRejected
	}
	for _, s := range allowedSuffixes {
		if strings.HasSuffix(host, s) && len(host) > len(s) {
			return nil
		}
	}
	return ErrURLRejected
}

// extraBlocked: blocos não públicos que netip não classifica (CGNAT, benchmarking, reservados, "this network").
var extraBlocked = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001:db8::/32"),
}

// PublicIP: falso para loopback, privado, link-local, unspecified, multicast e blocos reservados.
func PublicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	for _, p := range extraBlocked {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// dialControl corre DEPOIS da resolução DNS, sobre o IP a que o socket se vai ligar de facto
// (protege contra DNS rebinding: a validação é do endereço efetivo, não do nome).
func dialControl(_, address string, _ syscall.RawConn) error {
	host, port, err := net.SplitHostPort(address)
	if err != nil || port != "443" {
		return ErrDialRejected
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !PublicIP(ip) {
		return ErrDialRejected
	}
	return nil
}

// NewTransport: transporte endurecido (sem proxy do ambiente, IP validado no dial, TLS ≥ 1.2).
func NewTransport() *http.Transport {
	d := &net.Dialer{Timeout: 10 * time.Second, Control: dialControl}
	return &http.Transport{
		Proxy:                  nil,
		DialContext:            d.DialContext,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:      true,
		TLSHandshakeTimeout:    10 * time.Second,
		ResponseHeaderTimeout:  10 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
		MaxIdleConns:           4,
		IdleConnTimeout:        30 * time.Second,
	}
}

// Fetcher descarrega a imagem do CDN do WhatsApp. Transport é injetável (testes: RoundTripper falso).
type Fetcher struct {
	Transport http.RoundTripper // nil → NewTransport()
	MaxBytes  int64             // 0 → MaxImageBytes
	Timeout   time.Duration     // 0 → FetchTimeout
	once      sync.Once
	client    *http.Client
}

// NewFetcher: fetcher de produção.
func NewFetcher() *Fetcher { return &Fetcher{Transport: NewTransport()} }

func (f *Fetcher) httpClient() *http.Client {
	f.once.Do(f.initClient)
	return f.client
}

func (f *Fetcher) initClient() {
	rt := f.Transport
	if rt == nil {
		rt = NewTransport()
	}
	to := f.Timeout
	if to <= 0 {
		to = FetchTimeout
	}
	f.client = &http.Client{
		Transport: rt,
		Timeout:   to,
		Jar:       nil, // sem cookies
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > MaxRedirects {
				return fmt.Errorf("%w: redirecionamentos a mais", ErrURLRejected)
			}
			if err := ValidateURL(req.URL); err != nil {
				return err
			}
			req.Header.Del("Authorization")
			req.Header.Del("Cookie")
			return nil
		},
	}
}

// allowedMIME: validado pelo conteúdo (magic bytes), nunca pelo cabeçalho Content-Type.
var allowedMIME = map[string]bool{"image/jpeg": true, "image/png": true, "image/webp": true}

// Fetch descarrega rawURL com todas as guardas e devolve os bytes e o MIME detetado.
// Os erros nunca incluem a URL (só a classe).
func (f *Fetcher) Fetch(ctx context.Context, rawURL string) ([]byte, string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, "", ErrURLRejected
	}
	if err := ValidateURL(u); err != nil {
		return nil, "", err
	}
	max := f.MaxBytes
	if max <= 0 {
		max = MaxImageBytes
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, "", ErrURLRejected
	}
	req.Header.Set("Accept", "image/jpeg, image/png, image/webp")
	req.Header.Set("User-Agent", "wa-mcp")
	resp, err := f.httpClient().Do(req)
	if err != nil {
		for _, e := range []error{ErrURLRejected, ErrDialRejected} {
			if errors.Is(err, e) {
				return nil, "", e
			}
		}
		return nil, "", errors.New("profilepic: falha no download") // sem a URL (url.Error a incluiria)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", ErrHTTPStatus
	}
	if resp.ContentLength > max {
		return nil, "", ErrTooLarge
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, "", errors.New("profilepic: falha na leitura")
	}
	if int64(len(b)) > max {
		return nil, "", ErrTooLarge
	}
	mt := http.DetectContentType(b)
	if i := strings.IndexByte(mt, ';'); i >= 0 {
		mt = mt[:i]
	}
	if !allowedMIME[mt] {
		return nil, "", ErrBadImage
	}
	return b, mt, nil
}
