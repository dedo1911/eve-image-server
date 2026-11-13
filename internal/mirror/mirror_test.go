package mirror

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dedo1911/eve-image-server/internal/eveurl"
	"github.com/dedo1911/eve-image-server/internal/imaging"
	"github.com/dedo1911/eve-image-server/internal/manifest"
	"github.com/dedo1911/eve-image-server/internal/pack"
	"github.com/dedo1911/eve-image-server/internal/upstream"
)

func pngOf(t *testing.T, size int, c uint8) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	for i := range img.Pix {
		img.Pix[i] = c
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func jpegOf(t *testing.T, size int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	for y := range size {
		for x := range size {
			img.Set(x, y, color.RGBA{R: uint8(x), G: uint8(y), A: 255})
		}
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

type fake struct {
	files   map[string][]byte
	failing sync.Map // path -> true
	all     atomic.Bool
	hits    atomic.Int64
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.hits.Add(1)
	if _, bad := f.failing.Load(r.URL.Path); bad || f.all.Load() {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	b, ok := f.files[r.URL.Path]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	etag := `"` + r.URL.Path + `"`
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("ETag", etag)
	w.Write(b)
}

func newFake(t *testing.T) (*fake, *upstream.Client) {
	f := &fake{files: map[string][]byte{
		"/types/34":                 []byte("[\"icon\"]\n"),
		"/types/34/icon":            pngOf(t, 64, 10),
		"/types/22456":              []byte("[\"render\",\"icon\"]\n"),
		"/types/22456/render":       jpegOf(t, 512),
		"/types/22456/icon":         pngOf(t, 64, 20),
		"/types/5":                  []byte("[\"icon\",\"hologram\"]\n"),
		"/types/5/icon":             pngOf(t, 64, 10), // same bytes as type 34
		"/corporations/500001/logo": pngOf(t, 128, 30),
		"/corporations/1/logo":      pngOf(t, 128, 40),
		"/alliances/1/logo":         pngOf(t, 128, 50),
		"/characters/1/portrait":    jpegOf(t, 256),
	}}
	ts := httptest.NewServer(f)
	t.Cleanup(ts.Close)
	return f, upstream.New(upstream.Config{BaseURL: ts.URL, Timeout: 5 * time.Second})
}

func config(dir string, up *upstream.Client, types ...int64) Config {
	return Config{
		Out:             dir,
		Prev:            dir,
		Upstream:        up,
		UpstreamURL:     "test",
		TypeIDs:         types,
		CorporationIDs:  []int64{500001},
		Concurrency:     4,
		Attempts:        1,
		Imaging:         imaging.Options{WebPMethod: 0},
		MaxFailureRatio: 0.01,
		MaxShrink:       0.05,
		Log:             slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func TestMirror(t *testing.T) {
	f, up := newFake(t)
	dir := t.TempDir()
	ctx := context.Background()
	types := []int64{1, 5, 34, 22456} // 1 has no images

	res, err := Run(ctx, config(dir, up, types...))
	if err != nil {
		t.Fatal(err)
	}
	// 3 lists, 8 images, 8 WebP copies.
	if res.Lists != 3 || res.Images != 8 || res.WebPEncoded != 8 || res.Entries != 19 || !res.PackChanged {
		t.Fatalf("first run: %+v", res)
	}
	p, err := pack.Open(filepath.Join(dir, PackFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []uint64{
		eveurl.Key(eveurl.Types, eveurl.Icon, pack.FormatPNG, 34),
		eveurl.Key(eveurl.Types, eveurl.Icon, pack.FormatWEBP, 34),
		eveurl.Key(eveurl.Types, eveurl.Render, pack.FormatJPEG, 22456),
		eveurl.Key(eveurl.Types, eveurl.Render, pack.FormatWEBP, 22456),
		eveurl.Key(eveurl.Types, eveurl.VariationNone, pack.FormatJSON, 5),
		eveurl.Key(eveurl.Characters, eveurl.Portrait, pack.FormatJPEG, 1),
		eveurl.Key(eveurl.Corporations, eveurl.Logo, pack.FormatWEBP, 500001),
	} {
		e, ok := p.Lookup(k)
		if !ok {
			t.Fatalf("missing %s", eveurl.KeyPath(k))
		}
		if e.Format != pack.FormatJSON && (e.Width == 0 || e.Width != e.Height) {
			t.Fatalf("%s: bad dims %dx%d", eveurl.KeyPath(k), e.Width, e.Height)
		}
	}
	if e, _ := p.Lookup(eveurl.Key(eveurl.Types, eveurl.Render, pack.FormatWEBP, 22456)); e.Width != 512 {
		t.Fatalf("render webp width %d", e.Width)
	}
	p.Close()
	m, err := manifest.Load(filepath.Join(dir, ManifestFile))
	if err != nil {
		t.Fatal(err)
	}
	if m.Items["/types/34/icon"].ETag != `"/types/34/icon"` || m.Entries != 19 || !strings.Contains(m.Encoder, "gen2brain/webp@") {
		t.Fatalf("manifest: %+v", m.Items["/types/34/icon"])
	}

	// Nothing changed upstream: every image answers 304, no WebP is
	// encoded and the pack file is not touched.
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	os.Chtimes(filepath.Join(dir, PackFile), old, old)
	res, err = Run(ctx, config(dir, up, types...))
	if err != nil {
		t.Fatal(err)
	}
	if res.NotModified != 8 || res.WebPReused != 8 || res.WebPEncoded != 0 || res.PackChanged {
		t.Fatalf("second run: %+v", res)
	}
	if st, _ := os.Stat(filepath.Join(dir, PackFile)); !st.ModTime().Equal(old) {
		t.Fatal("unchanged pack was rewritten")
	}

	// A failing image keeps its previous copy.
	f.failing.Store("/types/34/icon", true)
	res, err = Run(ctx, config(dir, up, types...))
	if err != nil {
		t.Fatal(err)
	}
	if res.Kept != 1 || res.PackChanged {
		t.Fatalf("third run: %+v", res)
	}
	f.failing.Delete("/types/34/icon")

	// Losing most types is refused unless forced.
	if _, err = Run(ctx, config(dir, up, 34)); err == nil || !strings.Contains(err.Error(), "shrink") {
		t.Fatalf("shrink not detected: %v", err)
	}
	cfg := config(dir, up, 34)
	cfg.Force = true
	if res, err = Run(ctx, cfg); err != nil || res.Entries != 11 { // 1 list + 5 images, each with its WebP
		t.Fatalf("forced run: %+v %v", res, err)
	}
}

func TestMirrorRefusesBrokenUpstream(t *testing.T) {
	f, up := newFake(t)
	f.all.Store(true)
	dir := t.TempDir()
	_, err := Run(context.Background(), config(dir, up, 34, 22456))
	if err == nil || !strings.Contains(err.Error(), "failed") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, PackFile)); !os.IsNotExist(err) {
		t.Fatal("pack written despite failures")
	}
}
