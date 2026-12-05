package send

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os/exec"
	"strings"
	"testing"
)

func TestAddrAllowed(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "10.1.2.3", "192.168.1.1", "172.16.0.5", "169.254.169.254", "100.64.0.1", "0.0.0.0", "::1", "fe80::1", "fd00::1", "::ffff:127.0.0.1", "224.0.0.1"} {
		if AddrAllowed(netip.MustParseAddr(s)) {
			t.Errorf("%s devia ser bloqueado", s)
		}
	}
	for _, s := range []string{"8.8.8.8", "1.1.1.1", "2606:4700::1111"} {
		if !AddrAllowed(netip.MustParseAddr(s)) {
			t.Errorf("%s devia ser permitido", s)
		}
	}
}

func TestFetchSSRF(t *testing.T) {
	ctx := context.Background()
	f := &Fetcher{MaxBytes: 1 << 20}
	for _, u := range []string{"http://127.0.0.1/x", "https://127.0.0.1/x", "https://169.254.169.254/latest/meta-data", "https://[::1]/x", "ftp://example.com/x",
		"https://user:pw@example.com/x", "https://localhost/x", "file:///etc/passwd"} {
		if _, _, e := f.Get(ctx, u); e == nil || (e.Code != "invalid_argument" && e.Code != "media_unavailable") {
			t.Errorf("%s: esperado recusado, veio %v", u, e)
		}
	}
	// "localhost" resolve para loopback → o Control do dialer recusa (proteção contra DNS rebinding)
	if _, _, e := f.Get(ctx, "https://localhost/x"); e == nil || e.Code != "invalid_argument" {
		t.Errorf("localhost: %v", e)
	}
	// redirecionamento para IP privado é recusado na ligação
	priv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("segredo")) }))
	defer priv.Close()
	redir := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, priv.URL, http.StatusFound) }))
	defer redir.Close()
	f2 := &Fetcher{MaxBytes: 1 << 20, AllowHTTP: false}
	if _, _, e := f2.Get(ctx, redir.URL); e == nil {
		t.Error("redirecionamento para http/privado devia falhar")
	}
	// limite de tamanho
	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(bytes.Repeat([]byte("a"), 2<<20)) }))
	defer big.Close()
	f3 := &Fetcher{MaxBytes: 1 << 20, AllowHTTP: true, AllowPrivate: true}
	if _, _, e := f3.Get(ctx, big.URL); e == nil || e.Code != "media_too_large" {
		t.Errorf("tamanho: %v", e)
	}
	_ = net.IPv4len
}

func TestSanitizeFileName(t *testing.T) {
	for in, want := range map[string]string{"../../x": "x", "a/b/c.pdf": "c.pdf", "..\\..\\evil.exe": "evil.exe", "relatório final.pdf": "relat_rio final.pdf", "": "ficheiro", "...": "ficheiro"} {
		if got := SanitizeFileName(in); got != want {
			t.Errorf("%q → %q (esperado %q)", in, got, want)
		}
	}
}

func needFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg indisponível")
	}
}

func TestVoiceNoteConversion(t *testing.T) {
	needFFmpeg(t)
	ctx := context.Background()
	// áudio de origem: mp3 de 3 s gerado pelo ffmpeg
	src, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=3", "-f", "mp3", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	c := &Converter{}
	p, e := c.Prepare(ctx, "ptt", src, "audio/mpeg", "x.mp3", true)
	if e != nil {
		t.Fatal(e)
	}
	if p.Mime != "audio/ogg; codecs=opus" || p.Seconds < 3 || p.Seconds > 4 || len(p.Waveform) != 64 {
		t.Fatalf("nota de voz: mime=%s s=%d wf=%d", p.Mime, p.Seconds, len(p.Waveform))
	}
	cmd := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_name,channels,sample_rate", "-of", "csv=p=0", "-")
	cmd.Stdin = bytes.NewReader(p.Data)
	out, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(out)) != "opus,48000,1" {
		t.Fatalf("ffprobe: %q %v", out, err)
	}
	mx := 0
	for _, v := range p.Waveform {
		if int(v) > mx {
			mx = int(v)
		}
	}
	if mx != 100 {
		t.Fatalf("forma de onda não normalizada: max=%d", mx)
	}
	// lixo → invalid_argument
	if _, e := c.Prepare(ctx, "ptt", []byte("isto não é áudio"), "audio/mpeg", "", true); e == nil || e.Code != "invalid_argument" {
		t.Fatalf("lixo: %v", e)
	}
	// limite de duração
	c.MaxVoiceSeconds = 2
	if _, e := c.Prepare(ctx, "ptt", src, "audio/mpeg", "", true); e == nil || e.Code != "media_too_large" {
		t.Fatalf("duração: %v", e)
	}
}

func TestImageAndVideo(t *testing.T) {
	ctx := context.Background()
	img := image.NewRGBA(image.Rect(0, 0, 1200, 800))
	for x := 0; x < 1200; x++ {
		img.Set(x, x%800, color.RGBA{255, 0, 0, 255})
	}
	var buf bytes.Buffer
	jpeg.Encode(&buf, img, nil)
	c := &Converter{}
	p, e := c.Prepare(ctx, "image", buf.Bytes(), "image/jpeg", "", true)
	if e != nil || p.Width != 1200 || p.Height != 800 || len(p.Thumb) == 0 || p.Mime != "image/jpeg" {
		t.Fatalf("imagem: %+v %v", p, e)
	}
	th, _ := jpeg.DecodeConfig(bytes.NewReader(p.Thumb))
	if th.Width != 320 {
		t.Fatalf("miniatura %dx%d", th.Width, th.Height)
	}
	// PDF declarado como imagem → recusado
	if _, e := c.Prepare(ctx, "image", []byte("%PDF-1.4 ..."), "image/jpeg", "", true); e == nil {
		t.Fatal("pdf como imagem devia falhar")
	}
	needFFmpeg(t)
	src, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc=duration=2:size=320x240:rate=10", "-c:v", "mpeg4", "-f", "avi", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	v, e := c.Prepare(ctx, "video", src, "video/x-msvideo", "", true)
	if e != nil || v.Mime != "video/mp4" || v.Width != 320 || v.Seconds < 2 || len(v.Thumb) == 0 {
		t.Fatalf("vídeo: %+v %v", v, e)
	}
}
