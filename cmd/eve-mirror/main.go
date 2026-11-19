// Command eve-mirror builds the image pack the server embeds: it reads
// the type ids from CCP's SDE API (sde.evetech.net), downloads every type image and the static
// NPC logos from images.evetech.net, encodes a WebP copy of each and
// writes images.pack plus manifest.json.
//
// With -prev it revalidates every image with If-None-Match, so a refresh
// after a patch only downloads what changed.
//
// Build it with -tags nodynamic, so WebP output never depends on a system
// libwebp and repeated runs produce the same pack.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dedo1911/eve-image-server/internal/imaging"
	"github.com/dedo1911/eve-image-server/internal/manifest"
	"github.com/dedo1911/eve-image-server/internal/mirror"
	"github.com/dedo1911/eve-image-server/internal/sde"
	"github.com/dedo1911/eve-image-server/internal/upstream"
)

var version = "dev"

func main() {
	if err := run(); err != nil {
		slog.Error("mirror failed", "err", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		out         = flag.String("out", "data", "output directory")
		prev        = flag.String("prev", "", "directory of a previous run to revalidate against (may equal -out)")
		sdeURL      = flag.String("sde-url", sde.DefaultBaseURL, "SDE API releases of the tenant")
		sdeRelease  = flag.String("sde-release", "", "SDE release to read, such as 20261118T112246Z; default the latest (the API keeps only the current and the previous one)")
		types       = flag.String("types", "", "comma separated type ids instead of the SDE (for samples)")
		corps       = flag.String("corporations", "", "comma separated corporation ids instead of the SDE NPC corporations and factions")
		upstreamURL = flag.String("upstream", upstream.DefaultBaseURL, "upstream image server")
		concurrency = flag.Int("concurrency", 16, "upstream requests in flight")
		userAgent   = flag.String("user-agent", "eve-image-server-mirror/"+version, "User-Agent sent upstream; add a contact if you can")
		quality     = flag.Int("webp-quality", imaging.DefaultWebPQuality, "lossy WebP quality for JPEG originals")
		method      = flag.Int("webp-method", imaging.DefaultWebPMethod, "WebP effort 0-6")
		maxFail     = flag.Float64("max-failures", 0.01, "abort if more than this fraction of requests fail")
		maxShrink   = flag.Float64("max-shrink", 0.05, "abort if the pack loses more than this fraction of entries")
		force       = flag.Bool("force", false, "write the pack even if it shrinks")
		check       = flag.Bool("check", false, "only compare the SDE release of -out with the latest one")
		allowSysLib = flag.Bool("allow-system-libwebp", false, "allow the system libwebp (output then depends on its version)")
		verbose     = flag.Bool("v", false, "debug logging")
	)
	flag.Parse()

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(log)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	sc := &sde.Client{
		HTTP:      &http.Client{Timeout: 10 * time.Minute},
		UserAgent: *userAgent,
		BaseURL:   *sdeURL,
	}

	if *check {
		return checkRelease(ctx, sc, *out)
	}
	if imaging.WebPSystemLibrary() && !*allowSysLib {
		return errors.New("the WebP encoder is using the system libwebp: build with -tags nodynamic (task mirror does) or pass -allow-system-libwebp")
	}

	typeIDs, err := parseIDs(*types)
	if err != nil {
		return fmt.Errorf("-types: %w", err)
	}
	corpIDs, err := parseIDs(*corps)
	if err != nil {
		return fmt.Errorf("-corporations: %w", err)
	}

	var info sde.Info
	if len(typeIDs) == 0 && len(corpIDs) == 0 {
		info, typeIDs, corpIDs, err = readSDE(ctx, sc, *sdeRelease)
		if err != nil {
			return err
		}
	} else {
		log.Info("sample run: ids from flags, SDE not read", "types", len(typeIDs), "corporations", len(corpIDs))
	}

	opts := imaging.Options{WebPQuality: *quality, WebPMethod: *method}
	log.Info("starting mirror", "types", len(typeIDs), "corporations", len(corpIDs),
		"sde_release", info.Release, "sde_build", info.BuildNumber, "concurrency", *concurrency, "encoder", mirror.EncoderFingerprint(opts))
	res, err := mirror.Run(ctx, mirror.Config{
		Out:  *out,
		Prev: *prev,
		Upstream: upstream.New(upstream.Config{
			BaseURL:        *upstreamURL,
			Timeout:        30 * time.Second,
			MaxConcurrency: *concurrency,
			UserAgent:      *userAgent,
		}),
		UpstreamURL:     *upstreamURL,
		SDE:             info,
		TypeIDs:         typeIDs,
		CorporationIDs:  corpIDs,
		Concurrency:     *concurrency,
		Imaging:         opts,
		MaxFailureRatio: *maxFail,
		MaxShrink:       *maxShrink,
		Force:           *force,
		Log:             log,
	})
	if err != nil {
		return err
	}
	log.Info("done", "entries", res.Entries, "pack_mb", res.PackBytes>>20, "pack_changed", res.PackChanged)
	return nil
}

func readSDE(ctx context.Context, sc *sde.Client, release string) (sde.Info, []int64, []int64, error) {
	r, err := sc.Release(ctx, release)
	if err != nil {
		return sde.Info{}, nil, nil, err
	}
	slog.Info("reading SDE", "release", r.Release, "build", r.BuildNumber, "released", r.ReleaseDate)
	types, err := sc.IDs(ctx, r, "types")
	if err != nil {
		return r.Info, nil, nil, err
	}
	npc, err := sc.IDs(ctx, r, "npcCorporations")
	if err != nil {
		return r.Info, nil, nil, err
	}
	factions, err := sc.IDs(ctx, r, "factions")
	if err != nil {
		return r.Info, nil, nil, err
	}
	slog.Info("SDE read", "release", r.Release, "types", len(types),
		"npc_corporations", len(npc), "factions", len(factions))
	return r.Info, types, append(npc, factions...), nil
}

// checkRelease compares the release of the pack in dir with the latest.
// Packs mirrored from the old zip export record only a build number.
func checkRelease(ctx context.Context, sc *sde.Client, dir string) error {
	latest, err := sc.Release(ctx, "")
	if err != nil {
		return err
	}
	have := "none"
	m, err := manifest.Load(filepath.Join(dir, mirror.ManifestFile))
	if err == nil {
		have = m.SDERelease
		if have == "" {
			have = "unknown release"
		}
		have += fmt.Sprintf(" (build %d, generated %s, %d entries, %d MB)",
			m.SDEBuild, m.GeneratedAt.Format(time.RFC3339), m.Entries, m.PackBytes>>20)
	}
	fmt.Printf("pack:   %s\n", have)
	fmt.Printf("latest: %s (build %d, released %s)\n", latest.Release, latest.BuildNumber, latest.ReleaseDate)
	switch {
	case m != nil && m.SDERelease == latest.Release:
		fmt.Println("up to date")
	case m != nil && m.SDERelease == "" && m.SDEBuild == latest.BuildNumber:
		fmt.Println("same build, but the manifest names no release: run task mirror to record it")
	default:
		fmt.Println("a newer SDE exists: run task mirror")
	}
	return nil
}

func parseIDs(s string) ([]int64, error) {
	var ids []int64
	for f := range strings.SplitSeq(s, ",") {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		id, err := strconv.ParseInt(f, 10, 64)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("bad id %q", f)
		}
		ids = append(ids, id)
	}
	return ids, nil
}
