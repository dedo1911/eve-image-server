// Package mirror builds an image pack by downloading every type image and
// the static logos from images.evetech.net.
package mirror

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dedo1911/eve-image-server/internal/eveurl"
	"github.com/dedo1911/eve-image-server/internal/imaging"
	"github.com/dedo1911/eve-image-server/internal/manifest"
	"github.com/dedo1911/eve-image-server/internal/pack"
	"github.com/dedo1911/eve-image-server/internal/sde"
	"github.com/dedo1911/eve-image-server/internal/upstream"
)

// File names inside the output directory.
const (
	PackFile     = "images.pack"
	ManifestFile = "manifest.json"
)

// Config configures a mirror run.
type Config struct {
	Out         string // output directory
	Prev        string // directory of a previous run, may equal Out; empty for none
	Upstream    *upstream.Client
	UpstreamURL string
	SDE         sde.Info

	TypeIDs        []int64 // types to mirror, from types.jsonl
	CorporationIDs []int64 // NPC corporations and factions, whose logos never change

	Concurrency     int // upstream requests in flight
	Attempts        int // tries per request
	Imaging         imaging.Options
	MaxFailureRatio float64 // abort when more requests than this fail
	MaxShrink       float64 // abort when the pack loses more entries than this
	Force           bool    // skip the shrink check
	ProgressEvery   time.Duration
	Log             *slog.Logger
}

// Result summarizes a run.
type Result struct {
	Lists, Images, NotModified, Downloaded, Missing, Kept, Failed int64
	WebPEncoded, WebPReused                                       int64
	Entries                                                       int
	PackBytes                                                     int64
	PackChanged                                                   bool
}

type job struct {
	cat eveurl.Category
	v   eveurl.Variation
	id  uint64
}

func (j job) path() string {
	return eveurl.Request{Category: j.cat, Variation: j.v, ID: j.id}.Path()
}

type native struct {
	j      job
	data   []byte
	format pack.Format
	w, h   int
	etag   string
	webp   []byte // reused from the previous pack, nil to encode
}

type run struct {
	cfg     Config
	log     *slog.Logger
	prev    *prevState
	encoder string

	mu    sync.Mutex
	items []pack.Item
	man   map[string]manifest.Item

	lists, images, notModified, downloaded, missing, kept, failed atomic.Int64
	webpEncoded, webpReused                                       atomic.Int64
	attempted                                                     atomic.Int64
}

// Run mirrors upstream into cfg.Out.
func Run(ctx context.Context, cfg Config) (*Result, error) {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 16
	}
	if cfg.Attempts <= 0 {
		cfg.Attempts = 4
	}
	if cfg.ProgressEvery <= 0 {
		cfg.ProgressEvery = 10 * time.Second
	}
	r := &run{
		cfg:     cfg,
		log:     cfg.Log,
		encoder: EncoderFingerprint(cfg.Imaging),
		man:     map[string]manifest.Item{},
	}
	if err := os.MkdirAll(cfg.Out, 0o755); err != nil {
		return nil, err
	}
	var err error
	if r.prev, err = loadPrev(cfg.Prev, r.encoder, r.log); err != nil {
		return nil, err
	}
	defer r.prev.close()

	start := time.Now()
	stop := r.progress(ctx)
	defer stop()

	jobs := r.fetchLists(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, id := range cfg.CorporationIDs {
		jobs = append(jobs, job{eveurl.Corporations, eveurl.Logo, uint64(id)})
	}
	jobs = append(jobs,
		job{eveurl.Alliances, eveurl.Logo, 1},
		job{eveurl.Corporations, eveurl.Logo, 1},
		job{eveurl.Characters, eveurl.Portrait, 1},
	)
	slices.SortFunc(jobs, func(a, b job) int {
		return compareKeys(eveurl.Key(a.cat, a.v, 0, a.id), eveurl.Key(b.cat, b.v, 0, b.id))
	})
	jobs = slices.Compact(jobs)
	r.fetchImages(ctx, jobs)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	res := r.result()
	r.log.Info("download finished", "took", time.Since(start).Round(time.Second).String(),
		"lists", res.Lists, "images", res.Images, "downloaded", res.Downloaded,
		"not_modified", res.NotModified, "missing", res.Missing, "kept_previous", res.Kept,
		"failed", res.Failed, "webp_encoded", res.WebPEncoded, "webp_reused", res.WebPReused)

	if att := r.attempted.Load(); att > 0 {
		if ratio := float64(res.Failed) / float64(att); ratio > cfg.MaxFailureRatio {
			return res, fmt.Errorf("mirror: %d of %d requests failed (%.2f%% > %.2f%%), not writing the pack",
				res.Failed, att, 100*ratio, 100*cfg.MaxFailureRatio)
		}
	}
	if r.prev != nil && !cfg.Force {
		before := r.prev.pack.Len()
		if limit := float64(before) * (1 - cfg.MaxShrink); float64(len(r.items)) < limit {
			return res, fmt.Errorf("mirror: pack would shrink from %d to %d entries, more than %.0f%%; use -force if that is expected",
				before, len(r.items), 100*cfg.MaxShrink)
		}
	}

	packPath := filepath.Join(cfg.Out, PackFile)
	changed, sum, err := pack.WriteFile(packPath, r.items)
	if err != nil {
		return res, err
	}
	st, err := os.Stat(packPath)
	if err != nil {
		return res, err
	}
	res.Entries, res.PackBytes, res.PackChanged = len(r.items), st.Size(), changed

	m := &manifest.Manifest{
		Version:        manifest.Version,
		SDEBuild:       cfg.SDE.BuildNumber,
		SDERelease:     cfg.SDE.Release,
		SDEReleaseDate: cfg.SDE.ReleaseDate,
		GeneratedAt:    time.Now().UTC().Truncate(time.Second),
		Upstream:       cfg.UpstreamURL,
		Encoder:        r.encoder,
		PackSHA256:     hex.EncodeToString(sum[:]),
		PackBytes:      st.Size(),
		Entries:        len(r.items),
		Items:          r.man,
	}
	if err := m.Save(filepath.Join(cfg.Out, ManifestFile)); err != nil {
		return res, err
	}
	r.log.Info("pack written", "path", packPath, "entries", res.Entries, "bytes", res.PackBytes, "changed", changed)
	return res, nil
}

func compareKeys(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func (r *run) result() *Result {
	return &Result{
		Lists: r.lists.Load(), Images: r.images.Load(), NotModified: r.notModified.Load(),
		Downloaded: r.downloaded.Load(), Missing: r.missing.Load(), Kept: r.kept.Load(),
		Failed: r.failed.Load(), WebPEncoded: r.webpEncoded.Load(), WebPReused: r.webpReused.Load(),
	}
}

func (r *run) progress(ctx context.Context) func() {
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(r.cfg.ProgressEvery)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				r.log.Info("progress", "requests", r.attempted.Load(), "lists", r.lists.Load(),
					"images", r.images.Load(), "not_modified", r.notModified.Load(),
					"failed", r.failed.Load(), "webp_encoded", r.webpEncoded.Load())
			case <-done:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	return func() { close(done) }
}

func (r *run) add(path string, mi manifest.Item, items ...pack.Item) {
	r.mu.Lock()
	r.items = append(r.items, items...)
	r.man[path] = mi
	r.mu.Unlock()
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// fetchLists downloads the variation list of every type and returns the
// image jobs they describe.
func (r *run) fetchLists(ctx context.Context) []job {
	ids := make(chan int64)
	var mu sync.Mutex
	var jobs []job
	unknown := map[string]bool{}
	var wg sync.WaitGroup
	for range r.cfg.Concurrency {
		wg.Go(func() {
			for id := range ids {
				body, vars := r.fetchList(ctx, uint64(id))
				if body == nil {
					continue
				}
				var js []job
				for _, name := range vars {
					v, ok := eveurl.ParseVariation(name)
					if !ok || !eveurl.Types.Allowed(v) {
						mu.Lock()
						if !unknown[name] {
							unknown[name] = true
							r.log.Warn("unknown type variation, skipped", "variation", name, "type_id", id)
						}
						mu.Unlock()
						continue
					}
					js = append(js, job{eveurl.Types, v, uint64(id)})
				}
				mu.Lock()
				jobs = append(jobs, js...)
				mu.Unlock()
			}
		})
	}
	for _, id := range r.cfg.TypeIDs {
		select {
		case ids <- id:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
	}
	close(ids)
	wg.Wait()
	return jobs
}

func (r *run) fetchList(ctx context.Context, id uint64) ([]byte, []string) {
	path := eveurl.Request{Category: eveurl.Types, ID: id}.Path()
	key := eveurl.Key(eveurl.Types, eveurl.VariationNone, pack.FormatJSON, id)
	r.attempted.Add(1)
	resp, err := r.cfg.Upstream.FetchRetry(ctx, path, "", r.cfg.Attempts)
	var body []byte
	switch {
	case err != nil:
		if ctx.Err() != nil {
			return nil, nil
		}
		prev, ok := r.prev.data(key)
		if !ok {
			r.failed.Add(1)
			r.log.Warn("variation list failed", "type_id", id, "err", err)
			return nil, nil
		}
		r.kept.Add(1)
		r.log.Warn("variation list failed, keeping the previous one", "type_id", id, "err", err)
		body = prev
	case resp.Status == 200:
		body = resp.Body
	default: // 404: the type has no images
		return nil, nil
	}
	var names []string
	if err := json.Unmarshal(body, &names); err != nil {
		r.failed.Add(1)
		r.log.Warn("bad variation list", "type_id", id, "err", err)
		return nil, nil
	}
	r.lists.Add(1)
	r.add(path, manifest.Item{SHA256: sha(body)}, pack.Item{Key: key, Data: body, Format: pack.FormatJSON})
	return body, names
}

// fetchImages downloads every job and encodes the WebP copies. Downloads
// and encodes run in separate pools: one waits on the network, the other
// on the CPU.
func (r *run) fetchImages(ctx context.Context, jobs []job) {
	in := make(chan job)
	enc := make(chan native, r.cfg.Concurrency)
	var fetchers, encoders sync.WaitGroup
	for range r.cfg.Concurrency {
		fetchers.Go(func() {
			for j := range in {
				if n, ok := r.fetchImage(ctx, j); ok {
					enc <- n
				}
			}
		})
	}
	for range runtime.GOMAXPROCS(0) {
		encoders.Go(func() {
			for n := range enc {
				r.store(n)
			}
		})
	}
	for _, j := range jobs {
		select {
		case in <- j:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
	}
	close(in)
	fetchers.Wait()
	close(enc)
	encoders.Wait()
}

func (r *run) fetchImage(ctx context.Context, j job) (native, bool) {
	path := j.path()
	prevEntry, prevData, havePrev := r.prev.native(j)
	etag := ""
	if havePrev {
		etag = r.prev.etag(path)
	}
	r.attempted.Add(1)
	resp, err := r.cfg.Upstream.FetchRetry(ctx, path, etag, r.cfg.Attempts)

	reusePrev := func() native {
		n := native{j: j, data: prevData, format: prevEntry.Format, w: int(prevEntry.Width), h: int(prevEntry.Height), etag: etag}
		n.webp, _ = r.prev.webp(j)
		return n
	}
	switch {
	case err != nil:
		if ctx.Err() != nil {
			return native{}, false
		}
		if havePrev {
			r.kept.Add(1)
			r.log.Warn("image failed, keeping the previous one", "path", path, "err", err)
			return reusePrev(), true
		}
		r.failed.Add(1)
		r.log.Warn("image failed", "path", path, "err", err)
		return native{}, false
	case resp.Status == 304 && havePrev:
		r.notModified.Add(1)
		n := reusePrev()
		if resp.ETag != "" {
			n.etag = resp.ETag
		}
		return n, true
	case resp.Status == 200:
		f, w, h, err := imaging.Inspect(resp.Body)
		if err != nil || (f != pack.FormatPNG && f != pack.FormatJPEG) {
			r.failed.Add(1)
			r.log.Warn("upstream sent something that is not a PNG or JPEG", "path", path, "format", f.String(), "err", err)
			return native{}, false
		}
		if w > 1<<16-1 || h > 1<<16-1 {
			r.failed.Add(1)
			r.log.Warn("image too large", "path", path, "width", w, "height", h)
			return native{}, false
		}
		r.downloaded.Add(1)
		return native{j: j, data: resp.Body, format: f, w: w, h: h, etag: resp.ETag}, true
	default:
		// Listed but not there (404), or rejected (400).
		r.missing.Add(1)
		r.log.Debug("listed image not available upstream", "path", path, "status", resp.Status)
		return native{}, false
	}
}

func (r *run) store(n native) {
	items := []pack.Item{{
		Key:    eveurl.Key(n.j.cat, n.j.v, n.format, n.j.id),
		Data:   n.data,
		Width:  uint16(n.w),
		Height: uint16(n.h),
		Format: n.format,
	}}
	wp := n.webp
	if wp != nil {
		r.webpReused.Add(1)
	} else {
		var err error
		wp, err = imaging.Convert(n.data, n.format, 0, pack.FormatWEBP, r.cfg.Imaging)
		if err != nil {
			// The server can still encode it on demand.
			r.log.Warn("webp encode failed", "path", n.j.path(), "err", err)
		} else {
			r.webpEncoded.Add(1)
		}
	}
	if wp != nil {
		items = append(items, pack.Item{
			Key:    eveurl.Key(n.j.cat, n.j.v, pack.FormatWEBP, n.j.id),
			Data:   wp,
			Width:  uint16(n.w),
			Height: uint16(n.h),
			Format: pack.FormatWEBP,
		})
	}
	r.images.Add(1)
	r.add(n.j.path(), manifest.Item{ETag: n.etag, SHA256: sha(n.data)}, items...)
}

// EncoderFingerprint identifies the WebP output. A pack built with another
// fingerprint gets all its WebP copies encoded again.
func EncoderFingerprint(o imaging.Options) string {
	ver := "unknown"
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, d := range bi.Deps {
			if d.Path == "github.com/gen2brain/webp" {
				ver = d.Version
				if d.Replace != nil {
					ver = d.Replace.Version
				}
			}
		}
	}
	q, m := o.WebPQuality, o.WebPMethod
	if q == 0 {
		q = imaging.DefaultWebPQuality
	}
	return fmt.Sprintf("gen2brain/webp@%s lossless(png) lossy(jpeg) q=%d method=%d", ver, q, m)
}

// prevState is the pack of a previous run, used for If-None-Match and to
// reuse unchanged images and their WebP copies.
type prevState struct {
	pack      *pack.Pack
	man       *manifest.Manifest
	reuseWebP bool
}

func loadPrev(dir, encoder string, log *slog.Logger) (*prevState, error) {
	if dir == "" {
		return nil, nil
	}
	p, err := pack.Open(filepath.Join(dir, PackFile))
	if errors.Is(err, os.ErrNotExist) {
		log.Info("no previous pack, downloading everything", "dir", dir)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	m, err := manifest.Load(filepath.Join(dir, ManifestFile))
	if err != nil {
		p.Close()
		log.Warn("previous pack has no readable manifest, downloading everything", "err", err)
		return nil, nil
	}
	ps := &prevState{pack: p, man: m, reuseWebP: m.Encoder == encoder}
	if !ps.reuseWebP {
		log.Info("WebP settings changed, encoding every image again", "previous", m.Encoder, "now", encoder)
	}
	log.Info("previous pack loaded", "entries", p.Len(), "sde_release", m.SDERelease, "sde_build", m.SDEBuild, "generated_at", m.GeneratedAt)
	return ps, nil
}

func (p *prevState) close() {
	if p != nil {
		p.pack.Close()
	}
}

func (p *prevState) data(key uint64) ([]byte, bool) {
	if p == nil {
		return nil, false
	}
	e, ok := p.pack.Lookup(key)
	if !ok {
		return nil, false
	}
	return p.pack.Data(e), true
}

func (p *prevState) native(j job) (pack.Entry, []byte, bool) {
	if p == nil {
		return pack.Entry{}, nil, false
	}
	for _, f := range []pack.Format{pack.FormatPNG, pack.FormatJPEG} {
		if e, ok := p.pack.Lookup(eveurl.Key(j.cat, j.v, f, j.id)); ok {
			return e, p.pack.Data(e), true
		}
	}
	return pack.Entry{}, nil, false
}

func (p *prevState) webp(j job) ([]byte, bool) {
	if p == nil || !p.reuseWebP {
		return nil, false
	}
	return p.data(eveurl.Key(j.cat, j.v, pack.FormatWEBP, j.id))
}

func (p *prevState) etag(path string) string {
	if p == nil {
		return ""
	}
	return p.man.Items[path].ETag
}
