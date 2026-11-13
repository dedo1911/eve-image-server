package imaging

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"

	xwebp "golang.org/x/image/webp"

	"github.com/dedo1911/eve-image-server/internal/pack"
)

// testPNG returns a 64x64 PNG whose left half is transparent and right
// half has opaque pixels of varying color.
func testPNG(t testing.TB) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 64, 64))
	for y := range 64 {
		for x := 32; x < 64; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 255, G: uint8(x * 4), B: uint8(y * 4), A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func testJPEG(t testing.TB, size int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	for y := range size {
		for x := range size {
			img.Set(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 128, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// decodeAny decodes with x/image/webp for WebP: it decodes lossless VP8L
// exactly, while gen2brain/webp always decodes through YUV.
func decodeAny(t *testing.T, b []byte) image.Image {
	t.Helper()
	if f, _, _, _ := Inspect(b); f == pack.FormatWEBP {
		img, err := xwebp.Decode(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		return img
	}
	img, _, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func check(t *testing.T, out []byte, f pack.Format, size int) {
	t.Helper()
	gf, w, h, err := Inspect(out)
	if err != nil {
		t.Fatal(err)
	}
	if gf != f || w != size || h != size {
		t.Fatalf("got %v %dx%d, want %v %dx%d", gf, w, h, f, size, size)
	}
}

func TestConvertPNGSource(t *testing.T) {
	src := testPNG(t)
	srcImg := decodeAny(t, src)
	for _, f := range []pack.Format{pack.FormatWEBP, pack.FormatPNG} {
		for _, size := range []int{0, 32, 64, 128, 1024} {
			out, err := Convert(src, pack.FormatPNG, size, f, Options{WebPMethod: 0})
			if err != nil {
				t.Fatal(err)
			}
			want := size
			if want == 0 {
				want = 64
			}
			check(t, out, f, want)
			img := decodeAny(t, out)
			if _, _, _, a := img.At(1, want/2).RGBA(); a != 0 {
				t.Fatalf("%v %d: transparent pixel has alpha %d", f, size, a)
			}
			if size >= 64 || size == 0 {
				// Lossless and nearest neighbor: every pixel is a copy.
				k := want / 64
				for _, p := range []image.Point{{40, 3}, {63, 63}, {50, 20}} {
					if got, exp := color.NRGBAModel.Convert(img.At(p.X*k, p.Y*k)), color.NRGBAModel.Convert(srcImg.At(p.X, p.Y)); got != exp {
						t.Fatalf("%v %d: pixel %v = %v, want %v", f, size, p, got, exp)
					}
				}
			}
		}
	}
}

func TestConvertPNGToJPEGFlattens(t *testing.T) {
	out, err := Convert(testPNG(t), pack.FormatPNG, 128, pack.FormatJPEG, Options{})
	if err != nil {
		t.Fatal(err)
	}
	check(t, out, pack.FormatJPEG, 128)
	r, g, b, _ := decodeAny(t, out).At(5, 64).RGBA()
	if r > 0x0800 || g > 0x0800 || b > 0x0800 {
		t.Fatalf("transparent area not black: %d %d %d", r, g, b)
	}
}

func TestConvertJPEGSource(t *testing.T) {
	src := testJPEG(t, 512)
	for _, tc := range []struct {
		f    pack.Format
		size int
	}{{pack.FormatWEBP, 0}, {pack.FormatWEBP, 256}, {pack.FormatJPEG, 32}, {pack.FormatJPEG, 1024}, {pack.FormatPNG, 128}} {
		out, err := Convert(src, pack.FormatJPEG, tc.size, tc.f, Options{WebPMethod: 0})
		if err != nil {
			t.Fatal(err)
		}
		want := tc.size
		if want == 0 {
			want = 512
		}
		check(t, out, tc.f, want)
	}
}

func TestConvertWebPIsDeterministic(t *testing.T) {
	src := testJPEG(t, 128)
	a, err := Convert(src, pack.FormatJPEG, 0, pack.FormatWEBP, Options{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Convert(src, pack.FormatJPEG, 0, pack.FormatWEBP, Options{})
	if !bytes.Equal(a, b) {
		t.Fatal("same input produced different WebP")
	}
	if _, err := xwebp.Decode(bytes.NewReader(a)); err != nil {
		t.Fatal(err)
	}
}

func TestConvertRejectsGarbage(t *testing.T) {
	if _, err := Convert([]byte("nope"), pack.FormatPNG, 32, pack.FormatWEBP, Options{}); err == nil {
		t.Fatal("garbage accepted")
	}
	if _, err := Convert(testPNG(t), pack.FormatPNG, 32, pack.FormatJSON, Options{}); err == nil {
		t.Fatal("json output accepted")
	}
}

func TestFormatOf(t *testing.T) {
	if FormatOf("image/jpeg") != pack.FormatJPEG || FormatOf("image/png") != pack.FormatPNG || FormatOf("text/plain") != pack.FormatUnknown {
		t.Fatal("FormatOf")
	}
}

func BenchmarkIconWebP32(b *testing.B) {
	src := testPNG(b)
	for b.Loop() {
		if _, err := Convert(src, pack.FormatPNG, 32, pack.FormatWEBP, Options{WebPMethod: 2}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRenderWebP256(b *testing.B) {
	src := testJPEG(b, 512)
	for b.Loop() {
		if _, err := Convert(src, pack.FormatJPEG, 256, pack.FormatWEBP, Options{WebPMethod: 2}); err != nil {
			b.Fatal(err)
		}
	}
}
