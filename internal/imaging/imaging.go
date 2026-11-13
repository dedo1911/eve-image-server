// Package imaging resizes and re-encodes images to the size and format
// clients ask for.
package imaging

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"

	"github.com/gen2brain/webp"
	"golang.org/x/image/draw"
	xwebp "golang.org/x/image/webp"

	"github.com/dedo1911/eve-image-server/internal/pack"
)

// Options tune the encoders. Zero values get defaults.
type Options struct {
	// WebPQuality is the lossy quality used for photographic sources
	// (JPEG originals such as renders and portraits). PNG originals are
	// always encoded lossless.
	WebPQuality int
	// WebPMethod is libwebp's speed/size trade-off, 0 (fast) to 6.
	WebPMethod int
	// JPEGQuality is used when encoding JPEG.
	JPEGQuality int
}

const (
	DefaultWebPQuality = 85
	DefaultWebPMethod  = 4
	DefaultJPEGQuality = 90
)

func (o *Options) defaults() {
	if o.WebPQuality <= 0 || o.WebPQuality > 100 {
		o.WebPQuality = DefaultWebPQuality
	}
	if o.WebPMethod < 0 || o.WebPMethod > 6 {
		o.WebPMethod = DefaultWebPMethod
	}
	if o.JPEGQuality <= 0 || o.JPEGQuality > 100 {
		o.JPEGQuality = DefaultJPEGQuality
	}
}

// WebPSystemLibrary reports whether the WebP encoder runs on the system
// libwebp instead of the transpiled one built into the binary. Output then
// depends on the libwebp version installed: builds that must be
// reproducible use the nodynamic build tag.
func WebPSystemLibrary() bool { return webp.Dynamic() == nil }

// Convert decodes src, stored as srcFmt, scales it so its width becomes
// size (0 keeps the original size) and encodes it as dst.
//
// Upscaling uses nearest neighbor, which is what images.evetech.net does:
// its upscaled icons are pixel-identical to ours and compress very well.
// Downscaling uses Catmull-Rom.
func Convert(src []byte, srcFmt pack.Format, size int, dst pack.Format, o Options) ([]byte, error) {
	o.defaults()
	img, err := decode(src, srcFmt)
	if err != nil {
		return nil, err
	}
	if size < 0 {
		return nil, errors.New("imaging: bad size")
	}
	img = scale(img, size)

	var out bytes.Buffer
	out.Grow(len(src))
	switch dst {
	case pack.FormatPNG:
		err = pngEncoder.Encode(&out, img)
	case pack.FormatJPEG:
		err = jpeg.Encode(&out, flatten(img), &jpeg.Options{Quality: o.JPEGQuality})
	case pack.FormatWEBP:
		wo := webp.Options{Method: o.WebPMethod}
		if srcFmt == pack.FormatPNG {
			wo.Lossless = true
		} else {
			wo.Quality = o.WebPQuality
		}
		err = webp.Encode(&out, toNRGBA(img), wo)
	default:
		return nil, errors.New("imaging: cannot encode " + dst.String())
	}
	if err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

var pngEncoder = png.Encoder{CompressionLevel: png.DefaultCompression}

func decode(src []byte, f pack.Format) (image.Image, error) {
	switch f {
	case pack.FormatPNG:
		return png.Decode(bytes.NewReader(src))
	case pack.FormatJPEG:
		return jpeg.Decode(bytes.NewReader(src))
	case pack.FormatWEBP:
		// x/image/webp decodes lossless files exactly; gen2brain/webp
		// would go through YUV.
		return xwebp.Decode(bytes.NewReader(src))
	}
	return nil, errors.New("imaging: cannot decode " + f.String())
}

func scale(img image.Image, size int) image.Image {
	b := img.Bounds()
	if size == 0 || size == b.Dx() || b.Dx() == 0 {
		return img
	}
	w, h := size, size
	if b.Dx() != b.Dy() {
		h = max(1, b.Dy()*size/b.Dx())
	}
	r := image.Rect(0, 0, w, h)
	if size > b.Dx() {
		// Into NRGBA directly: nearest neighbor copies pixels, so no
		// premultiplied rounding touches semi-transparent ones.
		dst := image.NewNRGBA(r)
		draw.NearestNeighbor.Scale(dst, r, img, b, draw.Src, nil)
		return dst
	}
	dst := image.NewRGBA(r)
	draw.CatmullRom.Scale(dst, r, img, b, draw.Src, nil)
	return dst
}

// toNRGBA converts to non-premultiplied RGBA, the layout libwebp wants.
func toNRGBA(img image.Image) image.Image {
	switch m := img.(type) {
	case *image.NRGBA, *image.YCbCr:
		return m
	case *image.RGBA:
		if opaque(m) {
			return m
		}
		dst := image.NewNRGBA(m.Bounds())
		for i := 0; i < len(m.Pix); i += 4 {
			r, g, b, a := m.Pix[i], m.Pix[i+1], m.Pix[i+2], m.Pix[i+3]
			if a != 0 && a != 0xff {
				r = uint8(min(255, (uint32(r)*0xff+uint32(a)/2)/uint32(a)))
				g = uint8(min(255, (uint32(g)*0xff+uint32(a)/2)/uint32(a)))
				b = uint8(min(255, (uint32(b)*0xff+uint32(a)/2)/uint32(a)))
			}
			dst.Pix[i], dst.Pix[i+1], dst.Pix[i+2], dst.Pix[i+3] = r, g, b, a
		}
		return dst
	}
	dst := image.NewNRGBA(img.Bounds())
	draw.Draw(dst, dst.Bounds(), img, img.Bounds().Min, draw.Src)
	return dst
}

func opaque(m *image.RGBA) bool {
	for i := 3; i < len(m.Pix); i += 4 {
		if m.Pix[i] != 0xff {
			return false
		}
	}
	return true
}

// flatten composites transparent images over black, since JPEG has no
// alpha channel. EVE draws its icons on dark backgrounds.
func flatten(img image.Image) image.Image {
	if o, ok := img.(interface{ Opaque() bool }); ok && o.Opaque() {
		return img
	}
	b := img.Bounds()
	dst := image.NewRGBA(b)
	draw.Draw(dst, b, image.NewUniform(color.Black), image.Point{}, draw.Src)
	draw.Draw(dst, b, img, b.Min, draw.Over)
	return dst
}

// Inspect decodes only the header of an image and returns its format and
// dimensions.
func Inspect(data []byte) (pack.Format, int, int, error) {
	cfg, name, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return pack.FormatUnknown, 0, 0, err
	}
	switch name {
	case "png":
		return pack.FormatPNG, cfg.Width, cfg.Height, nil
	case "jpeg":
		return pack.FormatJPEG, cfg.Width, cfg.Height, nil
	case "webp":
		return pack.FormatWEBP, cfg.Width, cfg.Height, nil
	}
	return pack.FormatUnknown, 0, 0, errors.New("imaging: unexpected format " + name)
}

// FormatOf maps a Content-Type to a pack.Format.
func FormatOf(contentType string) pack.Format {
	switch contentType {
	case "image/png":
		return pack.FormatPNG
	case "image/jpeg":
		return pack.FormatJPEG
	case "image/webp":
		return pack.FormatWEBP
	}
	return pack.FormatUnknown
}
