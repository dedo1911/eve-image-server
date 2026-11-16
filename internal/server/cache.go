package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/maypok86/otter/v2"

	"github.com/dedo1911/eve-image-server/internal/eveurl"
	"github.com/dedo1911/eve-image-server/internal/imaging"
	"github.com/dedo1911/eve-image-server/internal/pack"
	"github.com/dedo1911/eve-image-server/internal/upstream"
)

// forever stands in for "never" in otter's expiry and refresh calculators.
const forever = 100 * 365 * 24 * time.Hour

// item is a cached response: an image derived from the pack (resized or
// re-encoded), or an upstream answer in the format the client asked for.
type item struct {
	status       int
	body         []byte
	contentType  string
	etag         string // quoted, ours
	upstreamETag string // as sent by upstream, for revalidation
	maxAge       time.Duration
	fetchedAt    time.Time
	derived      bool
}

func (it *item) stale(now time.Time) bool {
	return !it.derived && it.status == 200 && now.Sub(it.fetchedAt) > it.maxAge
}

// weigh counts the capacity of the body, not its length: the memory kept
// alive is the whole allocation.
func weigh(key string, it *item) uint32 {
	n := len(key) + cap(it.body) + len(it.contentType) + len(it.etag) + len(it.upstreamETag) + 160
	if n > 1<<32-1 {
		return 1<<32 - 1
	}
	return uint32(n)
}

// compact returns b in an allocation of its own size. Encoders and
// io.ReadAll leave spare capacity behind (a downscale reserves the size of
// its source), and a cached item would keep all of it alive.
func compact(b []byte) []byte {
	if cap(b)-len(b) <= len(b)/16 {
		return b
	}
	return bytes.Clone(b)
}

// policy implements otter.ExpiryCalculator and otter.RefreshCalculator.
//
// Derived items never expire and are only evicted by weight. Upstream 200
// answers are refreshed in the background after their max-age and kept
// up to StaleMax, so a slow or failing upstream gets served from memory.
// 400 and 404 answers live for NegativeTTL and are then loaded again.
type policy struct{ cfg *Config }

func (p policy) ttl(it *item) time.Duration {
	switch {
	case it.derived:
		return forever
	case it.status != 200:
		return p.cfg.NegativeTTL
	}
	return max(p.cfg.StaleMax, it.maxAge)
}

func (p policy) refresh(it *item) time.Duration {
	if it.derived || it.status != 200 {
		return forever
	}
	return it.maxAge
}

func (p policy) ExpireAfterCreate(e otter.Entry[string, *item]) time.Duration { return p.ttl(e.Value) }
func (p policy) ExpireAfterUpdate(e otter.Entry[string, *item], _ *item) time.Duration {
	return p.ttl(e.Value)
}
func (p policy) ExpireAfterRead(e otter.Entry[string, *item]) time.Duration { return e.ExpiresAfter() }

func (p policy) RefreshAfterCreate(e otter.Entry[string, *item]) time.Duration {
	return p.refresh(e.Value)
}
func (p policy) RefreshAfterUpdate(e otter.Entry[string, *item], _ *item) time.Duration {
	return p.refresh(e.Value)
}
func (p policy) RefreshAfterReload(e otter.Entry[string, *item], _ *item) time.Duration {
	return p.refresh(e.Value)
}
func (p policy) RefreshAfterReloadFailure(_ otter.Entry[string, *item], _ error) time.Duration {
	return p.cfg.RefreshRetry
}

// otterLogger sends otter's background errors (failed refreshes) to slog
// at debug level: the item stays served and upstream errors already have
// their own metric.
type otterLogger struct{ log *slog.Logger }

func (l otterLogger) Warn(ctx context.Context, msg string, err error) {
	l.log.DebugContext(ctx, "cache: "+msg, "err", err)
}
func (l otterLogger) Error(ctx context.Context, msg string, err error) {
	l.log.DebugContext(ctx, "cache: "+msg, "err", err)
}

func newCache(cfg *Config, log *slog.Logger, rec *cacheStats) (*otter.Cache[string, *item], error) {
	p := policy{cfg: cfg}
	return otter.New(&otter.Options[string, *item]{
		MaximumWeight:     cfg.CacheMaxBytes,
		Weigher:           weigh,
		ExpiryCalculator:  p,
		RefreshCalculator: p,
		StatsRecorder:     rec,
		Logger:            otterLogger{log},
	})
}

// Cache keys. Each kind has its own prefix.
func derivedKey(nativeKey uint64, size int, f pack.Format) string {
	return "r" + strconv.FormatUint(nativeKey, 36) + ":" + strconv.Itoa(size) + ":" + f.String()
}

// upstreamKey names an upstream answer in the format the client asked
// for: the cache holds only what gets served. Lists have no format.
func upstreamKey(req eveurl.Request) string {
	if req.IsList() {
		return "u" + req.UpstreamPath()
	}
	return "u" + req.UpstreamPath() + "|" + req.Format.String()
}

func hashETag(prefix string, body []byte) string {
	sum := sha256.Sum256(body)
	return `"` + prefix + hex.EncodeToString(sum[:8]) + `"`
}

// convertedETag derives the ETag of a re-encoded upstream image from the
// ETag of the original: `"u1234"` becomes `"u1234-webp"`.
func convertedETag(sourceETag string, f pack.Format) string {
	return strings.TrimSuffix(sourceETag, `"`) + "-" + f.String() + `"`
}

// transform runs one resize or re-encode under the CPU semaphore.
func (s *Server) transform(ctx context.Context, kind string, src []byte, srcFmt pack.Format, size int, dst pack.Format) ([]byte, error) {
	select {
	case s.transformSem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-s.transformSem }()
	start := time.Now()
	out, err := imaging.Convert(src, srcFmt, size, dst, s.cfg.Imaging)
	s.m.transformDuration.WithLabelValues(kind).Observe(time.Since(start).Seconds())
	return out, err
}

// derivedLoader resizes and/or re-encodes a pack image. Concurrent
// requests for the same key share one transform.
type derivedLoader struct {
	s      *Server
	idx    int // native entry
	size   int
	format pack.Format
}

func (l *derivedLoader) Load(ctx context.Context, _ string) (*item, error) {
	s := l.s
	e := s.pack.Entries()[l.idx]
	out, err := s.transform(ctx, "pack", s.pack.Data(e), e.Format, l.size, l.format)
	if err != nil {
		s.log.Error("transform failed", "key", eveurl.KeyPath(e.Key), "size", l.size, "format", l.format.String(), "err", err)
		return nil, err
	}
	return &item{
		status:      200,
		body:        compact(out),
		contentType: l.format.ContentType(),
		etag:        s.meta[l.idx].derivedETag(l.size, l.format),
		derived:     true,
	}, nil
}

func (l *derivedLoader) Reload(_ context.Context, _ string, old *item) (*item, error) {
	return old, nil
}

// upstreamLoader fetches from images.evetech.net and keeps the image in
// the format the client asked for. A refresh revalidates with
// If-None-Match, so an unchanged image costs a 304 and no re-encode.
type upstreamLoader struct {
	s   *Server
	req eveurl.Request
	ran atomic.Bool
}

func (l *upstreamLoader) Load(ctx context.Context, _ string) (*item, error) {
	l.ran.Store(true)
	// Detached from the client request, like the fetch: everyone waiting
	// on this key gets the result.
	ctx = context.WithoutCancel(ctx)
	start := time.Now()
	resp, err := l.s.fetch(ctx, l.req, "")
	if err != nil {
		return nil, err
	}
	l.s.logFallback(l.req, resp.Status, time.Since(start))
	return l.s.newUpstreamItem(ctx, l.req, resp), nil
}

func (l *upstreamLoader) Reload(ctx context.Context, _ string, old *item) (*item, error) {
	ctx = context.WithoutCancel(ctx)
	resp, err := l.s.fetch(ctx, l.req, old.upstreamETag)
	if err != nil {
		return nil, err
	}
	if resp.Status == 304 {
		n := *old
		n.fetchedAt = time.Now()
		if resp.MaxAge > 0 {
			n.maxAge = l.s.clampMaxAge(resp.MaxAge)
		}
		return &n, nil
	}
	return l.s.newUpstreamItem(ctx, l.req, resp), nil
}

// fetch calls upstream detached from the client request: a client that
// goes away must not fail the load for every request waiting on it.
func (s *Server) fetch(ctx context.Context, req eveurl.Request, etag string) (*upstream.Response, error) {
	ctx = context.WithoutCancel(ctx)
	start := time.Now()
	resp, err := s.up.Fetch(ctx, req.UpstreamPath(), etag)
	s.m.upstreamDuration.Observe(time.Since(start).Seconds())
	switch {
	case err == nil:
		s.m.upstreamRequests.WithLabelValues(statusLabel(resp.Status)).Inc()
	case errors.Is(err, upstream.ErrBusy):
		s.m.upstreamRequests.WithLabelValues("busy").Inc()
	default:
		s.m.upstreamRequests.WithLabelValues("error").Inc()
	}
	return resp, err
}

func (s *Server) clampMaxAge(d time.Duration) time.Duration {
	if d <= 0 {
		return s.cfg.UpstreamDefaultMaxAge
	}
	return max(d, time.Minute)
}

// newUpstreamItem turns an upstream answer into a cache item. Upstream
// has PNG and JPEG only: an image in another format gets re-encoded here,
// once, and only the result is kept. The ETag stays derived from the bytes
// upstream sent, so it survives a restart or an eviction.
//
// An image that does not decode (upstream sometimes sends truncated JPEGs)
// is kept as upstream sent it: browsers show what is there, as they would
// from upstream, instead of an error.
func (s *Server) newUpstreamItem(ctx context.Context, req eveurl.Request, resp *upstream.Response) *item {
	it := &item{
		status:       resp.Status,
		upstreamETag: resp.ETag,
		fetchedAt:    time.Now(),
	}
	switch resp.Status {
	case 200:
		it.body = resp.Body
		it.contentType = resp.ContentType
		if it.contentType == "" {
			it.contentType = "application/octet-stream"
		}
		it.etag = hashETag("u", resp.Body)
		it.maxAge = s.clampMaxAge(resp.MaxAge)
		if src := imaging.FormatOf(it.contentType); !req.IsList() && src != pack.FormatUnknown && src != req.Format {
			out, err := s.transform(ctx, "upstream", resp.Body, src, 0, req.Format)
			if err == nil {
				it.body = out
				it.contentType = req.Format.ContentType()
				it.etag = convertedETag(it.etag, req.Format)
			} else {
				s.log.Warn("cannot convert upstream image, serving it as upstream sent it",
					"path", req.UpstreamPath(), "format", req.Format.String(), "err", err)
			}
		}
		it.body = compact(it.body)
	case 400:
		it.body = compact(resp.Body)
		it.contentType = textPlain
	}
	return it
}

// logFallback reports a freshly loaded upstream answer. Only a type that
// upstream has and the pack does not is a gap in the dataset: that is a
// warning. Player characters, corporations and alliances are expected to
// come from upstream.
func (s *Server) logFallback(req eveurl.Request, status int, took time.Duration) {
	variation := req.Variation.String()
	if req.IsList() {
		variation = "list"
	}
	if status == 200 && req.Category == eveurl.Types && req.Tenant == eveurl.Tranquility {
		s.m.packMissing.WithLabelValues(variation).Inc()
		s.log.Warn("type image missing from pack, served from upstream",
			"type_id", req.ID, "variation", variation, "size", req.Size,
			"status", status, "upstream_ms", took.Milliseconds())
		return
	}
	s.log.Debug("fetched from upstream",
		"category", req.Category.String(), "id", req.ID, "variation", variation,
		"size", req.Size, "tenant", req.Tenant.String(),
		"status", status, "upstream_ms", took.Milliseconds())
}
