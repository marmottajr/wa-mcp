// Package profilepic: profile picture of contacts/groups (MCP tool get_profile_picture).
//
// Flow: Service.Get → in-memory cache (TTL, entries/bytes limit) → single request per key
// (singleflight) → hourly limit of WhatsApp calls → wa.ProfilePictureClient (CDN URL) →
// Fetcher (download with SSRF guards) → image validated by content. The CDN URL never leaves here.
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
	// MaxImageBytes: absolute download cap (above → ErrTooLarge, without reading the rest).
	MaxImageBytes = 5 << 20
	// FetchTimeout: total download cap (includes redirects).
	FetchTimeout = 15 * time.Second
	// MaxRedirects: maximum number of redirects (each one revalidated).
	MaxRedirects = 3
)

// allowedSuffixes: the host must end exactly in one of these (with the leading dot).
var allowedSuffixes = []string{".whatsapp.net", ".fbcdn.net", ".whatsapp.com"}

var (
	ErrURLRejected  = errors.New("profilepic: url rejected")
	ErrDialRejected = errors.New("profilepic: destination address rejected")
	ErrTooLarge     = errors.New("profilepic: image above the limit")
	ErrBadImage     = errors.New("profilepic: content is not jpeg/png/webp")
	ErrHTTPStatus   = errors.New("profilepic: unexpected http response")
)

// ValidateURL: https only, no userinfo, port absent or 443, host by name (never a literal IP) with an
// allowed suffix (exact suffix comparison with dot, case-insensitive).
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

// extraBlocked: non-public blocks that netip does not classify (CGNAT, benchmarking, reserved, "this network").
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

// PublicIP: false for loopback, private, link-local, unspecified, multicast and reserved blocks.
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

// dialControl runs AFTER DNS resolution, on the IP the socket will actually connect to
// (protects against DNS rebinding: validation is of the effective address, not the name).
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

// NewTransport: hardened transport (no proxy from the environment, IP validated at dial, TLS ≥ 1.2).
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

// Fetcher downloads the image from the WhatsApp CDN. Transport is injectable (tests: fake RoundTripper).
type Fetcher struct {
	Transport http.RoundTripper // nil → NewTransport()
	MaxBytes  int64             // 0 → MaxImageBytes
	Timeout   time.Duration     // 0 → FetchTimeout
	once      sync.Once
	client    *http.Client
}

// NewFetcher: production fetcher.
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
		Jar:       nil, // no cookies
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > MaxRedirects {
				return fmt.Errorf("%w: too many redirects", ErrURLRejected)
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

// allowedMIME: validated by content (magic bytes), never by the Content-Type header.
var allowedMIME = map[string]bool{"image/jpeg": true, "image/png": true, "image/webp": true}

// Fetch downloads rawURL with all the guards and returns the bytes and the detected MIME.
// Errors never include the URL (only the class).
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
		return nil, "", errors.New("profilepic: download failed") // without the URL (url.Error would include it)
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
		return nil, "", errors.New("profilepic: read failed")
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
