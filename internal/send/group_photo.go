package send

// Foto de grupo (group_set_photo): processamento da imagem em Go puro — biblioteca padrão + golang.org/x/image/draw
// (já dependência direta, usada em convert.go). Nada de ffmpeg, nada de ficheiros temporários.
//
// Passos (por ordem; qualquer falha → invalid_argument com details.rule):
//
//	tamanho do base64 (ANTES de decodificar) → base64 → tamanho dos bytes → mime declarado ∈ {jpeg,png} →
//	bytes mágicos coincidem com o mime → PNG animado (acTL) recusado → DecodeConfig: dimensões (antes de
//	decodificar por completo: proteção contra bombas de descompressão) → decodificação → recorte central
//	quadrado → redução para ≤ 640×640 (nunca amplia) sobre fundo branco (transparência) → JPEG q85,
//	descendo a qualidade (e, em último caso, o lado) até caber em 150 KB. Reencodar remove EXIF/GPS/ICC e qualquer outro metadado.

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"

	"golang.org/x/image/draw"
)

// Limites da foto de grupo (ver docs/DECISIONS.md).
const (
	GroupPhotoSide       = 640        // lado do JPEG final (o WhatsApp usa 640×640 para fotos de perfil/grupo)
	GroupPhotoMinSide    = 64         // menor lado aceite na entrada (abaixo disto a foto fica ilegível)
	GroupPhotoMaxSide    = 8000       // maior lado aceite na entrada
	GroupPhotoMaxPixels  = 40_000_000 // 40 MP: limita a memória da decodificação (~160 MB RGBA no pior caso)
	GroupPhotoMaxJPEG    = 150 << 10  // 150 KB: tamanho máximo do JPEG enviado ao WhatsApp
	GroupPhotoDefaultMax = 2 << 20    // limite dos bytes de entrada se GroupConfig.MaxImageBytes não estiver definido
)

// Qualidades JPEG tentadas por ordem até o resultado caber em GroupPhotoMaxJPEG.
var groupPhotoQualities = []int{85, 78, 70, 62, 54, 46, 38, 30}

// GroupImageInfo — metadados técnicos da imagem processada (nunca os bytes).
type GroupImageInfo struct {
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Bytes  int    `json:"bytes" jsonschema:"tamanho do JPEG final enviado ao WhatsApp"`
	SHA256 string `json:"sha256" jsonschema:"sha256 do JPEG final"`
}

// groupPhoto — resultado do processamento: o JPEG final e o sha256 da entrada (idempotência).
type groupPhoto struct {
	JPEG     []byte
	Info     GroupImageInfo
	InputSHA string
}

func imgErr(rule string, extra map[string]any) *Err { return errRule("invalid_argument", rule, extra) }

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

var (
	magicJPEG = []byte{0xFF, 0xD8, 0xFF}
	magicPNG  = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'}
)

// sniffImage identifica o formato real pelos bytes mágicos (não confia no mime declarado).
func sniffImage(b []byte) string {
	switch {
	case bytes.HasPrefix(b, magicJPEG):
		return "image/jpeg"
	case bytes.HasPrefix(b, magicPNG):
		return "image/png"
	case bytes.HasPrefix(b, []byte("GIF87a")), bytes.HasPrefix(b, []byte("GIF89a")):
		return "image/gif"
	case len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return "image/webp"
	case bytes.HasPrefix(b, []byte("BM")):
		return "image/bmp"
	}
	return ""
}

// pngAnimated: APNG tem um bloco acTL antes do primeiro IDAT.
func pngAnimated(b []byte) bool {
	i := len(magicPNG)
	for i+8 <= len(b) {
		n := int(uint32(b[i])<<24 | uint32(b[i+1])<<16 | uint32(b[i+2])<<8 | uint32(b[i+3]))
		typ := string(b[i+4 : i+8])
		switch typ {
		case "acTL":
			return true
		case "IDAT", "IEND":
			return false
		}
		if n < 0 || i+12+n > len(b) || i+12+n < i {
			return false
		}
		i += 12 + n
	}
	return false
}

// processGroupPhoto valida e converte a imagem (base64) num JPEG quadrado ≤ 640×640 e ≤ 150 KB.
// maxBytes limita os bytes decodificados (o base64 é verificado antes de decodificar).
func processGroupPhoto(b64, mime string, maxBytes int64) (*groupPhoto, *Err) {
	if maxBytes <= 0 {
		maxBytes = GroupPhotoDefaultMax
	}
	if mime != "image/jpeg" && mime != "image/png" {
		return nil, imgErr("image_mime_unsupported", map[string]any{"allowed": []string{"image/jpeg", "image/png"}})
	}
	if b64 == "" {
		return nil, imgErr("image_base64_invalid", nil)
	}
	// 1. tamanho ANTES de decodificar (o base64 ocupa 4/3 dos bytes; margem para padding/quebras de linha)
	if int64(len(b64)) > maxBytes*4/3+8 {
		return nil, imgErr("image_too_large", map[string]any{"max_bytes": maxBytes})
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(raw) == 0 {
		return nil, imgErr("image_base64_invalid", nil)
	}
	if int64(len(raw)) > maxBytes {
		return nil, imgErr("image_too_large", map[string]any{"max_bytes": maxBytes})
	}
	return processPhotoBytes(raw, mime)
}

// ProcessProfilePhoto runs a local image file (JPEG or PNG, detected from its bytes) through the same steps as a
// group photo. Used for the account's own profile photo: local CLI (internal/ownphoto) and ProfileService.
func ProcessProfilePhoto(raw []byte, maxBytes int64) ([]byte, GroupImageInfo, *Err) {
	if int64(len(raw)) > maxBytes {
		return nil, GroupImageInfo{}, imgErr("image_too_large", map[string]any{"max_bytes": maxBytes})
	}
	p, e := processPhotoBytes(raw, sniffImage(raw))
	if e != nil {
		return nil, GroupImageInfo{}, e
	}
	return p.JPEG, p.Info, nil
}

// processPhotoBytes: passos 2 a 4, já com os bytes decodificados e dentro do limite de tamanho.
func processPhotoBytes(raw []byte, mime string) (*groupPhoto, *Err) {
	// 2. o conteúdo real tem de ser o mime declarado
	got := sniffImage(raw)
	switch {
	case got == "":
		return nil, imgErr("image_decode_failed", nil)
	case got != "image/jpeg" && got != "image/png":
		// GIF (possivelmente animado), WebP, BMP: não suportados
		return nil, imgErr("image_mime_unsupported", map[string]any{"detected": got, "allowed": []string{"image/jpeg", "image/png"}})
	case got != mime:
		return nil, imgErr("image_mime_mismatch", map[string]any{"declared": mime, "detected": got})
	}
	if got == "image/png" && pngAnimated(raw) {
		return nil, imgErr("image_mime_unsupported", map[string]any{"detected": "image/apng", "reason": "animated"})
	}
	// 3. dimensões pelo cabeçalho, antes de alocar a imagem
	var cfg image.Config
	var err error
	if got == "image/jpeg" {
		cfg, err = jpeg.DecodeConfig(bytes.NewReader(raw))
	} else {
		cfg, err = png.DecodeConfig(bytes.NewReader(raw))
	}
	if err != nil {
		return nil, imgErr("image_decode_failed", nil)
	}
	dims := map[string]any{"min_side": GroupPhotoMinSide, "max_side": GroupPhotoMaxSide, "max_pixels": GroupPhotoMaxPixels,
		"width": cfg.Width, "height": cfg.Height}
	if cfg.Width < GroupPhotoMinSide || cfg.Height < GroupPhotoMinSide || cfg.Width > GroupPhotoMaxSide || cfg.Height > GroupPhotoMaxSide ||
		int64(cfg.Width)*int64(cfg.Height) > GroupPhotoMaxPixels {
		return nil, imgErr("image_dimensions", dims)
	}
	// 4. decodificação completa (dimensões já limitadas)
	var src image.Image
	if got == "image/jpeg" {
		src, err = jpeg.Decode(bytes.NewReader(raw))
	} else {
		src, err = png.Decode(bytes.NewReader(raw))
	}
	if err != nil {
		return nil, imgErr("image_decode_failed", nil)
	}
	out, info, e := squareJPEG(src)
	if e != nil {
		return nil, e
	}
	return &groupPhoto{JPEG: out, Info: info, InputSHA: sha256Hex(raw)}, nil
}

// squareJPEG: recorte central quadrado → ≤ 640×640 (sem ampliar) sobre branco → JPEG ≤ 150 KB.
// Se nem a qualidade mínima couber (imagens muito ruidosas), reduz o lado em 20% e tenta outra vez.
func squareJPEG(src image.Image) ([]byte, GroupImageInfo, *Err) {
	b := src.Bounds()
	side := min(b.Dx(), b.Dy())
	if side < 1 {
		return nil, GroupImageInfo{}, imgErr("image_dimensions", nil)
	}
	x0 := b.Min.X + (b.Dx()-side)/2
	y0 := b.Min.Y + (b.Dy()-side)/2
	crop := image.Rect(x0, y0, x0+side, y0+side)
	outSide := min(side, GroupPhotoSide)
	base := image.NewRGBA(image.Rect(0, 0, outSide, outSide))
	// fundo branco + composição Over: a transparência do PNG fica branca (JPEG não tem canal alfa)
	draw.Draw(base, base.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	if outSide == side {
		draw.Draw(base, base.Bounds(), src, crop.Min, draw.Over)
	} else {
		draw.CatmullRom.Scale(base, base.Bounds(), src, crop, draw.Over, nil)
	}
	var buf bytes.Buffer
	img := base
	for s := outSide; s >= GroupPhotoMinSide; s = s * 4 / 5 {
		if s != outSide {
			img = image.NewRGBA(image.Rect(0, 0, s, s))
			draw.CatmullRom.Scale(img, img.Bounds(), base, base.Bounds(), draw.Src, nil)
		}
		for _, q := range groupPhotoQualities {
			buf.Reset()
			if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: q}); err != nil {
				return nil, GroupImageInfo{}, E("internal")
			}
			if buf.Len() <= GroupPhotoMaxJPEG {
				out := append([]byte(nil), buf.Bytes()...)
				return out, GroupImageInfo{Width: s, Height: s, Bytes: len(out), SHA256: sha256Hex(out)}, nil
			}
		}
	}
	return nil, GroupImageInfo{}, imgErr("image_too_large", map[string]any{"max_jpeg_bytes": GroupPhotoMaxJPEG})
}
