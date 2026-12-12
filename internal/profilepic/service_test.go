package profilepic

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"wa-mcp/internal/wa"
)

const (
	jidPN    = "5511999990000@s.whatsapp.net"
	jidLID   = "111111111111111@lid"
	jidGroup = "grupoA@g.us"
)

type picCall struct {
	jid     string
	preview bool
}

// fakeClient: respostas por JID; block (opcional) segura as chamadas para testar o singleflight.
type fakeClient struct {
	mu        sync.Mutex
	calls     []picCall
	offline   bool
	errs      map[string]error
	nilInfo   map[string]bool
	block     chan struct{}
	started   chan struct{}
	urlFor    func(jid string, preview bool) string
	callCount atomic.Int32
}

func (f *fakeClient) IsConnected() bool { return !f.offline }
func (f *fakeClient) GetProfilePicture(ctx context.Context, jid string, preview bool) (*wa.ProfilePictureInfo, error) {
	f.callCount.Add(1)
	f.mu.Lock()
	f.calls = append(f.calls, picCall{jid, preview})
	f.mu.Unlock()
	if f.started != nil {
		f.started <- struct{}{}
	}
	if f.block != nil {
		<-f.block
	}
	if err := f.errs[jid]; err != nil {
		return nil, err
	}
	if f.nilInfo[jid] {
		return nil, nil
	}
	u := okURL
	if f.urlFor != nil {
		u = f.urlFor(jid, preview)
	}
	typ := "image"
	if preview {
		typ = "preview"
	}
	return &wa.ProfilePictureInfo{URL: u, ID: "1700000000", Type: typ, DirectPath: "/v/t61/x"}, nil
}

type fakeFetch struct {
	data  []byte
	mime  string
	err   error
	calls atomic.Int32
}

func (f *fakeFetch) Fetch(ctx context.Context, u string) ([]byte, string, error) {
	f.calls.Add(1)
	if f.err != nil {
		return nil, "", f.err
	}
	return f.data, f.mime, nil
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }
func newClock() *clock               { return &clock{t: time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)} }
func code(e *Err) string {
	if e == nil {
		return ""
	}
	return e.Code
}
func newSvc(c *fakeClient, f Downloader, ck *clock) *Service {
	return &Service{Client: c, Fetcher: f, Now: ck.Now, Log: slog.New(slog.DiscardHandler)}
}

func TestServiceOKAndCache(t *testing.T) {
	ck := newClock()
	fc, ff := &fakeClient{}, &fakeFetch{data: testJPEG(t), mime: "image/jpeg"}
	s := newSvc(fc, ff, ck)
	ctx := context.Background()

	r, e := s.Get(ctx, jidPN, false)
	if e != nil || !r.HasPicture || r.Cached || r.MIME != "image/jpeg" || r.PictureID != "1700000000" || len(r.SHA256) != 64 || !bytes.Equal(r.Data, ff.data) {
		t.Fatalf("%+v %v", r, e)
	}
	// hit: sem nova chamada
	r, e = s.Get(ctx, jidPN, false)
	if e != nil || !r.Cached || fc.callCount.Load() != 1 || ff.calls.Load() != 1 {
		t.Fatalf("cache hit: %+v %v calls=%d", r, e, fc.callCount.Load())
	}
	// chave separada por preview (e o parâmetro chega ao cliente)
	r, e = s.Get(ctx, jidPN, true)
	if e != nil || r.Cached || fc.callCount.Load() != 2 || fc.calls[1] != (picCall{jidPN, true}) || fc.calls[0] != (picCall{jidPN, false}) {
		t.Fatalf("preview: %+v %v %v", r, e, fc.calls)
	}
	// TTL
	ck.Add(DefaultTTL - time.Second)
	if r, _ = s.Get(ctx, jidPN, false); !r.Cached {
		t.Fatal("expirou cedo")
	}
	ck.Add(2 * time.Second)
	if r, _ = s.Get(ctx, jidPN, false); r.Cached || fc.callCount.Load() != 3 {
		t.Fatalf("não expirou: calls=%d", fc.callCount.Load())
	}
	// grupo e LID passam tal como estão
	if _, e = s.Get(ctx, jidGroup, false); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Get(ctx, jidLID, true); e != nil {
		t.Fatal(e)
	}
	if last := fc.calls[len(fc.calls)-1]; last != (picCall{jidLID, true}) {
		t.Fatalf("%v", last)
	}
}

func TestServiceNoPicture(t *testing.T) {
	ck := newClock()
	fc := &fakeClient{
		errs: map[string]error{
			jidPN:  errors.Join(wa.ErrProfilePicNotSet),
			jidLID: wa.ErrProfilePicUnauthorized,
		},
		nilInfo: map[string]bool{jidGroup: true},
	}
	ff := &fakeFetch{data: testJPEG(t), mime: "image/jpeg"}
	s := newSvc(fc, ff, ck)
	ctx := context.Background()
	for jid, reason := range map[string]string{jidPN: ReasonNotSet, jidLID: ReasonUnauthorized, jidGroup: ReasonNotSet} {
		r, e := s.Get(ctx, jid, false)
		if e != nil || r.HasPicture || r.Reason != reason || r.Data != nil || r.Cached {
			t.Fatalf("%s: %+v %v", jid, r, e)
		}
		// cacheado (TTL negativo)
		r, e = s.Get(ctx, jid, false)
		if e != nil || r.Reason != reason || !r.Cached {
			t.Fatalf("%s não cacheado: %+v", jid, r)
		}
	}
	if fc.callCount.Load() != 3 || ff.calls.Load() != 0 {
		t.Fatalf("calls=%d fetch=%d", fc.callCount.Load(), ff.calls.Load())
	}
	ck.Add(DefaultNegTTL + time.Second)
	if r, _ := s.Get(ctx, jidPN, false); r.Cached {
		t.Fatal("negativo não expirou")
	}
	// URL vazia também conta como sem foto
	fc2 := &fakeClient{urlFor: func(string, bool) string { return "" }}
	s2 := newSvc(fc2, ff, ck)
	if r, e := s2.Get(ctx, jidPN, false); e != nil || r.Reason != ReasonNotSet {
		t.Fatalf("url vazia: %+v %v", r, e)
	}
}

func TestServiceErrors(t *testing.T) {
	ck := newClock()
	ctx := context.Background()
	// offline: não chama nem conta no limite
	fc := &fakeClient{offline: true}
	s := newSvc(fc, &fakeFetch{}, ck)
	if _, e := s.Get(ctx, jidPN, false); code(e) != "not_connected" || fc.callCount.Load() != 0 {
		t.Fatalf("offline: %v", e)
	}
	// desligou-se durante a chamada
	fc = &fakeClient{errs: map[string]error{jidPN: wa.ErrProfilePicNotConnected}}
	s = newSvc(fc, &fakeFetch{}, ck)
	if _, e := s.Get(ctx, jidPN, false); code(e) != "not_connected" {
		t.Fatalf("%v", e)
	}
	// erro genérico do WhatsApp: internal, não cacheado
	fc = &fakeClient{errs: map[string]error{jidPN: errors.New("iq 500 com detalhes 5511999990000")}}
	s = newSvc(fc, &fakeFetch{}, ck)
	if _, e := s.Get(ctx, jidPN, false); code(e) != "internal" {
		t.Fatalf("%v", e)
	}
	if _, e := s.Get(ctx, jidPN, false); code(e) != "internal" || fc.callCount.Load() != 2 {
		t.Fatalf("erro transitório cacheado: calls=%d", fc.callCount.Load())
	}
	// download recusado (SSRF/MIME): media_unavailable, não cacheado
	fc = &fakeClient{}
	s = newSvc(fc, &fakeFetch{err: ErrBadImage}, ck)
	if _, e := s.Get(ctx, jidPN, false); code(e) != "media_unavailable" {
		t.Fatalf("%v", e)
	}
	// > 5 MiB: media_too_large, cacheado
	ff := &fakeFetch{err: ErrTooLarge}
	s = newSvc(&fakeClient{}, ff, ck)
	if _, e := s.Get(ctx, jidPN, false); code(e) != "media_too_large" || e.Rule != "download_max" {
		t.Fatalf("%+v", e)
	}
	if _, e := s.Get(ctx, jidPN, false); code(e) != "media_too_large" || ff.calls.Load() != 1 {
		t.Fatalf("too_large não cacheado")
	}
	// acima do limite inline: media_too_large com tamanhos
	ff = &fakeFetch{data: make([]byte, 2048), mime: "image/jpeg"}
	s = newSvc(&fakeClient{}, ff, ck)
	s.InlineMax = 1024
	if _, e := s.Get(ctx, jidPN, false); code(e) != "media_too_large" || e.Rule != "inline_max" || e.SizeBytes != 2048 || e.MaxBytes != 1024 {
		t.Fatalf("%+v", e)
	}
	// a miniatura (outra chave) passa
	ff.data = make([]byte, 512)
	if r, e := s.Get(ctx, jidPN, true); e != nil || !r.HasPicture {
		t.Fatalf("preview: %v", e)
	}
}

func TestServiceRateLimit(t *testing.T) {
	ck := newClock()
	fc := &fakeClient{}
	s := newSvc(fc, &fakeFetch{data: testJPEG(t), mime: "image/jpeg"}, ck)
	s.PerHour = 2
	ctx := context.Background()
	if _, e := s.Get(ctx, jidPN, false); e != nil {
		t.Fatal(e)
	}
	if _, e := s.Get(ctx, jidLID, false); e != nil {
		t.Fatal(e)
	}
	// cache hits não contam
	for i := 0; i < 5; i++ {
		if r, e := s.Get(ctx, jidPN, false); e != nil || !r.Cached {
			t.Fatalf("hit %d: %v", i, e)
		}
	}
	ck.Add(10 * time.Minute)
	_, e := s.Get(ctx, jidGroup, false)
	if code(e) != "rate_limited" || e.RetryAfter != 3000 || e.Rule != "profile_picture_per_hour" || fc.callCount.Load() != 2 {
		t.Fatalf("limite: %+v calls=%d", e, fc.callCount.Load())
	}
	ck.Add(50*time.Minute + time.Second)
	if _, e := s.Get(ctx, jidGroup, false); e != nil {
		t.Fatalf("janela não deslizou: %v", e)
	}
}

func TestServiceSingleflight(t *testing.T) {
	ck := newClock()
	fc := &fakeClient{block: make(chan struct{}), started: make(chan struct{}, 10)}
	ff := &fakeFetch{data: testJPEG(t), mime: "image/jpeg"}
	s := newSvc(fc, ff, ck)
	s.PerHour = 1 // os seguidores não contam no limite
	const n = 8
	var wg sync.WaitGroup
	res := make([]Result, n)
	errs := make([]*Err, n)
	wg.Add(1)
	go func() { defer wg.Done(); res[0], errs[0] = s.Get(context.Background(), jidPN, false) }()
	<-fc.started // o líder já está no WhatsApp
	for i := 1; i < n; i++ {
		wg.Add(1)
		go func(i int) { defer wg.Done(); res[i], errs[i] = s.Get(context.Background(), jidPN, false) }(i)
	}
	// espera que os seguidores fiquem pendurados no pedido em curso
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		_, ok := s.inflight[cacheKey{jidPN, false}]
		s.mu.Unlock()
		if ok || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	close(fc.block)
	wg.Wait()
	if fc.callCount.Load() != 1 || ff.calls.Load() != 1 {
		t.Fatalf("chamadas duplicadas: wa=%d fetch=%d", fc.callCount.Load(), ff.calls.Load())
	}
	for i := 0; i < n; i++ {
		if errs[i] != nil || !res[i].HasPicture || res[i].SHA256 != res[0].SHA256 {
			t.Fatalf("%d: %+v %v", i, res[i], errs[i])
		}
	}
	if res[0].Cached {
		t.Fatal("o líder não vem do cache")
	}
	// um seguidor que desiste não bloqueia
	fc2 := &fakeClient{block: make(chan struct{}), started: make(chan struct{}, 2)}
	s2 := newSvc(fc2, ff, ck)
	go func() { _, _ = s2.Get(context.Background(), jidPN, false) }()
	<-fc2.started
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, e := s2.Get(cctx, jidPN, false); code(e) != "internal" {
		t.Fatalf("cancelado: %v", e)
	}
	close(fc2.block)
}

func TestServiceEviction(t *testing.T) {
	ck := newClock()
	fc := &fakeClient{}
	s := newSvc(fc, &fakeFetch{data: make([]byte, 100), mime: "image/jpeg"}, ck)
	s.MaxEntries = 3
	ctx := context.Background()
	jids := []string{"5511999990001@s.whatsapp.net", "5511999990002@s.whatsapp.net", "5511999990003@s.whatsapp.net", "5511999990004@s.whatsapp.net"}
	for _, j := range jids {
		ck.Add(time.Second)
		if _, e := s.Get(ctx, j, false); e != nil {
			t.Fatal(e)
		}
	}
	if s.Len() != 3 {
		t.Fatalf("entradas: %d", s.Len())
	}
	// a mais antiga saiu; as outras continuam
	if r, _ := s.Get(ctx, jids[0], false); r.Cached {
		t.Fatal("a mais antiga não foi removida")
	}
	if r, _ := s.Get(ctx, jids[3], false); !r.Cached {
		t.Fatal("a mais recente foi removida")
	}
	// limite de bytes
	s2 := newSvc(&fakeClient{}, &fakeFetch{data: make([]byte, 400), mime: "image/jpeg"}, ck)
	s2.MaxCacheBytes = 1000
	for _, j := range jids {
		if _, e := s2.Get(ctx, j, false); e != nil {
			t.Fatal(e)
		}
	}
	if s2.Len() != 2 {
		t.Fatalf("bytes: %d entradas", s2.Len())
	}
}

func TestTargetHash(t *testing.T) {
	h := TargetHash(jidPN)
	if len(h) != 8 || h == TargetHash(jidLID) {
		t.Fatal(h)
	}
	if targetKind(jidGroup) != "group" || targetKind(jidLID) != "lid" || targetKind(jidPN) != "pn" {
		t.Fatal("kind")
	}
}

// Os logs nunca levam o JID, a URL nem o texto do erro.
func TestServiceLogsRedacted(t *testing.T) {
	var buf bytes.Buffer
	ck := newClock()
	fc := &fakeClient{errs: map[string]error{jidPN: errors.New("falhou para 5511999990000 em https://pps.whatsapp.net/v/x")}}
	s := &Service{Client: fc, Fetcher: &fakeFetch{}, Now: ck.Now, Log: slog.New(slog.NewTextHandler(&buf, nil))}
	_, _ = s.Get(context.Background(), jidPN, false)
	s.Client = &fakeClient{}
	s.Fetcher = &fakeFetch{err: ErrURLRejected}
	_, _ = s.Get(context.Background(), jidLID, false)
	out := buf.String()
	if out == "" {
		t.Fatal("sem logs")
	}
	for _, bad := range []string{"5511999990000", "111111111111111", "whatsapp.net", "https://"} {
		if bytes.Contains(buf.Bytes(), []byte(bad)) {
			t.Fatalf("log contém %q: %s", bad, out)
		}
	}
}
