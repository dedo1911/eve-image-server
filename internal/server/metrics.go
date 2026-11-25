package server

import (
	"strconv"
	"sync/atomic"
	"time"

	"github.com/maypok86/otter/v2/stats"
	"github.com/prometheus/client_golang/prometheus"
)

type metrics struct {
	requests          *prometheus.CounterVec
	imageRequests     *prometheus.CounterVec
	requestDuration   *prometheus.HistogramVec
	upstreamRequests  *prometheus.CounterVec
	upstreamDuration  prometheus.Histogram
	transformDuration *prometheus.HistogramVec
	packMissing       *prometheus.CounterVec
}

func newMetrics(reg prometheus.Registerer) *metrics {
	m := &metrics{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "eveimg_requests_total",
			Help: "Image requests by category, source (pack, derived, upstream, cached, stale, invalid, error, index, health, preflight) and status code.",
		}, []string{"category", "source", "code"}),
		imageRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "eveimg_image_requests_total",
			Help: "Valid image requests by category, variation, requested size (original when the request has none) and output format. Variation lists are not counted.",
		}, []string{"category", "variation", "size", "format"}),
		requestDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "eveimg_request_duration_seconds",
			Help:    "Time to serve a request, by source.",
			Buckets: []float64{.0001, .0005, .001, .005, .01, .05, .1, .25, .5, 1, 2.5, 5, 10},
		}, []string{"source"}),
		upstreamRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "eveimg_upstream_requests_total",
			Help: "Requests to images.evetech.net by result (status code, error, busy).",
		}, []string{"result"}),
		upstreamDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "eveimg_upstream_request_duration_seconds",
			Help:    "Latency of requests to images.evetech.net.",
			Buckets: []float64{.025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30},
		}),
		transformDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "eveimg_transform_duration_seconds",
			Help:    "Time spent resizing or re-encoding an image, by origin (pack or upstream).",
			Buckets: []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5},
		}, []string{"origin"}),
		packMissing: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "eveimg_pack_missing_total",
			Help: "Type images that upstream has and the pack does not, counted when first loaded into the cache.",
		}, []string{"variation"}),
	}
	reg.MustRegister(m.requests, m.imageRequests, m.requestDuration, m.upstreamRequests, m.upstreamDuration, m.transformDuration, m.packMissing)
	return m
}

func (s *Server) registerGauges(reg prometheus.Registerer, sdeBuild string) {
	reg.MustRegister(
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "eveimg_cache_weighted_bytes",
			Help: "Approximate bytes held by the in-memory cache.",
		}, func() float64 { return float64(s.cache.WeightedSize()) }),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "eveimg_cache_entries",
			Help: "Entries in the in-memory cache.",
		}, func() float64 { return float64(s.cache.EstimatedSize()) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "eveimg_cache_hits_total",
			Help: "In-memory cache hits.",
		}, func() float64 { return float64(s.cacheStats.hits.Load()) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "eveimg_cache_misses_total",
			Help: "In-memory cache misses.",
		}, func() float64 { return float64(s.cacheStats.misses.Load()) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "eveimg_cache_evictions_total",
			Help: "In-memory cache evictions.",
		}, func() float64 { return float64(s.cacheStats.evictions.Load()) }),
	)
	size := prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "eveimg_pack_bytes",
		Help: "Size of the image pack file.",
	})
	size.Set(float64(s.pack.FileSize()))
	info := prometheus.NewGauge(prometheus.GaugeOpts{
		Name:        "eveimg_pack_info",
		Help:        "Pack metadata, value is the number of entries.",
		ConstLabels: prometheus.Labels{"sde_build": sdeBuild},
	})
	info.Set(float64(s.pack.Len()))
	reg.MustRegister(size, info)
}

// cacheStats is a minimal otter stats.Recorder backed by atomics.
type cacheStats struct {
	hits, misses, evictions atomic.Uint64
}

var _ stats.Recorder = (*cacheStats)(nil)

func (c *cacheStats) RecordHits(n int)                { c.hits.Add(uint64(n)) }
func (c *cacheStats) RecordMisses(n int)              { c.misses.Add(uint64(n)) }
func (c *cacheStats) RecordEviction(uint32)           { c.evictions.Add(1) }
func (c *cacheStats) RecordLoadSuccess(time.Duration) {}
func (c *cacheStats) RecordLoadFailure(time.Duration) {}

func statusLabel(code int) string {
	switch code {
	case 200:
		return "200"
	case 304:
		return "304"
	case 400:
		return "400"
	case 404:
		return "404"
	case 502:
		return "502"
	case 503:
		return "503"
	case 504:
		return "504"
	}
	return strconv.Itoa(code)
}

// sizeLabel names a requested size: "original" when the request has none.
// Parse admits only the sizes upstream does, so the label stays bounded.
func sizeLabel(size int) string {
	if size == 0 {
		return "original"
	}
	return strconv.Itoa(size)
}
