// Command eve-image-server serves images.evetech.net compatible URLs from
// a local pack, with an in-memory cache and fallback to upstream.
//
// Every flag can also be set with the environment variable shown in its
// help text; flags win over the environment.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/dedo1911/eve-image-server/internal/config"
	"github.com/dedo1911/eve-image-server/internal/imaging"
	"github.com/dedo1911/eve-image-server/internal/manifest"
	"github.com/dedo1911/eve-image-server/internal/pack"
	"github.com/dedo1911/eve-image-server/internal/server"
	"github.com/dedo1911/eve-image-server/internal/upstream"
)

var version = "dev"

func main() {
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	env := &config.Env{}
	var (
		listen        = flag.String("listen", env.String("LISTEN_ADDR", ":8080"), "image server address (LISTEN_ADDR)")
		admin         = flag.String("admin", env.String("ADMIN_ADDR", ":9090"), "health and metrics address, keep it out of the tunnel (ADMIN_ADDR)")
		packPath      = flag.String("pack", env.String("PACK_PATH", "/data/images.pack"), "image pack (PACK_PATH)")
		manifestPath  = flag.String("manifest", env.String("MANIFEST_PATH", ""), "pack manifest, default manifest.json next to the pack (MANIFEST_PATH)")
		upstreamURL   = flag.String("upstream", env.String("UPSTREAM_URL", upstream.DefaultBaseURL), "upstream image server (UPSTREAM_URL)")
		upTimeout     = flag.Duration("upstream-timeout", env.Duration("UPSTREAM_TIMEOUT", 10*time.Second), "upstream request timeout (UPSTREAM_TIMEOUT)")
		upConc        = flag.Int("upstream-max-concurrency", env.Int("UPSTREAM_MAX_CONCURRENCY", 64), "upstream requests in flight (UPSTREAM_MAX_CONCURRENCY)")
		userAgent     = flag.String("user-agent", env.String("USER_AGENT", "eve-image-server/"+version), "User-Agent sent upstream (USER_AGENT)")
		cacheMax      = flag.String("cache-max-bytes", env.String("CACHE_MAX_BYTES", "512MiB"), "in-memory cache budget (CACHE_MAX_BYTES)")
		staleMax      = flag.Duration("stale-max", env.Duration("STALE_MAX", 24*time.Hour), "serve upstream answers this long past max-age when upstream fails (STALE_MAX)")
		negativeTTL   = flag.Duration("negative-ttl", env.Duration("NEGATIVE_TTL", time.Hour), "cache time for 404 answers (NEGATIVE_TTL)")
		packMaxAge    = flag.Duration("pack-max-age", env.Duration("PACK_MAX_AGE", 24*time.Hour), "Cache-Control max-age for pack images (PACK_MAX_AGE)")
		transforms    = flag.Int("transform-concurrency", env.Int("TRANSFORM_CONCURRENCY", 0), "resizes and re-encodes at once, 0 = GOMAXPROCS (TRANSFORM_CONCURRENCY)")
		webpQuality   = flag.Int("webp-quality", env.Int("WEBP_QUALITY", imaging.DefaultWebPQuality), "lossy WebP quality for photos (WEBP_QUALITY)")
		webpMethod    = flag.Int("webp-method", env.Int("WEBP_METHOD", server.DefaultRuntimeWebPMethod), "WebP effort 0-6 for images encoded at request time (WEBP_METHOD)")
		jpegQuality   = flag.Int("jpeg-quality", env.Int("JPEG_QUALITY", imaging.DefaultJPEGQuality), "JPEG quality for re-encoded images (JPEG_QUALITY)")
		logLevel      = flag.String("log-level", env.String("LOG_LEVEL", "info"), "debug, info, warn or error (LOG_LEVEL)")
		shutdownDelay = flag.Duration("shutdown-delay", env.Duration("SHUTDOWN_DELAY", 5*time.Second), "wait after SIGTERM before closing listeners (SHUTDOWN_DELAY)")
		showVersion   = flag.Bool("version", false, "print version and exit")
	)
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return nil
	}
	if env.Err != nil {
		return env.Err
	}
	cacheBytes, err := config.ParseBytes(*cacheMax)
	if err != nil {
		return fmt.Errorf("cache-max-bytes: %w", err)
	}

	var level slog.Level
	if err := level.UnmarshalText([]byte(*logLevel)); err != nil {
		return fmt.Errorf("log-level: %w", err)
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(log)

	memLimit, memSource := config.SetMemoryLimit()
	log.Info("memory limit", "go_limit_bytes", memLimit, "source", memSource, "cache_max_bytes", cacheBytes)
	// The cache is live heap. Past half the limit the collector runs more
	// and more often to stay under it.
	if memSource != "" && cacheBytes > uint64(memLimit)/2 {
		log.Warn("cache budget is more than half the Go memory limit: raise the container memory limit or lower CACHE_MAX_BYTES",
			"go_limit_bytes", memLimit, "cache_max_bytes", cacheBytes)
	}

	start := time.Now()
	p, err := pack.Open(*packPath)
	if err != nil {
		return err
	}
	defer p.Close()

	if *manifestPath == "" {
		*manifestPath = filepath.Join(filepath.Dir(*packPath), "manifest.json")
	}
	sdeBuild, sdeRelease, generated := "unknown", "", ""
	if m, err := manifest.Load(*manifestPath); err == nil {
		sdeBuild = strconv.FormatInt(m.SDEBuild, 10)
		sdeRelease = m.SDERelease
		generated = m.GeneratedAt.Format(time.RFC3339)
	} else {
		log.Warn("no pack manifest", "path", *manifestPath, "err", err)
	}

	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))

	srv, err := server.New(server.Options{
		Config: server.Config{
			PackMaxAge:           *packMaxAge,
			NegativeTTL:          *negativeTTL,
			StaleMax:             *staleMax,
			CacheMaxBytes:        cacheBytes,
			TransformConcurrency: *transforms,
			Imaging: imaging.Options{
				WebPQuality: *webpQuality,
				WebPMethod:  *webpMethod,
				JPEGQuality: *jpegQuality,
			},
		},
		Pack: p,
		Upstream: upstream.New(upstream.Config{
			BaseURL:        *upstreamURL,
			Timeout:        *upTimeout,
			MaxConcurrency: *upConc,
			UserAgent:      *userAgent,
		}),
		Logger:   log,
		Registry: reg,
		SDEBuild: sdeBuild,
	})
	if err != nil {
		return err
	}
	defer srv.Close()

	log.Info("pack loaded",
		"path", *packPath, "entries", p.Len(), "bytes", p.FileSize(),
		"sde_release", sdeRelease, "sde_build", sdeBuild, "generated_at", generated,
		"took_ms", time.Since(start).Milliseconds(), "version", version)

	var ready atomic.Bool
	adminMux := http.NewServeMux()
	adminMux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("ok\n"))
	})
	adminMux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !ready.Load() {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte("ok\n"))
	})
	adminMux.Handle("GET /metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))

	public := &http.Server{
		Addr:              *listen,
		Handler:           srv,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelDebug),
	}
	adminSrv := &http.Server{
		Addr:              *admin,
		Handler:           adminMux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	// Bind both ports before reporting anything: a port in use must fail
	// the start, not show up later as a background error.
	publicLn, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	adminLn, err := net.Listen("tcp", *admin)
	if err != nil {
		publicLn.Close()
		return err
	}
	errc := make(chan error, 2)
	go func() { errc <- serve(public, publicLn) }()
	go func() { errc <- serve(adminSrv, adminLn) }()
	ready.Store(true)
	log.Info("listening", "addr", publicLn.Addr().String(), "admin", adminLn.Addr().String())

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	select {
	case err := <-errc:
		return err
	case s := <-sig:
		log.Info("shutting down", "signal", s.String())
	}

	// Fail readiness first so Kubernetes stops sending traffic, then drain.
	ready.Store(false)
	time.Sleep(*shutdownDelay)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err = public.Shutdown(ctx)
	adminSrv.Shutdown(ctx)
	return err
}

func serve(s *http.Server, ln net.Listener) error {
	if err := s.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
