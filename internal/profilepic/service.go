package profilepic

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"wa-mcp/internal/wa"
)

// Default values (DECISIONS.md no. 86).
const (
	DefaultTTL           = 5 * time.Minute
	DefaultNegTTL        = 5 * time.Minute
	DefaultMaxEntries    = 256
	DefaultMaxCacheBytes = 32 << 20
	DefaultPerHour       = 120
	DefaultInlineMax     = 512 << 10
)

// Reasons for "no picture" (has_picture=false; they are not tool errors).
const (
	ReasonNotSet       = "not_set"
	ReasonUnauthorized = "unauthorized"
)

// Result — what the tool returns (never the CDN URL).
type Result struct {
	HasPicture bool
	Reason     string // not_set | unauthorized (when HasPicture=false)
	PictureID  string
	MIME       string
	Data       []byte // shared by the cache: read-only
	SHA256     string
	Cached     bool
}

// Err — typed error with the contract code (contract.NewError).
type Err struct {
	Code       string // not_connected | rate_limited | media_too_large | media_unavailable | internal
	RetryAfter int
	Rule       string
	SizeBytes  int64
	MaxBytes   int64
}

func (e *Err) Error() string { return "profilepic: " + e.Code }

// Downloader — Fetcher interface (injectable).
type Downloader interface {
	Fetch(ctx context.Context, rawURL string) ([]byte, string, error)
}

type cacheKey struct {
	jid     string
	preview bool
}

type entry struct {
	res      Result
	err      *Err // cached negative results (media_too_large)
	exp      time.Time
	inserted uint64
	size     int64
}

type call struct {
	done chan struct{}
	res  Result
	err  *Err
}

// Service — cache + singleflight + hourly limit in front of WhatsApp. Safe for concurrent use.
type Service struct {
	Client        wa.ProfilePictureClient
	Fetcher       Downloader
	InlineMax     int64 // maximum size returned inline (above → media_too_large); 0 → 512 KiB
	PerHour       int   // WhatsApp calls (cache miss) per hour; 0 → 120
	TTL           time.Duration
	NegTTL        time.Duration // not_set / unauthorized / media_too_large
	MaxEntries    int
	MaxCacheBytes int64
	Log           *slog.Logger
	Now           func() time.Time

	mu       sync.Mutex
	cache    map[cacheKey]*entry
	inflight map[cacheKey]*call
	bytes    int64
	seq      uint64
	calls    []time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func orDur(v, def time.Duration) time.Duration {
	if v > 0 {
		return v
	}
	return def
}

func orInt[T int | int64](v, def T) T {
	if v > 0 {
		return v
	}
	return def
}

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// TargetHash: identifier for logs (never the full JID).
func TargetHash(jid string) string {
	sum := sha256.Sum256([]byte(jid))
	return hex.EncodeToString(sum[:4])
}

func targetKind(jid string) string {
	switch {
	case strings.HasSuffix(jid, "@g.us"):
		return "group"
	case strings.HasSuffix(jid, "@lid"):
		return "lid"
	}
	return "pn"
}

// allowCall: 1 h sliding window (like the media tools' hourLimiter). Call with s.mu held.
func (s *Service) allowCall(now time.Time) (bool, int) {
	keep := s.calls[:0]
	for _, t := range s.calls {
		if now.Sub(t) < time.Hour {
			keep = append(keep, t)
		}
	}
	s.calls = keep
	if len(s.calls) >= orInt(s.PerHour, DefaultPerHour) {
		ra := int((time.Hour - now.Sub(s.calls[0])).Seconds())
		if ra < 1 {
			ra = 1
		}
		return false, ra
	}
	s.calls = append(s.calls, now)
	return true, 0
}

// Get returns the picture of jid (already validated and canonical). A cache hit does not count towards the hourly limit.
func (s *Service) Get(ctx context.Context, jid string, preview bool) (Result, *Err) {
	k := cacheKey{jid: jid, preview: preview}
	s.mu.Lock()
	if s.cache == nil {
		s.cache, s.inflight = map[cacheKey]*entry{}, map[cacheKey]*call{}
	}
	now := s.now()
	if e, ok := s.cache[k]; ok {
		if now.Before(e.exp) {
			r, err := e.res, e.err
			s.mu.Unlock()
			r.Cached = true
			return r, err
		}
		s.dropLocked(k, e)
	}
	if c, ok := s.inflight[k]; ok { // identical request in progress: wait for the same result
		s.mu.Unlock()
		select {
		case <-c.done:
			r := c.res
			r.Cached = true
			return r, c.err
		case <-ctx.Done():
			return Result{}, &Err{Code: "internal", Rule: "cancelled"}
		}
	}
	if s.Client == nil || !s.Client.IsConnected() {
		s.mu.Unlock()
		return Result{}, &Err{Code: "not_connected"}
	}
	if ok, ra := s.allowCall(now); !ok {
		s.mu.Unlock()
		return Result{}, &Err{Code: "rate_limited", RetryAfter: ra, Rule: "profile_picture_per_hour"}
	}
	c := &call{done: make(chan struct{})}
	s.inflight[k] = c
	s.mu.Unlock()

	// the shared request does not die with the context of whoever started it (the internal timeouts bound it)
	res, err, cacheable := s.load(context.WithoutCancel(ctx), jid, preview)

	s.mu.Lock()
	delete(s.inflight, k)
	if cacheable {
		ttl := orDur(s.TTL, DefaultTTL)
		if !res.HasPicture || err != nil {
			ttl = orDur(s.NegTTL, DefaultNegTTL)
		}
		s.putLocked(k, res, err, s.now().Add(ttl))
	}
	c.res, c.err = res, err
	s.mu.Unlock()
	close(c.done)
	return res, err
}

// load: one WhatsApp call + download. cacheable=false for transient errors.
func (s *Service) load(ctx context.Context, jid string, preview bool) (Result, *Err, bool) {
	lg := s.log().With("target_hash", TargetHash(jid), "target_kind", targetKind(jid), "preview", preview)
	info, err := s.Client.GetProfilePicture(ctx, jid, preview)
	switch {
	case errors.Is(err, wa.ErrProfilePicNotSet):
		return Result{Reason: ReasonNotSet}, nil, true
	case errors.Is(err, wa.ErrProfilePicUnauthorized):
		return Result{Reason: ReasonUnauthorized}, nil, true
	case errors.Is(err, wa.ErrProfilePicNotConnected):
		return Result{}, &Err{Code: "not_connected"}, false
	case err != nil:
		lg.Warn("get_profile_picture: WhatsApp query failed", "class", errClass(err))
		return Result{}, &Err{Code: "internal", Rule: "whatsapp_error"}, false
	case info == nil || info.URL == "":
		return Result{Reason: ReasonNotSet}, nil, true
	}
	fctx, cancel := context.WithTimeout(ctx, FetchTimeout)
	defer cancel()
	data, mime, err := s.Fetcher.Fetch(fctx, info.URL)
	switch {
	case errors.Is(err, ErrTooLarge):
		return Result{}, &Err{Code: "media_too_large", Rule: "download_max", MaxBytes: MaxImageBytes}, true
	case err != nil:
		lg.Warn("get_profile_picture: download rejected or failed", "class", errClass(err))
		return Result{}, &Err{Code: "media_unavailable", Rule: "download_failed"}, false
	}
	if max := orInt(s.InlineMax, DefaultInlineMax); int64(len(data)) > max {
		return Result{}, &Err{Code: "media_too_large", Rule: "inline_max", SizeBytes: int64(len(data)), MaxBytes: max}, true
	}
	sum := sha256.Sum256(data)
	return Result{HasPicture: true, PictureID: info.ID, MIME: mime, Data: data, SHA256: hex.EncodeToString(sum[:])}, nil, true
}

// errClass: error class for the logs (never the message, which may contain the URL or the JID).
func errClass(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, ErrURLRejected):
		return "url_rejected"
	case errors.Is(err, ErrDialRejected):
		return "dial_rejected"
	case errors.Is(err, ErrBadImage):
		return "bad_image"
	case errors.Is(err, ErrHTTPStatus):
		return "http_status"
	}
	return "other"
}

func (s *Service) dropLocked(k cacheKey, e *entry) {
	delete(s.cache, k)
	s.bytes -= e.size
}

// putLocked inserts and evicts the oldest entries above the entries/bytes limit.
func (s *Service) putLocked(k cacheKey, res Result, err *Err, exp time.Time) {
	if old, ok := s.cache[k]; ok {
		s.dropLocked(k, old)
	}
	s.seq++
	e := &entry{res: res, err: err, exp: exp, inserted: s.seq, size: int64(len(res.Data))}
	s.cache[k] = e
	s.bytes += e.size
	maxN, maxB := orInt(s.MaxEntries, DefaultMaxEntries), orInt(s.MaxCacheBytes, DefaultMaxCacheBytes)
	now := s.now()
	for kk, ee := range s.cache { // expired ones first
		if !now.Before(ee.exp) && kk != k {
			s.dropLocked(kk, ee)
		}
	}
	for len(s.cache) > maxN || (s.bytes > maxB && len(s.cache) > 1) {
		var ok cacheKey
		var oe *entry
		for kk, ee := range s.cache {
			if kk != k && (oe == nil || ee.inserted < oe.inserted) {
				ok, oe = kk, ee
			}
		}
		if oe == nil {
			break
		}
		s.dropLocked(ok, oe)
	}
}

// Len: entries in the cache (tests/diagnostics).
func (s *Service) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.cache)
}
