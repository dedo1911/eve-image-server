package server

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dedo1911/eve-image-server/internal/eveurl"
	"github.com/dedo1911/eve-image-server/internal/imaging"
	"github.com/dedo1911/eve-image-server/internal/pack"
	"github.com/dedo1911/eve-image-server/internal/upstream"
)

func makePNG(t testing.TB, size int, c color.NRGBA) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	for y := range size {
		for x := size / 2; x < size; x++ {
			img.SetNRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeJPEG(t testing.TB, size int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	for y := range size {
		for x := range size {
			img.Set(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 90, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func toWebP(t testing.TB, src []byte, f pack.Format) []byte {
	t.Helper()
	out, err := imaging.Convert(src, f, 0, pack.FormatWEBP, imaging.Options{WebPMethod: 0})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// fakeUpstream imitates images.evetech.net for a few paths.
type fakeUpstream struct {
	mu    sync.Mutex
	calls map[string]int // by path
	uris  []string
	fail  atomic.Bool // make /types/55555 fail
	png   []byte
	jpeg  []byte
}

func (f *fakeUpstream) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[path]
}

func (f *fakeUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.calls[r.URL.Path]++
	f.uris = append(f.uris, r.URL.RequestURI())
	f.mu.Unlock()
	switch r.URL.Path {
	case "/characters/91072482/portrait":
		if r.Header.Get("If-None-Match") == `"p1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Cache-Control", "max-age=3600")
		w.Header().Set("ETag", `"p1"`)
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(f.jpeg)
	case "/types/99999/icon", "/types/11568/bpc", "/types/34/icon":
		w.Header().Set("Cache-Control", "max-age=3600")
		w.Header().Set("Content-Type", "image/png")
		w.Write(f.png)
	case "/types/55555/icon":
		if f.fail.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "image/png") // no Cache-Control: default max-age applies
		w.Write(f.png)
	case "/types/88888/icon":
		w.WriteHeader(http.StatusNotFound)
	case "/types/34/render":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "max-age=7200")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte("bad category or variation"))
	case "/characters/90000001/portrait":
		w.Header().Set("Cache-Control", "max-age=3600")
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(f.jpeg[:len(f.jpeg)/2])
	case "/types/66666/icon":
		time.Sleep(400 * time.Millisecond)
		w.Write(f.png)
	default:
		w.WriteHeader(http.StatusBadGateway)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type env struct {
	t        *testing.T
	srv      *Server
	up       *fakeUpstream
	logs     *syncBuffer
	reg      *prometheus.Registry
	icon     []byte
	iconWebP []byte
	render   []byte
	renderWP []byte
	logo     []byte
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, logs: &syncBuffer{}, reg: prometheus.NewRegistry()}
	e.icon = makePNG(t, 64, color.NRGBA{R: 200, G: 30, B: 30, A: 255})
	e.iconWebP = toWebP(t, e.icon, pack.FormatPNG)
	e.render = makeJPEG(t, 512)
	e.renderWP = toWebP(t, e.render, pack.FormatJPEG)
	e.logo = makePNG(t, 128, color.NRGBA{G: 200, A: 255})
	bp := makePNG(t, 64, color.NRGBA{B: 200, A: 255})

	k := eveurl.Key
	items := []pack.Item{
		{Key: k(eveurl.Types, eveurl.VariationNone, pack.FormatJSON, 34), Data: []byte("[\"icon\"]\n"), Format: pack.FormatJSON},
		{Key: k(eveurl.Types, eveurl.Icon, pack.FormatPNG, 34), Data: e.icon, Width: 64, Height: 64, Format: pack.FormatPNG},
		{Key: k(eveurl.Types, eveurl.Icon, pack.FormatWEBP, 34), Data: e.iconWebP, Width: 64, Height: 64, Format: pack.FormatWEBP},
		{Key: k(eveurl.Types, eveurl.VariationNone, pack.FormatJSON, 22456), Data: []byte("[\"render\",\"icon\"]\n"), Format: pack.FormatJSON},
		{Key: k(eveurl.Types, eveurl.Render, pack.FormatJPEG, 22456), Data: e.render, Width: 512, Height: 512, Format: pack.FormatJPEG},
		{Key: k(eveurl.Types, eveurl.Render, pack.FormatWEBP, 22456), Data: e.renderWP, Width: 512, Height: 512, Format: pack.FormatWEBP},
		{Key: k(eveurl.Types, eveurl.Icon, pack.FormatPNG, 22456), Data: e.icon, Width: 64, Height: 64, Format: pack.FormatPNG},
		{Key: k(eveurl.Types, eveurl.VariationNone, pack.FormatJSON, 11568), Data: []byte("[\"bpc\",\"bp\"]\n"), Format: pack.FormatJSON},
		{Key: k(eveurl.Types, eveurl.BP, pack.FormatPNG, 11568), Data: bp, Width: 64, Height: 64, Format: pack.FormatPNG},
		{Key: k(eveurl.Corporations, eveurl.Logo, pack.FormatPNG, 500001), Data: e.logo, Width: 128, Height: 128, Format: pack.FormatPNG},
	}
	b, err := pack.Encode(items)
	if err != nil {
		t.Fatal(err)
	}
	p, err := pack.OpenBytes(b)
	if err != nil {
		t.Fatal(err)
	}

	e.up = &fakeUpstream{calls: map[string]int{}, png: makePNG(t, 64, color.NRGBA{R: 9, G: 9, B: 9, A: 255}), jpeg: makeJPEG(t, 256)}
	ts := httptest.NewServer(e.up)
	t.Cleanup(ts.Close)

	e.srv, err = New(Options{
		Config: Config{
			UpstreamDefaultMaxAge: 50 * time.Millisecond,
			RefreshRetry:          10 * time.Millisecond,
			Imaging:               imaging.Options{WebPMethod: 0},
		},
		Pack:     p,
		Upstream: upstream.New(upstream.Config{BaseURL: ts.URL, Timeout: 200 * time.Millisecond}),
		Logger:   slog.New(slog.NewJSONHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Registry: e.reg,
		SDEBuild: "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.srv.Close)
	return e
}

func (e *env) do(method, url string, hdr ...string) *http.Response {
	e.t.Helper()
	req := httptest.NewRequest(method, url, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	return rec.Result()
}

func body(t *testing.T, r *http.Response) []byte {
	t.Helper()
	b, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (e *env) warnings(msg string) int {
	n := 0
	for line := range strings.SplitSeq(e.logs.String(), "\n") {
		if strings.Contains(line, `"level":"WARN"`) && strings.Contains(line, msg) {
			n++
		}
	}
	return n
}

func (e *env) transforms(origin string) uint64 {
	e.t.Helper()
	mfs, err := e.reg.Gather()
	if err != nil {
		e.t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "eveimg_transform_duration_seconds" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "origin" && l.GetValue() == origin {
					return m.GetHistogram().GetSampleCount()
				}
			}
		}
	}
	return 0
}

func expect(t *testing.T, r *http.Response, status int, contentType string) {
	t.Helper()
	if r.StatusCode != status {
		t.Fatalf("status = %d, want %d", r.StatusCode, status)
	}
	if got := r.Header.Get("Content-Type"); got != contentType {
		t.Fatalf("Content-Type = %q, want %q", got, contentType)
	}
	if r.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatal("missing CORS header")
	}
}

func dims(t *testing.T, b []byte) (pack.Format, int) {
	t.Helper()
	f, w, h, err := imaging.Inspect(b)
	if err != nil {
		t.Fatal(err)
	}
	if w != h {
		t.Fatalf("not square: %dx%d", w, h)
	}
	return f, w
}

const packCC = "public, max-age=86400, stale-if-error=604800"

func TestPackDefaultIsWebP(t *testing.T) {
	e := newEnv(t)
	r := e.do("GET", "/types/34/icon")
	expect(t, r, 200, "image/webp")
	if !bytes.Equal(body(t, r), e.iconWebP) {
		t.Fatal("not the pre-encoded WebP")
	}
	if r.Header.Get("Cache-Control") != packCC {
		t.Fatalf("Cache-Control = %q", r.Header.Get("Cache-Control"))
	}
	etag := r.Header.Get("ETag")
	if etag == "" {
		t.Fatal("no ETag")
	}
	if r := e.do("GET", "/types/34/icon?size=64", "If-None-Match", etag); r.StatusCode != 304 {
		t.Fatalf("revalidation: %d", r.StatusCode)
	}
	r = e.do("HEAD", "/types/34/icon")
	expect(t, r, 200, "image/webp")
	if len(body(t, r)) != 0 || r.Header.Get("Content-Length") == "0" {
		t.Fatal("HEAD must have headers and no body")
	}
	r = e.do("GET", "/types/22456/render")
	expect(t, r, 200, "image/webp")
	if !bytes.Equal(body(t, r), e.renderWP) {
		t.Fatal("render is not the pre-encoded WebP")
	}
	if e.transforms("pack") != 0 || len(e.up.uris) != 0 {
		t.Fatal("pack hits must not transform or call upstream")
	}
}

func TestPackNativeFormats(t *testing.T) {
	e := newEnv(t)
	for _, u := range []string{"/types/34/icon?format=png", "/types/34/icon?size=64&format=png", "/types/34/icon/?format=png"} {
		r := e.do("GET", u)
		expect(t, r, 200, "image/png")
		if !bytes.Equal(body(t, r), e.icon) {
			t.Fatalf("%s: not the original PNG", u)
		}
	}
	r := e.do("GET", "/types/22456/render?format=jpeg")
	expect(t, r, 200, "image/jpeg")
	if !bytes.Equal(body(t, r), e.render) {
		t.Fatal("not the original JPEG")
	}
	if e.transforms("pack") != 0 {
		t.Fatal("native hits must not transform")
	}
}

func TestDerived(t *testing.T) {
	e := newEnv(t)
	cases := []struct {
		url  string
		f    pack.Format
		size int
	}{
		{"/types/34/icon?size=32", pack.FormatWEBP, 32},
		{"/types/34/icon?size=128&format=png", pack.FormatPNG, 128},
		{"/types/34/icon?format=jpeg", pack.FormatJPEG, 64},
		{"/types/22456/icon", pack.FormatWEBP, 64}, // no WebP in the pack for this one
		{"/types/22456/render?size=128&format=png", pack.FormatPNG, 128},
		{"/types/22456/render?size=1024&format=jpeg", pack.FormatJPEG, 1024},
		{"/corporations/500001/logo?size=64", pack.FormatWEBP, 64},
	}
	for i, c := range cases {
		r := e.do("GET", c.url)
		expect(t, r, 200, c.f.ContentType())
		b := body(t, r)
		if f, n := dims(t, b); f != c.f || n != c.size {
			t.Fatalf("%s: got %v %d", c.url, f, n)
		}
		if r.Header.Get("Cache-Control") != packCC {
			t.Fatalf("%s: Cache-Control = %q", c.url, r.Header.Get("Cache-Control"))
		}
		// Second request is served from the cache.
		r2 := e.do("GET", c.url)
		if !bytes.Equal(body(t, r2), b) {
			t.Fatalf("%s: second response differs", c.url)
		}
		if got := e.transforms("pack"); got != uint64(i+1) {
			t.Fatalf("%s: %d transforms after %d urls", c.url, got, i+1)
		}
		// Revalidation answers before transforming anything.
		if r3 := e.do("GET", c.url, "If-None-Match", r.Header.Get("ETag")); r3.StatusCode != 304 {
			t.Fatalf("%s: revalidation %d", c.url, r3.StatusCode)
		}
	}
	if len(e.up.uris) != 0 {
		t.Fatalf("upstream called: %v", e.up.uris)
	}
}

func TestDerivedConcurrentSingleTransform(t *testing.T) {
	e := newEnv(t)
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			if r := e.do("GET", "/types/22456/render?size=256"); r.StatusCode != 200 {
				t.Errorf("status %d", r.StatusCode)
			}
		})
	}
	wg.Wait()
	if got := e.transforms("pack"); got != 1 {
		t.Fatalf("%d transforms, want 1", got)
	}
}

func TestLists(t *testing.T) {
	e := newEnv(t)
	r := e.do("GET", "/types/22456?format=png")
	expect(t, r, 200, "application/json; charset=utf-8")
	if string(body(t, r)) != "[\"render\",\"icon\"]\n" {
		t.Fatal("list body")
	}
}

func TestValidation(t *testing.T) {
	e := newEnv(t)
	cases := []struct {
		url, body, cc string
		status        int
	}{
		{"/types/34/icon?size=48", "bad size", "public, max-age=7200", 400},
		{"/types/34/icon?format=gif", "bad format", "public, max-age=7200", 400},
		{"/types/34/icon?tenant=foo", "bad tenant", "public, max-age=7200", 400},
		{"/foo/34", "bad category", "public, max-age=7200", 400},
		{"/types/abc/icon", "", "public, max-age=3600", 404},
		{"/types", "404 page not found\n", "public, max-age=3600", 404},
	}
	for _, c := range cases {
		r := e.do("GET", c.url)
		if r.StatusCode != c.status || string(body(t, r)) != c.body || r.Header.Get("Cache-Control") != c.cc {
			t.Fatalf("%s: %d %q %q", c.url, r.StatusCode, c.body, r.Header.Get("Cache-Control"))
		}
	}
	if len(e.up.uris) != 0 {
		t.Fatalf("upstream called: %v", e.up.uris)
	}
}

func TestUnlistedVariationAsksUpstream(t *testing.T) {
	e := newEnv(t)
	for range 3 {
		r := e.do("GET", "/types/34/render")
		if r.StatusCode != 400 || string(body(t, r)) != "bad category or variation" || r.Header.Get("Cache-Control") != "public, max-age=7200" {
			t.Fatalf("got %d %q", r.StatusCode, r.Header.Get("Cache-Control"))
		}
	}
	if n := e.up.count("/types/34/render"); n != 1 {
		t.Fatalf("upstream called %d times, want 1 (400 cached)", n)
	}
	if e.warnings("missing from pack") != 0 {
		t.Fatal("a 400 is not a pack gap")
	}
}

func TestMissingTypeWarnsOnce(t *testing.T) {
	e := newEnv(t)
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			r := e.do("GET", "/types/99999/icon?format=png")
			if r.StatusCode != 200 || !bytes.Equal(body(t, r), e.up.png) {
				t.Errorf("status %d", r.StatusCode)
			}
		})
	}
	wg.Wait()
	if n := e.up.count("/types/99999/icon"); n != 1 {
		t.Fatalf("upstream called %d times", n)
	}
	if n := e.warnings("type image missing from pack"); n != 1 {
		t.Fatalf("%d warnings, want 1", n)
	}
	if got := testutil.ToFloat64(e.srv.m.packMissing.WithLabelValues("icon")); got != 1 {
		t.Fatalf("pack_missing = %v", got)
	}
	// The cache keeps one format per entry: the default WebP is a new
	// entry, fetched and re-encoded once.
	for range 3 {
		r := e.do("GET", "/types/99999/icon")
		expect(t, r, 200, "image/webp")
		if f, n := dims(t, body(t, r)); f != pack.FormatWEBP || n != 64 {
			t.Fatalf("got %v %d", f, n)
		}
	}
	if n := e.up.count("/types/99999/icon"); n != 2 {
		t.Fatalf("upstream called %d times, want 2", n)
	}
	if n := e.transforms("upstream"); n != 1 {
		t.Fatalf("%d conversions, want 1", n)
	}

	// Listed in the pack but its image is missing: upstream, with a warning.
	r := e.do("GET", "/types/11568/bpc")
	expect(t, r, 200, "image/webp")
	if e.warnings("type image missing from pack") != 3 {
		t.Fatal("no warning for a listed variation missing from the pack")
	}
}

func TestEntityFallback(t *testing.T) {
	e := newEnv(t)
	r := e.do("GET", "/characters/91072482/portrait?format=jpeg&foo=1")
	expect(t, r, 200, "image/jpeg")
	if !bytes.Equal(body(t, r), e.up.jpeg) || r.Header.Get("Cache-Control") != "public, max-age=3600" {
		t.Fatal("raw upstream answer expected")
	}
	r = e.do("GET", "/characters/91072482/portrait?foo=2")
	expect(t, r, 200, "image/webp")
	wp := body(t, r)
	if f, n := dims(t, wp); f != pack.FormatWEBP || n != 256 {
		t.Fatalf("got %v %d", f, n)
	}
	if r2 := e.do("GET", "/characters/91072482/portrait", "If-None-Match", r.Header.Get("ETag")); r2.StatusCode != 304 {
		t.Fatalf("revalidation %d", r2.StatusCode)
	}
	e.do("GET", "/characters/91072482/portrait")
	e.do("GET", "/characters/91072482/portrait?format=jpeg")
	// One fetch per format: the cache keeps only what it serves.
	if n := e.up.count("/characters/91072482/portrait"); n != 2 {
		t.Fatalf("%d upstream fetches, want 2", n)
	}
	if e.transforms("upstream") != 1 {
		t.Fatalf("%d conversions, want 1", e.transforms("upstream"))
	}
	if e.warnings("missing from pack") != 0 {
		t.Fatal("players' images must not warn")
	}
	e.do("GET", "/characters/91072482/portrait?size=64")
	for _, u := range e.up.uris {
		if strings.Contains(u, "foo") || strings.Contains(u, "format") {
			t.Fatalf("client parameters forwarded: %s", u)
		}
	}
	if last := e.up.uris[len(e.up.uris)-1]; last != "/characters/91072482/portrait?size=64" {
		t.Fatalf("upstream got %s", last)
	}
}

// Upstream sometimes sends a truncated JPEG with a 200. It cannot be
// re-encoded: serve it as upstream did, and keep it like any other answer.
func TestTruncatedUpstreamImage(t *testing.T) {
	e := newEnv(t)
	for range 3 {
		r := e.do("GET", "/characters/90000001/portrait")
		expect(t, r, 200, "image/jpeg")
		if !bytes.Equal(body(t, r), e.up.jpeg[:len(e.up.jpeg)/2]) {
			t.Fatal("want the bytes upstream sent")
		}
		if r.Header.Get("ETag") == "" || r.Header.Get("Cache-Control") != "public, max-age=3600" {
			t.Fatalf("headers %v", r.Header)
		}
	}
	if n := e.up.count("/characters/90000001/portrait"); n != 1 {
		t.Fatalf("%d upstream fetches, want 1", n)
	}
	if n := e.transforms("upstream"); n != 1 {
		t.Fatalf("%d conversion attempts, want 1", n)
	}
	if n := e.warnings("cannot convert upstream image"); n != 1 {
		t.Fatalf("%d warnings, want 1", n)
	}
}

func TestNegativeCache(t *testing.T) {
	e := newEnv(t)
	for range 3 {
		r := e.do("GET", "/types/88888/icon")
		if r.StatusCode != 404 || r.Header.Get("Cache-Control") != "public, max-age=3600" {
			t.Fatalf("got %d %q", r.StatusCode, r.Header.Get("Cache-Control"))
		}
	}
	if e.up.count("/types/88888/icon") != 1 {
		t.Fatal("404 not cached")
	}
}

func TestUpstreamErrors(t *testing.T) {
	e := newEnv(t)
	r := e.do("GET", "/types/77777/icon")
	if r.StatusCode != 502 || r.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("got %d %q", r.StatusCode, r.Header.Get("Cache-Control"))
	}
	r = e.do("GET", "/types/66666/icon")
	if r.StatusCode != 504 || r.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("timeout: got %d %q", r.StatusCode, r.Header.Get("Cache-Control"))
	}
	// Errors are not cached: the next request tries again.
	e.do("GET", "/types/77777/icon")
	if e.up.count("/types/77777/icon") != 2 {
		t.Fatal("error was cached")
	}
}

func TestStaleWhenUpstreamFails(t *testing.T) {
	e := newEnv(t)
	r := e.do("GET", "/types/55555/icon")
	expect(t, r, 200, "image/webp")
	first := body(t, r)
	e.up.fail.Store(true)
	time.Sleep(100 * time.Millisecond) // past the 50ms max-age
	for range 3 {
		r = e.do("GET", "/types/55555/icon")
		if r.StatusCode != 200 || r.Header.Get("Content-Type") != "image/webp" || !bytes.Equal(body(t, r), first) {
			t.Fatalf("stale copy not served: %d", r.StatusCode)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if e.up.count("/types/55555/icon") < 2 {
		t.Fatal("no background refresh attempted")
	}
}

func TestSingularity(t *testing.T) {
	e := newEnv(t)
	r := e.do("GET", "/types/34/icon?tenant=singularity&format=png")
	expect(t, r, 200, "image/png")
	if !bytes.Equal(body(t, r), e.up.png) {
		t.Fatal("singularity must come from upstream")
	}
	if e.up.uris[0] != "/types/34/icon?tenant=singularity" {
		t.Fatalf("upstream got %s", e.up.uris[0])
	}
	if e.warnings("missing from pack") != 0 {
		t.Fatal("singularity must not warn")
	}
}

func TestMethods(t *testing.T) {
	e := newEnv(t)
	r := e.do("OPTIONS", "/types/34/icon")
	if r.StatusCode != 204 || r.Header.Get("Access-Control-Allow-Origin") != "*" || r.Header.Get("Access-Control-Allow-Methods") == "" {
		t.Fatalf("preflight: %d %v", r.StatusCode, r.Header)
	}
	r = e.do("POST", "/types/34/icon")
	if r.StatusCode != 405 || r.Header.Get("Allow") == "" {
		t.Fatalf("POST: %d", r.StatusCode)
	}
	r = e.do("GET", "/")
	expect(t, r, 200, "text/plain; charset=utf-8")
	r = e.do("GET", "/healthz")
	expect(t, r, 200, "text/plain; charset=utf-8")
	if b := body(t, r); string(b) != "ok\n" || r.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("healthz: %q %v", b, r.Header)
	}
}

func TestImageRequestMetrics(t *testing.T) {
	e := newEnv(t)
	for _, u := range []string{
		"/types/34/icon",
		"/types/34/icon?size=64",
		"/types/34/icon/?size=64",
		"/types/34/icon?size=32&format=png",
		"/types/22456/render?format=jpeg",
		"/types/22456",              // variation list
		"/types/34/icon?size=33",    // invalid size
		"/types/34/icon?format=gif", // invalid format
	} {
		e.do("GET", u)
	}
	want := map[[4]string]float64{
		{"types", "icon", "original", "webp"}:   1,
		{"types", "icon", "64", "webp"}:         2,
		{"types", "icon", "32", "png"}:          1,
		{"types", "render", "original", "jpeg"}: 1,
	}
	if n := testutil.CollectAndCount(e.srv.m.imageRequests); n != len(want) {
		t.Fatalf("%d series, want %d: lists and invalid requests must not count", n, len(want))
	}
	for l, v := range want {
		if got := testutil.ToFloat64(e.srv.m.imageRequests.WithLabelValues(l[:]...)); got != v {
			t.Errorf("%v = %v, want %v", l, got, v)
		}
	}
}
