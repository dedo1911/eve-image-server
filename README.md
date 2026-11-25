# eve-image-server

A local mirror of [images.evetech.net](https://images.evetech.net) for
running inside Kubernetes behind a cloudflared tunnel. Every EVE type image
lives in a pack baked into the container image, so the hot path never
leaves the pod. Player portraits and logos, and anything the pack lacks,
come from upstream through an in-memory cache.

Written in Go. The pack is memory mapped, lookups are a map access, and
resized or re-encoded images are computed once and cached.

## URLs

The URL scheme is upstream's, plus one parameter:

```
/{alliances|corporations|characters|types}/{id}/{variation}?size=&tenant=&format=
/{category}/{id}                       JSON list of variations
```

- `format` is `webp` (default), `png` or `jpeg`. Upstream always sends PNG,
  except renders and portraits, which are JPEG. Ask for that format to get
  upstream's exact bytes at the original size: `/types/34/icon?format=png`,
  `/types/22456/render?format=jpeg`.
- WebP is lossless for PNG originals (icons, blueprints, logos) and lossy at
  quality 85 for JPEG originals (renders, portraits). A JPEG made from a
  transparent PNG is flattened over black.
- `size` takes the same values as upstream (32 to 1024, powers of two).
  Upscaling uses nearest neighbor, which is what upstream does: upscaled
  icons are pixel-identical to upstream's. Downscaling uses Catmull-Rom.
- Type variations are `icon`, `render`, `bp`, `bpc`, `relic` and
  `reaction`. Upstream serves the last one for reaction formulas
  (`/types/16868/reaction`) but its documentation does not list it.
- `tenant=singularity` always goes to upstream.
- Errors use upstream's status codes and bodies (`bad size`, `bad tenant`,
  `bad category or variation`, ...), plus `400 bad format`.

Defaulting to WebP is the one deliberate break from upstream. Every
current browser and Discord decode WebP. A client that saves files as
`.png` or decodes with a PNG-only library must add `format=png` (or
`jpeg`).

## Where images come from

`data/images.pack` is built by `eve-mirror` from the live service, not
from the deprecated Image Export Collection (frozen in March 2023,
without separate bp/bpc/relic images). The mirror reads every type id
from the `types` table of CCP's SDE API (`sde.evetech.net`), asks
upstream which variations each type has, and downloads them at original
size. It also takes the NPC corporation and faction logos, which never
change, and the id 1 default logos and portrait. Each image is stored as
upstream sends it, plus a WebP copy encoded offline. The JSON variation
lists are stored too.

Everything else is fetched from upstream on first request and kept in
memory:

- the cache is bounded in bytes (`CACHE_MAX_BYTES`) and evicts by
  frequency and recency;
- an image is re-encoded once, when it arrives, and the cache keeps only
  the format the client asked for; an image that does not decode
  (upstream sometimes sends truncated JPEGs) is kept and served as
  upstream sent it;
- an answer stays fresh for upstream's `max-age` (one hour), then the next
  request triggers a background refresh with `If-None-Match` while the
  cached copy is served;
- if upstream is slow or down, the cached copy keeps being served for up
  to `STALE_MAX`;
- concurrent requests for the same image share one upstream call;
- 404s are cached for `NEGATIVE_TTL`.

A type image that upstream has and the pack does not is a gap in the
dataset. It is logged once per format, when it enters the cache, as
`WARN type image missing from pack, served from upstream` with the type
id, and counted in `eveimg_pack_missing_total`. Player characters,
corporations and alliances come from upstream by design and are logged
at debug level.

## Workflow

Everything goes through [Task](https://taskfile.dev). Builds run on your
machine and push to `git.dedo1911.xyz/vip/eve-image-server`, so the build
cache and the dataset stay local.

```sh
task mirror:check      # SDE release in data/ vs the latest on sde.evetech.net
task mirror            # build or refresh data/ (incremental after the first run)
task                   # build linux/amd64, push :latest and :<commit>-<pack>-sde<release>
task TAG=v1.2.0        # same, with another tag instead of the default one
task build             # build only, no push
task test              # vet + unit tests with the race detector
task mirror:sample     # small pack in data-sample/ for development
task run               # run locally on data/ (or data-sample/), debug logs
task compare           # compare a running server with upstream
```

Set `ENGINE=podman` (or `docker`) in the environment to pick the
container engine; by default docker is used if present, podman otherwise.

`task mirror` keeps the previous pack in `data/` and revalidates every
image with `If-None-Match`. An unchanged image costs a 304 and reuses its
WebP copy. If nothing changed, `images.pack` is not rewritten at all, so
the container build reuses its layer and a code-only release pushes only
the binary. The mirror refuses to write a pack when more than 1% of
requests fail or when the pack would lose more than 5% of its entries
(`-force` overrides the latter). An image that fails but existed before
is kept from the previous pack.

The WebP encoder is libwebp transpiled to Go
([gen2brain/webp](https://github.com/gen2brain/webp)), so the binary
needs no cgo. Without the `nodynamic` build tag that library loads the
system libwebp when one is installed, and output would then depend on
its version; the Taskfile and the Dockerfile always set the tag, and
`eve-mirror` refuses to run without it.

The default tag joins the first 12 characters of the commit SHA, the
first 12 of the pack's sha256 and the SDE release, the last two read from
`data/manifest.json`: for example
`548865f53460-8283135672d6-sde20261118T112246Z`. A tag must never point
at two images that behave differently. The pack is not in git, so a
`task mirror` changes the image without a new commit. A new SDE often
leaves every image as it was: then only the manifest changes, and with it
the build the server logs and reports in `eveimg_pack_info`. The tag uses
the release and not the build number because several releases can share
a build; a manifest from the old zip export has only the build, and the
tag falls back to it. A second mirror of the same release changes at most
the timestamp and some upstream ETags in the manifest. The server reads
neither for what it serves, so the tag stays the same. With the default
tag, `task` refuses to build when `cmd/`, `internal/`, the Go module files
or the Dockerfile have uncommitted changes.

The cluster runs the image through Flux: the tag is pinned in
`clusters/ore/dedo1911/eve-image-server.yaml` of
[dedo1911/kube](https://github.com/dedo1911/kube), and pushing that
change to `main` deploys it. `task` prints the tag to use.

Typical refresh after an EVE patch:

```sh
task mirror:check
task mirror
task
```

then set the printed tag in the kube repo and push.

## Configuration

Flags override environment variables.

| Variable | Default | Meaning |
|---|---|---|
| `LISTEN_ADDR` | `:8080` | image server |
| `ADMIN_ADDR` | `:9090` | `/healthz`, `/readyz`, `/metrics`; keep it out of the tunnel |
| `PACK_PATH` | `/data/images.pack` | pack file |
| `MANIFEST_PATH` | next to the pack | build record, read for logs and metrics |
| `UPSTREAM_URL` | `https://images.evetech.net` | upstream |
| `UPSTREAM_TIMEOUT` | `10s` | per upstream request, including the wait for a slot |
| `UPSTREAM_MAX_CONCURRENCY` | `64` | upstream requests in flight |
| `USER_AGENT` | `eve-image-server/<version>` | sent upstream |
| `CACHE_MAX_BYTES` | `512MiB` | in-memory cache budget; keep it under half the Go memory limit |
| `GOMEMLIMIT` | 85% of the cgroup memory limit | Go runtime soft memory limit; `off` disables it |
| `STALE_MAX` | `24h` | how long upstream answers are served when upstream fails |
| `NEGATIVE_TTL` | `1h` | 404 caching, here and in `Cache-Control` |
| `PACK_MAX_AGE` | `24h` | `Cache-Control` max-age for pack images |
| `TRANSFORM_CONCURRENCY` | GOMAXPROCS | resizes and re-encodes at once |
| `WEBP_QUALITY` | `85` | lossy WebP quality for JPEG originals |
| `WEBP_METHOD` | `2` | libwebp effort (0-6) for images encoded at request time |
| `JPEG_QUALITY` | `90` | re-encoded JPEG quality |
| `LOG_LEVEL` | `info` | `debug` adds one line per request |
| `SHUTDOWN_DELAY` | `5s` | after SIGTERM, time with `/readyz` failing before draining |

`Cache-Control` by response:

| Response | Cache-Control |
|---|---|
| 200 from the pack, resized or re-encoded | `public, max-age=86400, stale-if-error=604800` |
| 200 from upstream | `public, max-age=<upstream max-age>` |
| 400 | `public, max-age=7200`, as upstream |
| 404 | `public, max-age=3600` |
| 5xx | `no-store` |

## Kubernetes

The image is `gcr.io/distroless/static-debian13:nonroot` with the binary
and `/data`. Notes for the deployment:

- Port 8080 serves images, port 9090 health and metrics. Point cloudflared
  at 8080 only.
- Liveness `GET /healthz`, readiness `GET /readyz`, both on 9090.
  `GET /healthz` also answers on 8080, uncached, for checks through the
  Service or the public route.
- On SIGTERM the pod fails readiness, waits `SHUTDOWN_DELAY`, then drains
  for up to 15s: keep `terminationGracePeriodSeconds` at 25 or more.
- Memory: the process starts at about 80 MB (the index of 151k entries).
  The pack is mapped, so the parts that get read sit in the page cache:
  that is charged to the pod's memory cgroup but is reclaimable. On top
  come `CACHE_MAX_BYTES` and about 12 MiB per concurrent WebP encode
  (`TRANSFORM_CONCURRENCY`, which follows the CPU limit).
- The Go garbage collector lets the heap grow to about twice the live
  data. At startup the server sets the Go memory limit to 85% of the
  cgroup limit, unless `GOMEMLIMIT` is set, so the collector runs more
  often near the limit instead of crossing it. Keep `CACHE_MAX_BYTES`
  under half of that Go limit; the server logs a warning when it is not.
  For the default 512 MiB cache, set the pod limit to 1.5 GiB. A 1 GiB
  limit without the Go limit was OOM-killed with 332 MiB in the cache
  and the heap at 940 MiB.
- Go sets GOMAXPROCS from the CPU limit.

## Numbers

Measured on SDE build 3698585 (November 2026), on a desktop:

| | |
|---|---|
| types in the SDE / with images | 53,925 / 37,625 |
| images in the pack | 56,733, each also as WebP |
| pack | 249 MB, 151,091 entries; manifest 13 MB |
| container image | 292 MB |
| first `task mirror` | 7.5 min, about 110k requests, 3.3 GB peak RSS |
| `task mirror` with nothing changed | 2.5 min, all 304, 480 MB peak RSS |
| server start | 0.2 s, 80 MB RSS |
| WebP vs original | icons 75%, renders 47%, logos 33% |
| local load test, 200 connections | about 100k req/s, 2 ms average, from the pack or the cache |

cloudflared ingress:

```yaml
ingress:
  - hostname: images.example.com
    service: http://eve-image-server.<namespace>.svc.cluster.local:8080
  - service: http_status:404
```

## Cloudflare cache rule

Cloudflare caches by file extension. Paths like `/types/34/icon?size=64`
have none, so without a rule every request goes through the tunnel to the
pod. One rule is enough, and it works on the Free plan.

Caching → Cache Rules → Create rule:

1. If incoming requests match: custom filter expression,
   `Hostname equals <your hostname>`, that is
   `(http.host eq "images.example.com")`. Every path is an image or a JSON
   list, and health and metrics live on another port.
2. Cache eligibility: `Eligible for cache`.
3. Edge TTL: `Use cache-control header if present, bypass cache if not`.
   The server always sends `Cache-Control`, so it decides the lifetimes
   (table above). Add a Status Code TTL, `Greater than or equal` 500, set
   to `No cache`, as a safety net.
4. Browser TTL: `Respect origin`.
5. Cache key: turn on `Sort query string`, so `?size=64&format=png` and
   `?format=png&size=64` share an entry. Leave `Cache deception armor` off:
   it compares the extension with the Content-Type and can refuse to cache
   extensionless URLs. Leave `Cache by device type` off. Filtering
   individual query parameters is Enterprise only; without it a random
   `?foo=1` creates a new edge entry, but the server ignores unknown
   parameters and answers from its own cache without calling upstream.
6. Turn on `Serve stale content while revalidating` and
   `Respect strong ETags` (so 304s work for browsers too).

Outside the rule, Caching → Tiered Cache → `Smart Tiered Caching
Topology` (free) makes Cloudflare's edge locations ask a parent location
instead of each one reaching the tunnel.

`format` is part of the URL, so each format is its own cache entry and
no `Vary` is needed. Check the rule with two requests:

```sh
curl -sI https://images.example.com/types/34/icon | grep -i cf-cache-status
```

The second one should say `HIT`.

## Metrics

On `ADMIN_ADDR/metrics`, besides the Go and process collectors:

- `eveimg_requests_total{category,source,code}`, where source is `pack`,
  `derived` (resized or re-encoded from the pack), `upstream` (fetched for
  this request), `cached`, `stale`, `invalid` or `error`
- `eveimg_image_requests_total{category,variation,size,format}`: the images
  clients ask for, by requested size (`original` when there is no `size`)
  and output format. Variation lists and invalid requests are not counted.
- `eveimg_request_duration_seconds{source}`
- `eveimg_upstream_requests_total{result}` and
  `eveimg_upstream_request_duration_seconds`
- `eveimg_transform_duration_seconds{origin}`
- `eveimg_pack_missing_total{variation}`
- `eveimg_cache_weighted_bytes`, `eveimg_cache_entries`,
  `eveimg_cache_{hits,misses,evictions}_total`
- `eveimg_pack_info{sde_build}` (value: entries), `eveimg_pack_bytes`

## Layout

```
cmd/eve-image-server   the server
cmd/eve-mirror         builds data/images.pack and data/manifest.json
internal/eveurl        URL parsing and validation, same rules as upstream
internal/pack          the pack format: sorted index, deduplicated blobs, mmap reader
internal/server        handler, cache, upstream fallback, metrics
internal/imaging       resize and encode (PNG, JPEG, WebP)
internal/upstream      HTTP client with bounded concurrency and retries
internal/mirror        the mirror itself
internal/sde           reads ids from the SDE API
internal/manifest      build record kept next to the pack
scripts/compare.sh     local vs upstream comparison
```

The pack is one file: a header, the contents deduplicated by sha256 (many
types share an icon), and an index sorted by key. Keys pack category,
variation, stored format and id into a uint64. The writer is
deterministic, so the same download produces the same bytes.
