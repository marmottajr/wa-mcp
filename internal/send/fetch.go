package send

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"syscall"
	"time"
)

// Descarga de {url} para send_media com proteção SSRF (§4.7): só https; o IP é verificado no
// momento da ligação (Control do dialer → cobre DNS rebinding) e em cada redirecionamento (máx. 3);
// bloqueia loopback, privados, link-local (169.254.169.254), CGNAT, multicast, IPv6 locais.

var ErrBlockedAddr = errors.New("endereço de destino não permitido")

var blockedPrefixes = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24",
		"192.0.2.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4", "255.255.255.255/32",
		"::/128", "::1/128", "::ffff:0:0/96", "64:ff9b::/96", "100::/64", "2001:db8::/32", "fc00::/7", "fe80::/10", "ff00::/8"} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

func AddrAllowed(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	for _, p := range blockedPrefixes {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// Fetcher — cliente HTTP seguro. AllowHTTP/AllowPrivate só para testes.
type Fetcher struct {
	MaxBytes     int64
	Timeout      time.Duration
	AllowPrivate bool
	AllowHTTP    bool
}

func (f *Fetcher) client() *http.Client {
	d := &net.Dialer{Timeout: 10 * time.Second, Control: func(network, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		ip, err := netip.ParseAddr(host)
		if err != nil {
			return ErrBlockedAddr
		}
		if !f.AllowPrivate && !AddrAllowed(ip) {
			return ErrBlockedAddr
		}
		return nil
	}}
	tr := &http.Transport{DialContext: d.DialContext, Proxy: nil, TLSHandshakeTimeout: 10 * time.Second, MaxIdleConns: 1,
		ResponseHeaderTimeout: 15 * time.Second, DisableKeepAlives: true}
	return &http.Client{Transport: tr, Timeout: f.Timeout, Jar: nil, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 {
			return errors.New("demasiados redirecionamentos")
		}
		if req.URL.Scheme != "https" && !f.AllowHTTP {
			return errors.New("redirecionamento não-https")
		}
		return nil
	}}
}

// Get descarrega até MaxBytes. Erros → códigos: invalid_argument | media_too_large | media_unavailable.
func (f *Fetcher) Get(ctx context.Context, raw string) ([]byte, string, *Err) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && !(f.AllowHTTP && u.Scheme == "http")) || u.User != nil {
		return nil, "", E("invalid_argument")
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil && !f.AllowPrivate && !AddrAllowed(ip) {
		return nil, "", E("invalid_argument")
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	req.Header.Set("User-Agent", "wa-mcp/1")
	resp, err := f.client().Do(req)
	if err != nil {
		if errors.Is(err, ErrBlockedAddr) {
			return nil, "", E("invalid_argument")
		}
		return nil, "", E("media_unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, "", E("media_unavailable")
	}
	if resp.ContentLength > f.MaxBytes {
		return nil, "", E("media_too_large")
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, f.MaxBytes+1))
	if err != nil {
		return nil, "", E("media_unavailable")
	}
	if int64(len(b)) > f.MaxBytes {
		return nil, "", E("media_too_large")
	}
	return b, resp.Header.Get("Content-Type"), nil
}

var _ = fmt.Sprintf
