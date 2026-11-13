// Package server serves images.evetech.net compatible URLs from the pack,
// resizing and re-encoding on demand and falling back to upstream for
// anything missing.
package server

import (
	"context"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"time"

	"github.com/maypok86/otter/v2"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/dedo1911/eve-image-server/internal/eveurl"
	"github.com/dedo1911/eve-image-server/internal/imaging"
	"github.com/dedo1911/eve-image-server/internal/pack"
	"github.com/dedo1911/eve-image-server/internal/upstream"
)

// Config holds the tunables of the server. Zero values get defaults.
type Config struct {
	PackMaxAge            time.Duration // Cache-Control max-age for pack and derived images
	PackStaleIfError      time.Duration // stale-if-error for pack and derived images
	ErrorMaxAge           time.Duration // max-age for 400 answers, upstream uses 7200s
	NegativeTTL           time.Duration // how long 404s are cached, here and at the edge
	StaleMax              time.Duration // how long upstream answers may be served past max-age
	RefreshRetry          time.Duration // delay before retrying a failed background refresh
	UpstreamDefaultMaxAge time.Duration // freshness when upstream sends no max-age
	CacheMaxBytes         uint64        // budget of the in-memory cache
	TransformConcurrency  int           // resizes and re-encodes running at once
	Imaging               imaging.Options
}

// DefaultRuntimeWebPMethod trades a few percent of size for speed on
// images encoded while a client waits. The pack is encoded offline with
// imaging.DefaultWebPMethod.
const DefaultRuntimeWebPMethod = 2

func (c *Config) defaults() {
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&c.PackMaxAge, 24*time.Hour)
	def(&c.PackStaleIfError, 7*24*time.Hour)
	def(&c.ErrorMaxAge, 2*time.Hour)
	def(&c.NegativeTTL, time.Hour)
	def(&c.StaleMax, 24*time.Hour)
	def(&c.RefreshRetry, 30*time.Second)
	def(&c.UpstreamDefaultMaxAge, time.Hour)
	if c.CacheMaxBytes == 0 {
		c.CacheMaxBytes = 512 << 20
	}
	if c.TransformConcurrency <= 0 {
		c.TransformConcurrency = runtime.GOMAXPROCS(0)
	}
}

// Options are the dependencies of a Server.
type Options struct {
	Config
	Pack     *pack.Pack
	Upstream *upstream.Client
	Logger   *slog.Logger
	Registry prometheus.Registerer
	SDEBuild string
}

// Server is an http.Handler for image URLs.
type Server struct {
	cfg          Config
	pack         *pack.Pack
	meta         []entryMeta
	up           *upstream.Client
	cache        *otter.Cache[string, *item]
	cacheStats   *cacheStats
	transformSem chan struct{}
	log          *slog.Logger
	m            *metrics

	ccPack  []string
	ccError []string
	ccNeg   []string
}

// entryMeta holds response headers precomputed for one pack entry.
type entryMeta struct {
	headers headers
	hash    string
}

func (m *entryMeta) derivedETag(size int, f pack.Format) string {
	return `"` + m.hash + "-" + strconv.Itoa(size) + "-" + f.String() + `"`
}

// New builds a Server.
func New(opts Options) (*Server, error) {
	if opts.Pack == nil || opts.Upstream == nil {
		return nil, errors.New("server: pack and upstream are required")
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Registry == nil {
		opts.Registry = prometheus.NewRegistry()
	}
	opts.Config.defaults()
	s := &Server{
		cfg:          opts.Config,
		pack:         opts.Pack,
		up:           opts.Upstream,
		cacheStats:   &cacheStats{},
		transformSem: make(chan struct{}, opts.TransformConcurrency),
		log:          opts.Logger,
		m:            newMetrics(opts.Registry),
	}
	s.ccPack = cacheControl(s.cfg.PackMaxAge, "stale-if-error="+strconv.FormatInt(int64(s.cfg.PackStaleIfError/time.Second), 10))
	s.ccError = cacheControl(s.cfg.ErrorMaxAge, "")
	s.ccNeg = cacheControl(s.cfg.NegativeTTL, "")

	var err error
	if s.cache, err = newCache(&s.cfg, s.log, s.cacheStats); err != nil {
		return nil, err
	}
	s.indexPack()
	s.registerGauges(opts.Registry, opts.SDEBuild)
	return s, nil
}

func (s *Server) indexPack() {
	entries := s.pack.Entries()
	s.meta = make([]entryMeta, len(entries))
	for i, e := range entries {
		hash := hex.EncodeToString(e.Hash[:])
		s.meta[i] = entryMeta{
			hash: hash,
			headers: headers{
				contentType:   []string{e.Format.ContentType()},
				contentLength: []string{strconv.FormatUint(uint64(e.Len), 10)},
				etag:          []string{`"` + hash + `"`},
				cacheControl:  s.ccPack,
			},
		}
	}
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	category, source, code := "none", "invalid", 0
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if r.URL.Path == "/" {
			source = "index"
			code = send(w, r, http.StatusOK, headers{contentType: hvTextPlain, cacheControl: s.ccPack}, indexBody)
			break
		}
		req, perr := eveurl.Parse(r.URL.Path, r.URL.RawQuery)
		if perr != nil {
			code = s.sendParseError(w, r, perr)
			break
		}
		category = req.Category.String()
		source, code = s.serve(w, r, req)
	case http.MethodOptions:
		source = "preflight"
		h := w.Header()
		h["Access-Control-Allow-Origin"] = hvStar
		h["Access-Control-Allow-Methods"] = hvAllow
		h["Access-Control-Allow-Headers"] = hvStar
		h["Access-Control-Max-Age"] = hvMaxAgeDay
		w.WriteHeader(http.StatusNoContent)
		code = http.StatusNoContent
	default:
		w.Header()["Allow"] = hvAllow
		code = send(w, r, http.StatusMethodNotAllowed, headers{contentType: hvTextPlain, cacheControl: hvNoStore}, []byte("method not allowed\n"))
	}

	took := time.Since(start)
	s.m.requests.WithLabelValues(category, source, statusLabel(code)).Inc()
	s.m.requestDuration.WithLabelValues(source).Observe(took.Seconds())
	if s.log.Enabled(r.Context(), slog.LevelDebug) {
		s.log.Debug("request", "method", r.Method, "path", r.URL.Path, "query", r.URL.RawQuery,
			"status", code, "source", source, "duration_ms", float64(took.Microseconds())/1000,
			"client_ip", clientIP(r))
	}
}

var indexBody = []byte("eve-image-server: a local mirror of https://images.evetech.net\n" +
	"Usage: /{alliances|corporations|characters|types}/{id}/{variation}" +
	"?size={32..1024}&format={webp|png|jpeg}&tenant={tranquility|singularity}\n" +
	"Images are WebP unless format says otherwise.\n")

func (s *Server) serve(w http.ResponseWriter, r *http.Request, req eveurl.Request) (string, int) {
	if req.Tenant == eveurl.Tranquility {
		if req.IsList() {
			if i, ok := s.pack.Find(req.Key(pack.FormatJSON)); ok {
				return "pack", send(w, r, http.StatusOK, s.meta[i].headers, s.pack.Data(s.pack.Entries()[i]))
			}
		} else if ni, ok := s.findNative(req); ok {
			n := s.pack.Entries()[ni]
			size := req.Size
			if size == 0 {
				size = int(n.Width)
			}
			if size == int(n.Width) {
				i, ok := ni, req.Format == n.Format
				if !ok {
					// Same size in another format: the pack may hold it
					// already encoded, as it does for WebP.
					i, ok = s.pack.Find(req.Key(req.Format))
				}
				if ok {
					return "pack", send(w, r, http.StatusOK, s.meta[i].headers, s.pack.Data(s.pack.Entries()[i]))
				}
			}
			return s.serveDerived(w, r, req, ni, size)
		}
	}
	// Not in the pack. That includes a variation the pack's list for the
	// type does not have: the list may predate it, so upstream decides,
	// and its 400 gets cached like any other answer.
	return s.serveUpstream(w, r, req)
}

// findNative returns the entry with the image as upstream serves it.
func (s *Server) findNative(req eveurl.Request) (int, bool) {
	if i, ok := s.pack.Find(req.Key(pack.FormatPNG)); ok {
		return i, true
	}
	return s.pack.Find(req.Key(pack.FormatJPEG))
}

func (s *Server) serveDerived(w http.ResponseWriter, r *http.Request, req eveurl.Request, native, size int) (string, int) {
	etag := s.meta[native].derivedETag(size, req.Format)
	hs := headers{
		contentType:  []string{req.Format.ContentType()},
		etag:         []string{etag},
		cacheControl: s.ccPack,
	}
	// The ETag is known before transforming: a revalidation costs nothing.
	if etagMatch(r.Header["If-None-Match"], etag) {
		return "derived", send(w, r, http.StatusOK, hs, nil)
	}
	l := &derivedLoader{s: s, idx: native, size: size, format: req.Format}
	it, err := s.cache.Get(r.Context(), derivedKey(s.pack.Entries()[native].Key, size, req.Format), l)
	if err != nil {
		return "error", send(w, r, http.StatusInternalServerError, headers{contentType: hvTextPlain, cacheControl: hvNoStore}, []byte("image conversion failed\n"))
	}
	return "derived", send(w, r, http.StatusOK, hs, it.body)
}

func (s *Server) serveUpstream(w http.ResponseWriter, r *http.Request, req eveurl.Request) (string, int) {
	l := &upstreamLoader{s: s, req: req}
	it, err := s.cache.Get(r.Context(), upstreamKey(req), l)
	if err != nil {
		return "error", s.sendUpstreamError(w, r, req, err)
	}

	source := "cached"
	switch {
	case l.ran.Load():
		source = "upstream"
	case it.stale(time.Now()):
		source = "stale"
	}
	switch it.status {
	case http.StatusBadRequest:
		return source, send(w, r, http.StatusBadRequest, headers{contentType: hvTextPlain, cacheControl: s.ccError}, it.body)
	case http.StatusNotFound:
		return source, send(w, r, http.StatusNotFound, headers{cacheControl: s.ccNeg}, nil)
	}

	cc := cacheControl(it.maxAge, "")
	srcFmt := imaging.FormatOf(it.contentType)
	if req.IsList() || srcFmt == pack.FormatUnknown || srcFmt == req.Format {
		return source, send(w, r, http.StatusOK, headers{contentType: []string{it.contentType}, etag: []string{it.etag}, cacheControl: cc}, it.body)
	}

	// Upstream only has PNG and JPEG: re-encode in the format asked for.
	etag := convertedETag(it.etag, req.Format)
	hs := headers{contentType: []string{req.Format.ContentType()}, etag: []string{etag}, cacheControl: cc}
	if etagMatch(r.Header["If-None-Match"], etag) {
		return source, send(w, r, http.StatusOK, hs, nil)
	}
	cl := &convertLoader{s: s, src: it, srcFmt: srcFmt, format: req.Format}
	conv, err := s.cache.Get(r.Context(), convertedKey(it.etag, req.Format), cl)
	if err != nil {
		return "error", send(w, r, http.StatusInternalServerError, headers{contentType: hvTextPlain, cacheControl: hvNoStore}, []byte("image conversion failed\n"))
	}
	return source, send(w, r, http.StatusOK, hs, conv.body)
}

func (s *Server) sendUpstreamError(w http.ResponseWriter, r *http.Request, req eveurl.Request, err error) int {
	status := http.StatusBadGateway
	switch {
	case errors.Is(err, upstream.ErrBusy):
		status = http.StatusServiceUnavailable
	case errors.Is(err, context.DeadlineExceeded) || isTimeout(err):
		status = http.StatusGatewayTimeout
	}
	s.log.Warn("upstream unavailable and nothing cached",
		"path", req.UpstreamPath(), "status", status, "err", err)
	return send(w, r, status, headers{contentType: hvTextPlain, cacheControl: hvNoStore}, []byte(http.StatusText(status)+"\n"))
}

func (s *Server) sendParseError(w http.ResponseWriter, r *http.Request, e *eveurl.Error) int {
	cc := s.ccNeg
	if e.Status == http.StatusBadRequest {
		cc = s.ccError
	}
	return send(w, r, e.Status, headers{contentType: hvTextPlain, cacheControl: cc}, []byte(e.Body))
}

func isTimeout(err error) bool {
	ne, ok := errors.AsType[net.Error](err)
	return ok && ne.Timeout()
}

// clientIP prefers the address Cloudflare saw.
func clientIP(r *http.Request) string {
	if ip := r.Header.Get("CF-Connecting-IP"); ip != "" {
		return ip
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// Close stops the cache's background work.
func (s *Server) Close() {
	s.cache.StopAllGoroutines()
}
