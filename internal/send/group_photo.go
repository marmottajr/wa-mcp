package send

// Group photo (group_set_photo): image processing in pure Go — standard library + golang.org/x/image/draw
// (already a direct dependency, used in convert.go). No ffmpeg, no temporary files.
//
// Steps (in order; any failure → invalid_argument with details.rule):
//
//	base64 size (BEFORE decoding) → base64 → byte size → declared mime ∈ {jpeg,png} →
//	magic bytes match the mime → animated PNG (acTL) rejected → DecodeConfig: dimensions (before
//	full decoding: protection against decompression bombs) → decoding → centred square
//	crop → downscale to ≤ 640×640 (never upscales) on a white background (transparency) → JPEG q85,
//	lowering the quality (and, as a last resort, the side) until it fits in 150 KB. Re-encoding removes EXIF/GPS/ICC and any other metadata.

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

// Group photo limits (see docs/DECISIONS.md).
const (
	GroupPhotoSide       = 640        // side of the final JPEG (WhatsApp uses 640×640 for profile/group photos)
	GroupPhotoMinSide    = 64         // smallest side accepted on input (below this the photo becomes illegible)
	GroupPhotoMaxSide    = 8000       // largest side accepted on input
	GroupPhotoMaxPixels  = 40_000_000 // 40 MP: limits decoding memory (~160 MB RGBA in the worst case)
	GroupPhotoMaxJPEG    = 150 << 10  // 150 KB: maximum size of the JPEG sent to WhatsApp
	GroupPhotoDefaultMax = 2 << 20    // limit on input bytes if GroupConfig.MaxImageBytes is not set
)

// JPEG qualities tried in order until the result fits in GroupPhotoMaxJPEG.
var groupPhotoQualities = []int{85, 78, 70, 62, 54, 46, 38, 30}

// GroupImageInfo — technical metadata of the processed image (never the bytes).
type GroupImageInfo struct {
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Bytes  int    `json:"bytes" jsonschema:"size of the final JPEG sent to WhatsApp"`
	SHA256 string `json:"sha256" jsonschema:"sha256 of the final JPEG"`
}

// groupPhoto — processing result: the final JPEG and the sha256 of the input (idempotency).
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

// sniffImage identifies the real format from the magic bytes (does not trust the declared mime).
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

// pngAnimated: APNG has an acTL chunk before the first IDAT.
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

// processGroupPhoto validates and converts the image (base64) into a square JPEG ≤ 640×640 and ≤ 150 KB.
// maxBytes limits the decoded bytes (the base64 is checked before decoding).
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
	// 1. size BEFORE decoding (base64 takes 4/3 of the bytes; margin for padding/line breaks)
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
	// 2. the real content must be the declared mime
	got := sniffImage(raw)
	switch {
	case got == "":
		return nil, imgErr("image_decode_failed", nil)
	case got != "image/jpeg" && got != "image/png":
		// GIF (possibly animated), WebP, BMP: not supported
		return nil, imgErr("image_mime_unsupported", map[string]any{"detected": got, "allowed": []string{"image/jpeg", "image/png"}})
	case got != mime:
		return nil, imgErr("image_mime_mismatch", map[string]any{"declared": mime, "detected": got})
	}
	if got == "image/png" && pngAnimated(raw) {
		return nil, imgErr("image_mime_unsupported", map[string]any{"detected": "image/apng", "reason": "animated"})
	}
	// 3. dimensions from the header, before allocating the image
	var cfg image.Config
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
	// 4. full decoding (dimensions already bounded)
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

// squareJPEG: centred square crop → ≤ 640×640 (no upscaling) on white → JPEG ≤ 150 KB.
// If even the minimum quality does not fit (very noisy images), shrinks the side by 20% and tries again.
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
	// white background + Over compositing: PNG transparency becomes white (JPEG has no alpha channel)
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
