package send

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/jpeg"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/image/draw"
	"golang.org/x/image/webp"

	"github.com/marmottajr/whatsapp-mcp/internal/media"
)

// Conversões de média para envio (§1.9). ffmpeg/ffprobe correm num diretório temporário próprio,
// com timeout, só com protocolo "file" e nomes de ficheiro gerados (nunca os do utilizador).

type Prepared struct {
	Data     []byte
	Mime     string
	FileName string
	Width    int
	Height   int
	Seconds  int
	Thumb    []byte
	Waveform []byte
	Animated bool
}

type Converter struct {
	FFmpeg          string // "ffmpeg"
	FFprobe         string // "ffprobe"
	TmpDir          string // "" = os.TempDir()
	Timeout         time.Duration
	MaxVoiceSeconds int
}

func (c *Converter) bin(n string) string {
	if n == "ffmpeg" && c.FFmpeg != "" {
		return c.FFmpeg
	}
	if n == "ffprobe" && c.FFprobe != "" {
		return c.FFprobe
	}
	return n
}

func (c *Converter) run(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	to := c.Timeout
	if to == 0 {
		to = 60 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, to)
	defer cancel()
	cmd := exec.CommandContext(cctx, c.bin(name), args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin"}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	return out.Bytes(), err
}

var fileNameRe = regexp.MustCompile(`[^A-Za-z0-9._ -]+`)

// SanitizeFileName (§4.7): [A-Za-z0-9._ -], sem caminhos nem "..", ≤ 120.
func SanitizeFileName(n string) string {
	n = filepath.Base(strings.ReplaceAll(n, "\\", "/"))
	n = fileNameRe.ReplaceAllString(n, "_")
	for strings.Contains(n, "..") {
		n = strings.ReplaceAll(n, "..", ".")
	}
	n = strings.Trim(n, ". ")
	if len(n) > 120 {
		n = n[len(n)-120:]
	}
	if n == "" || n == "_" {
		n = "ficheiro"
	}
	return n
}

type probe struct {
	Streams []struct {
		CodecType  string `json:"codec_type"`
		CodecName  string `json:"codec_name"`
		Width      int    `json:"width"`
		Height     int    `json:"height"`
		Channels   int    `json:"channels"`
		SampleRate string `json:"sample_rate"`
	} `json:"streams"`
	Format struct {
		FormatName string `json:"format_name"`
		Duration   string `json:"duration"`
	} `json:"format"`
}

func (c *Converter) probe(ctx context.Context, dir, file string) (*probe, error) {
	out, err := c.run(ctx, dir, "ffprobe", "-v", "error", "-protocol_whitelist", "file", "-print_format", "json", "-show_streams", "-show_format", file)
	if err != nil {
		return nil, err
	}
	var p probe
	if err := json.Unmarshal(out, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

func (p *probe) seconds() int {
	f, _ := strconv.ParseFloat(p.Format.Duration, 64)
	return int(math.Round(f))
}

func (c *Converter) tmp() (string, func(), error) {
	d, err := os.MkdirTemp(c.TmpDir, "wa-send-")
	if err != nil {
		return "", nil, err
	}
	return d, func() { os.RemoveAll(d) }, nil
}

// Prepare valida e converte conforme o tipo. Erros: invalid_argument | media_too_large | internal.
func (c *Converter) Prepare(ctx context.Context, kind string, data []byte, declared, fileName string, strip bool) (*Prepared, *Err) {
	if len(data) == 0 {
		return nil, E("invalid_argument")
	}
	mt := media.Sniff(data, declared)
	switch kind {
	case "image":
		return c.image(data, mt, strip)
	case "sticker":
		if mt != "image/webp" {
			return nil, E("invalid_argument")
		}
		cfg, err := webp.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return nil, E("invalid_argument")
		}
		if len(data) > 1<<20 {
			return nil, E("media_too_large")
		}
		return &Prepared{Data: data, Mime: "image/webp", Width: cfg.Width, Height: cfg.Height, Animated: bytes.Contains(data[:min(len(data), 4096)], []byte("ANIM"))}, nil
	case "document":
		fn := SanitizeFileName(fileName)
		if fileName == "" {
			fn = "documento." + media.Ext(mt, "document")
		}
		return &Prepared{Data: data, Mime: mt, FileName: fn}, nil
	case "video":
		return c.video(ctx, data, mt, strip)
	case "audio":
		if !strings.HasPrefix(mt, "audio/") && mt != "video/mp4" && mt != "application/ogg" {
			return nil, E("invalid_argument")
		}
		if mt == "video/mp4" {
			mt = "audio/mp4"
		}
		p := &Prepared{Data: data, Mime: mt}
		if d, done, err := c.tmp(); err == nil {
			defer done()
			if os.WriteFile(filepath.Join(d, "in.bin"), data, 0o600) == nil {
				if pr, err := c.probe(ctx, d, "in.bin"); err == nil {
					p.Seconds = pr.seconds()
				}
			}
		}
		return p, nil
	case "ptt":
		return c.voice(ctx, data)
	}
	return nil, E("invalid_argument")
}

func (c *Converter) image(data []byte, mt string, strip bool) (*Prepared, *Err) {
	var img image.Image
	var err error
	switch mt {
	case "image/jpeg", "image/png":
		img, _, err = image.Decode(bytes.NewReader(data))
	case "image/webp":
		img, err = webp.Decode(bytes.NewReader(data))
	default:
		return nil, E("invalid_argument")
	}
	if err != nil {
		return nil, E("invalid_argument")
	}
	b := img.Bounds()
	p := &Prepared{Data: data, Mime: mt, Width: b.Dx(), Height: b.Dy()}
	// strip_metadata (padrão): reencodar remove EXIF/GPS. WebP vira JPEG (melhor suporte nos clientes).
	if strip || mt == "image/webp" {
		var buf bytes.Buffer
		if mt == "image/png" {
			err = png.Encode(&buf, img)
		} else {
			err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90})
			p.Mime = "image/jpeg"
		}
		if err != nil {
			return nil, E("internal")
		}
		p.Data = buf.Bytes()
	}
	p.Thumb = thumb(img, 320)
	return p, nil
}

func thumb(img image.Image, max int) []byte {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w == 0 || h == 0 {
		return nil
	}
	if w > max || h > max {
		if w >= h {
			h, w = h*max/w, max
		} else {
			w, h = w*max/h, max
		}
	}
	if w < 1 {
		w = 1
	}
	if h < 1 {
		h = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.ApproxBiLinear.Scale(dst, dst.Bounds(), img, b, draw.Src, nil)
	var buf bytes.Buffer
	if jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 60}) != nil {
		return nil
	}
	return buf.Bytes()
}

func (c *Converter) video(ctx context.Context, data []byte, mt string, strip bool) (*Prepared, *Err) {
	if !strings.HasPrefix(mt, "video/") {
		return nil, E("invalid_argument")
	}
	d, done, err := c.tmp()
	if err != nil {
		return nil, E("internal")
	}
	defer done()
	if os.WriteFile(filepath.Join(d, "in.bin"), data, 0o600) != nil {
		return nil, E("internal")
	}
	pr, err := c.probe(ctx, d, "in.bin")
	if err != nil {
		return nil, E("invalid_argument")
	}
	vcodec, acodec := "", ""
	for _, s := range pr.Streams {
		if s.CodecType == "video" && vcodec == "" {
			vcodec = s.CodecName
		}
		if s.CodecType == "audio" && acodec == "" {
			acodec = s.CodecName
		}
	}
	if vcodec == "" {
		return nil, E("invalid_argument")
	}
	compatible := strings.Contains(pr.Format.FormatName, "mp4") && vcodec == "h264" && (acodec == "" || acodec == "aac")
	args := []string{"-hide_banner", "-nostdin", "-y", "-protocol_whitelist", "file", "-i", "in.bin", "-map_metadata", "-1", "-movflags", "+faststart"}
	switch {
	case compatible && !strip:
		// já está no formato certo
	case compatible:
		args = append(args, "-c", "copy", "out.mp4")
	default:
		args = append(args, "-c:v", "libx264", "-preset", "veryfast", "-crf", "26", "-pix_fmt", "yuv420p", "-vf", "scale=trunc(iw/2)*2:trunc(ih/2)*2", "-c:a", "aac", "-b:a", "128k", "out.mp4")
	}
	out := data
	file := "in.bin"
	if !(compatible && !strip) {
		if _, err := c.run(ctx, d, "ffmpeg", args...); err != nil {
			return nil, E("invalid_argument")
		}
		if out, err = os.ReadFile(filepath.Join(d, "out.mp4")); err != nil {
			return nil, E("internal")
		}
		file = "out.mp4"
		if pr2, err := c.probe(ctx, d, file); err == nil {
			pr = pr2
		}
	}
	p := &Prepared{Data: out, Mime: "video/mp4", Seconds: pr.seconds()}
	for _, s := range pr.Streams {
		if s.CodecType == "video" {
			p.Width, p.Height = s.Width, s.Height
			break
		}
	}
	for _, ss := range []string{"1", "0"} {
		if _, err := c.run(ctx, d, "ffmpeg", "-hide_banner", "-nostdin", "-y", "-protocol_whitelist", "file", "-ss", ss, "-i", file, "-frames:v", "1", "-vf", "scale='min(320,iw)':-2", "thumb.jpg"); err == nil {
			if b, err := os.ReadFile(filepath.Join(d, "thumb.jpg")); err == nil && len(b) > 0 {
				p.Thumb = b
				break
			}
		}
	}
	return p, nil
}

// voice → ogg/opus mono 48 kHz 32 kbps (formato da nota de voz) + forma de onda de 64 amostras.
func (c *Converter) voice(ctx context.Context, data []byte) (*Prepared, *Err) {
	d, done, err := c.tmp()
	if err != nil {
		return nil, E("internal")
	}
	defer done()
	if os.WriteFile(filepath.Join(d, "in.bin"), data, 0o600) != nil {
		return nil, E("internal")
	}
	if _, err := c.run(ctx, d, "ffmpeg", "-hide_banner", "-nostdin", "-y", "-protocol_whitelist", "file", "-i", "in.bin", "-vn", "-map_metadata", "-1",
		"-ac", "1", "-ar", "48000", "-c:a", "libopus", "-b:a", "32k", "-application", "voip", "-vbr", "on", "-f", "ogg", "out.ogg"); err != nil {
		return nil, E("invalid_argument")
	}
	pr, err := c.probe(ctx, d, "out.ogg")
	if err != nil || len(pr.Streams) == 0 {
		return nil, E("invalid_argument")
	}
	s := pr.Streams[0]
	secs := pr.seconds()
	maxS := c.MaxVoiceSeconds
	if maxS == 0 {
		maxS = 900
	}
	if s.CodecName != "opus" || s.Channels != 1 || s.SampleRate != "48000" || secs < 1 {
		return nil, E("invalid_argument")
	}
	if secs > maxS {
		return nil, E("media_too_large")
	}
	out, err := os.ReadFile(filepath.Join(d, "out.ogg"))
	if err != nil {
		return nil, E("internal")
	}
	if len(out) > 16<<20 {
		return nil, E("media_too_large")
	}
	pcm, err := c.run(ctx, d, "ffmpeg", "-hide_banner", "-nostdin", "-protocol_whitelist", "file,pipe", "-i", "out.ogg", "-ac", "1", "-ar", "8000", "-f", "s16le", "pipe:1")
	if err != nil {
		return nil, E("internal")
	}
	return &Prepared{Data: out, Mime: "audio/ogg; codecs=opus", Seconds: secs, Waveform: Waveform(pcm, 64)}, nil
}

// Waveform: PCM s16le → n janelas, RMS normalizado 0–100.
func Waveform(pcm []byte, n int) []byte {
	samples := len(pcm) / 2
	out := make([]byte, n)
	if samples == 0 {
		return out
	}
	rms := make([]float64, n)
	maxV := 0.0
	for i := 0; i < n; i++ {
		a, b := i*samples/n, (i+1)*samples/n
		if b <= a {
			b = a + 1
		}
		sum := 0.0
		for j := a; j < b && j < samples; j++ {
			v := float64(int16(binary.LittleEndian.Uint16(pcm[2*j:])))
			sum += v * v
		}
		rms[i] = math.Sqrt(sum / float64(b-a))
		if rms[i] > maxV {
			maxV = rms[i]
		}
	}
	for i := range rms {
		if maxV > 0 {
			out[i] = byte(math.Round(rms[i] / maxV * 100))
		}
	}
	return out
}
