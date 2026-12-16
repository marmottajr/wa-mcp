package profilepic

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// Todos os testes usam RoundTrippers falsos: nenhum abre a rede nem fala com o WhatsApp.

func testPNG(t testing.TB, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.NRGBA{uint8(x), uint8(y), 99, 255})
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func testJPEG(t testing.TB) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, image.NewGray(image.Rect(0, 0, 8, 8)), nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

var testWebP = append([]byte("RIFF\x24\x00\x00\x00WEBPVP8 "), make([]byte, 32)...)

type fakeResp struct {
	status   int
	body     []byte
	location string
	ctype    string
	noLength bool
}

// fakeRT responde por URL e regista os pedidos.
type fakeRT struct {
	mu    sync.Mutex
	resp  map[string]fakeResp
	reqs  []*http.Request
	calls int
}

func (f *fakeRT) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.calls++
	f.reqs = append(f.reqs, r)
	fr, ok := f.resp[r.URL.String()]
	f.mu.Unlock()
	if !ok {
		return nil, errors.New("url inesperada no teste")
	}
	if fr.status == 0 {
		fr.status = 200
	}
	h := http.Header{}
	if fr.location != "" {
		h.Set("Location", fr.location)
	}
	if fr.ctype != "" {
		h.Set("Content-Type", fr.ctype)
	}
	cl := int64(len(fr.body))
	if fr.noLength {
		cl = -1
	}
	return &http.Response{StatusCode: fr.status, Header: h, Body: io.NopCloser(bytes.NewReader(fr.body)), ContentLength: cl, Request: r}, nil
}

const okURL = "https://pps.whatsapp.net/v/t61/foto.jpg?oh=x&oe=y"

func TestValidateURL(t *testing.T) {
	good := []string{
		okURL,
		"https://mmg.whatsapp.net/a",
		"https://scontent.xx.fbcdn.net/a.jpg",
		"https://static.whatsapp.com/a",
		"HTTPS://PPS.WhatsApp.NET/a", // host sem distinguir maiúsculas
		"https://pps.whatsapp.net:443/a",
	}
	for _, s := range good {
		u, _ := url.Parse(s)
		if err := ValidateURL(u); err != nil {
			t.Errorf("%s recusada: %v", s, err)
		}
	}
	bad := []string{
		"http://pps.whatsapp.net/a",          // sem TLS
		"ftp://pps.whatsapp.net/a",           // esquema
		"https://example.com/a",              // fora da allowlist
		"https://evilwhatsapp.net/a",         // sufixo enganoso (sem ponto)
		"https://whatsapp.net.evil.com/a",    // sufixo enganoso
		"https://whatsapp.net/a",             // só o domínio-base (não é um CDN)
		"https://pps.whatsapp.net.evil/a",    //
		"https://user:pw@pps.whatsapp.net/a", // userinfo
		"https://user@pps.whatsapp.net/a",    //
		"https://pps.whatsapp.net:8443/a",    // porta
		"https://pps.whatsapp.net:80/a",      //
		"https://127.0.0.1/a",                // IP literal
		"https://[::1]/a",                    //
		"https://10.0.0.1/a",                 //
		"https://pps.whatsapp.net./a",        // ponto final
		"https:pps.whatsapp.net",             // opaca
		"//pps.whatsapp.net/a",               // sem esquema
	}
	for _, s := range bad {
		u, err := url.Parse(s)
		if err != nil {
			continue
		}
		if ValidateURL(u) == nil {
			t.Errorf("%s aceite", s)
		}
	}
	if ValidateURL(nil) == nil {
		t.Error("nil aceite")
	}
}

func TestPublicIPAndDialControl(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "::1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "fe80::1", "0.0.0.0", "::",
		"224.0.0.1", "ff02::1", "100.64.0.1", "fc00::1", "::ffff:127.0.0.1", "::ffff:192.168.0.1", "240.0.0.1"} {
		if PublicIP(netip.MustParseAddr(s)) {
			t.Errorf("%s considerado público", s)
		}
		addr := s + ":443"
		if strings.Contains(s, ":") {
			addr = "[" + s + "]:443"
		}
		if dialControl("tcp", addr, nil) == nil {
			t.Errorf("dial para %s permitido", s)
		}
	}
	for _, s := range []string{"157.240.0.1", "2a03:2880::1"} {
		if !PublicIP(netip.MustParseAddr(s)) {
			t.Errorf("%s considerado não público", s)
		}
	}
	if dialControl("tcp", "157.240.0.1:443", nil) != nil {
		t.Error("IP público na 443 recusado")
	}
	if dialControl("tcp", "157.240.0.1:80", nil) == nil {
		t.Error("porta 80 permitida")
	}
	if dialControl("tcp", "lixo", nil) == nil {
		t.Error("endereço inválido permitido")
	}
	// o transporte real recusa ANTES de ligar (o Control corre sobre o IP efetivo, depois do DNS)
	_, err := NewTransport().DialContext(context.Background(), "tcp", "127.0.0.1:443")
	if !errors.Is(err, ErrDialRejected) {
		t.Fatalf("dial loopback: %v", err)
	}
}

func TestFetchOK(t *testing.T) {
	p, j := testPNG(t, 4, 4), testJPEG(t)
	rt := &fakeRT{resp: map[string]fakeResp{
		okURL:                             {body: j, ctype: "text/html"}, // o cabeçalho é ignorado: vale o conteúdo
		"https://pps.whatsapp.net/p.png":  {body: p, noLength: true},
		"https://pps.whatsapp.net/w.webp": {body: testWebP},
	}}
	f := &Fetcher{Transport: rt}
	for u, want := range map[string]string{okURL: "image/jpeg", "https://pps.whatsapp.net/p.png": "image/png", "https://pps.whatsapp.net/w.webp": "image/webp"} {
		b, mt, err := f.Fetch(context.Background(), u)
		if err != nil || mt != want || len(b) == 0 {
			t.Fatalf("%s: %q %v", u, mt, err)
		}
	}
	for _, r := range rt.reqs {
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" || r.Method != http.MethodGet {
			t.Fatalf("pedido com credenciais/método errado: %v %v", r.Method, r.Header)
		}
	}
}

func TestFetchGuards(t *testing.T) {
	big := make([]byte, MaxImageBytes+1)
	copy(big, testJPEG(t))
	exact := make([]byte, MaxImageBytes)
	copy(exact, testJPEG(t))
	rt := &fakeRT{resp: map[string]fakeResp{
		"https://pps.whatsapp.net/html":  {body: []byte("<!DOCTYPE html><html><body>x</body></html>"), ctype: "image/jpeg"},
		"https://pps.whatsapp.net/gif":   {body: []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;"), ctype: "image/jpeg"},
		"https://pps.whatsapp.net/svg":   {body: []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`)},
		"https://pps.whatsapp.net/big":   {body: big},
		"https://pps.whatsapp.net/big2":  {body: big, noLength: true},
		"https://pps.whatsapp.net/exact": {body: exact, noLength: true},
		"https://pps.whatsapp.net/404":   {status: 404, body: testJPEG(t)},
		// redirecionamentos
		"https://pps.whatsapp.net/r-evil":  {status: 302, location: "https://evil.example.com/x.jpg"},
		"https://pps.whatsapp.net/r-http":  {status: 302, location: "http://pps.whatsapp.net/x.jpg"},
		"https://pps.whatsapp.net/r-ip":    {status: 302, location: "https://169.254.169.254/latest"},
		"https://pps.whatsapp.net/r-trick": {status: 301, location: "https://whatsapp.net.evil.com/x.jpg"},
		"https://pps.whatsapp.net/r-ok":    {status: 302, location: "https://mmg.whatsapp.net/final"},
		"https://mmg.whatsapp.net/final":   {body: testJPEG(t)},
		"https://pps.whatsapp.net/r1":      {status: 302, location: "https://pps.whatsapp.net/r2"},
		"https://pps.whatsapp.net/r2":      {status: 302, location: "https://pps.whatsapp.net/r3"},
		"https://pps.whatsapp.net/r3":      {status: 302, location: "https://pps.whatsapp.net/r4"},
		"https://pps.whatsapp.net/r4":      {status: 302, location: "https://pps.whatsapp.net/final"},
		"https://pps.whatsapp.net/final":   {body: testJPEG(t)},
	}}
	f := &Fetcher{Transport: rt}
	ctx := context.Background()
	cases := map[string]error{
		"https://pps.whatsapp.net/html":    ErrBadImage,
		"https://pps.whatsapp.net/gif":     ErrBadImage,
		"https://pps.whatsapp.net/svg":     ErrBadImage,
		"https://pps.whatsapp.net/big":     ErrTooLarge,
		"https://pps.whatsapp.net/big2":    ErrTooLarge,
		"https://pps.whatsapp.net/404":     ErrHTTPStatus,
		"https://pps.whatsapp.net/r-evil":  ErrURLRejected,
		"https://pps.whatsapp.net/r-http":  ErrURLRejected,
		"https://pps.whatsapp.net/r-ip":    ErrURLRejected,
		"https://pps.whatsapp.net/r-trick": ErrURLRejected,
		"https://pps.whatsapp.net/r1":      ErrURLRejected, // 4 redirecionamentos > 3
	}
	for u, want := range cases {
		_, _, err := f.Fetch(ctx, u)
		if !errors.Is(err, want) {
			t.Errorf("%s: esperado %v, veio %v", u, want, err)
		}
		if err != nil && strings.Contains(err.Error(), "whatsapp.net") {
			t.Errorf("%s: erro expõe a URL: %v", u, err)
		}
	}
	if b, _, err := f.Fetch(ctx, "https://pps.whatsapp.net/r-ok"); err != nil || len(b) == 0 {
		t.Fatalf("redirecionamento dentro da allowlist: %v", err)
	}
	if b, _, err := f.Fetch(ctx, "https://pps.whatsapp.net/r2"); err != nil || len(b) == 0 { // 3 redirecionamentos: ok
		t.Fatalf("3 redirecionamentos: %v", err)
	}
	if b, _, err := f.Fetch(ctx, "https://pps.whatsapp.net/exact"); err != nil || len(b) != MaxImageBytes {
		t.Fatalf("exatamente 5 MiB: %d %v", len(b), err)
	}
	// destinos fora da allowlist nunca chegam ao transporte
	for _, r := range rt.reqs {
		if h := r.URL.Hostname(); !strings.HasSuffix(h, ".whatsapp.net") {
			t.Fatalf("pedido feito a %s", h)
		}
	}
	before := rt.calls
	for _, u := range []string{"http://pps.whatsapp.net/a", "https://evilwhatsapp.net/a", "https://whatsapp.net.evil.com/a", "https://u:p@pps.whatsapp.net/a",
		"https://127.0.0.1/a", "https://[::1]/a", "https://pps.whatsapp.net:8443/a", "::lixo"} {
		if _, _, err := f.Fetch(ctx, u); !errors.Is(err, ErrURLRejected) {
			t.Errorf("%s: %v", u, err)
		}
	}
	if rt.calls != before {
		t.Fatal("URL recusada chegou ao transporte")
	}
}

// Limite ajustável (o teto por defeito é MaxImageBytes).
func TestFetchCustomMax(t *testing.T) {
	body := testPNG(t, 16, 16)
	rt := &fakeRT{resp: map[string]fakeResp{okURL: {body: body, noLength: true}}}
	f := &Fetcher{Transport: rt, MaxBytes: int64(len(body) - 1)}
	if _, _, err := f.Fetch(context.Background(), okURL); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("limite: %v (len=%s)", err, strconv.Itoa(len(body)))
	}
}
