# CLAUDE.md

Guidance for Claude Code in this repository. README.md is the reference for
the URL scheme, configuration, Cloudflare setup, metrics and numbers; this
file covers how to work on the code and what breaks if you are not careful.

## What it is

eve-image-server is a mirror of `images.evetech.net` that runs on the `ore`
cluster, namespace `dedo1911`, two replicas. Every EVE type image is in
`data/images.pack`, baked into the image and memory-mapped; player
portraits and logos, and anything the pack lacks, come from upstream
through a bounded in-memory cache. Public at `https://eve-images.dedo1911.xyz`
(Cloudflare tunnel, `public` Gateway, a Cloudflare cache rule in front),
in the cluster at `http://eve-image-server.dedo1911.svc.cluster.local:8080`.

## Commands

```bash
task test            # go vet + go test -race ./...
task mirror:check    # SDE release in data/ vs the latest on sde.evetech.net
task mirror          # build or refresh data/ (incremental, If-None-Match)
task mirror:sample   # small pack in data-sample/ for development
task run             # run locally on data/ (or data-sample/), debug logs
task compare         # compare a running local server with upstream
task build           # build the image only
task                 # build and push :latest and :<commit>-<pack>-sde<release>
```

Use `ENGINE=podman`: there is no docker on this machine.

Build with `-tags nodynamic`. The Taskfile sets `GOFLAGS` for that; a bare
`go build`/`go run` outside Task does not, and then gen2brain/webp loads
the system libwebp and the WebP bytes depend on its version. `eve-mirror`
refuses to run that way.

`data/` and `data-sample/` are not in git. A first `task mirror` takes
about 7.5 minutes, 110k requests to upstream and 3.3 GB of memory; a
refresh with nothing changed takes 2.5 minutes, all 304s.

## Releasing

Images are built on this PC and pushed to
`git.dedo1911.xyz/vip/eve-image-server`; the only CI is the SDE update
below. Deploying is a
commit in the kube repo (`~/repo/github/dedo1911/kube`): put the tag `task`
prints in `clusters/ore/dedo1911/eve-image-server.yaml` and push `main`;
Flux applies it within seconds.

- Always pass `--context ore` to kubectl: the default context is a work
  cluster.
- The kube checkout is shared with other sessions. Pull before editing,
  `git add` only your paths, and read `git log` for the manifest first.
- Comments in kube manifests are in Italian; everything in this repo is in
  English.
- The default tag joins the commit, the pack's sha256 and the SDE release
  from `data/manifest.json`. A tag must never point at two images that
  behave differently; `task` refuses the default tag with uncommitted
  changes under `cmd/`, `internal/`, the module files or the Dockerfile.
- After an EVE patch: `task mirror:check`, `task mirror`, `task`, then the
  tag in the kube repo. When nothing but the manifest changed, the image
  reuses the pack layer and only the binary is pushed.

### SDE update in GitHub Actions

`.github/workflows/sde-update.yml` runs every day at 12:30 UTC (and by hand
from the Actions tab). When `sde.evetech.net` has a release newer than the
one in the deployed tag, it takes `images.pack` and `manifest.json` out of
the deployed image as the previous run, mirrors the new release on the
deployed commit (not on main), pushes the image and moves the tag in
`clusters/ore/dedo1911/eve-image-server.yaml` on `main` of the kube repo.
The mirror's guards still apply: a failed run deploys nothing. Secrets:
`REGISTRY_USERNAME`, `REGISTRY_PASSWORD`, `KUBE_TOKEN` (contents write on
dedo1911/kube). If the tag in the manifest changed while it was building,
it gives up rather than overwrite it.

The `force` input of a run by hand rebuilds the deployed release; with
the same tag it only checks that `KUBE_TOKEN` can push to kube.

## Layout

```
cmd/eve-image-server   the server
cmd/eve-mirror         builds data/images.pack and data/manifest.json
internal/eveurl        URL parsing and validation, upstream's rules
internal/pack          pack format: sorted index, deduplicated blobs, mmap reader
internal/server        handler, cache, upstream fallback, metrics
internal/imaging       resize and encode (PNG, JPEG, WebP)
internal/upstream      HTTP client with bounded concurrency and retries
internal/mirror        the mirror
internal/sde           reads type ids from sde.evetech.net
internal/manifest      build record next to the pack
internal/config        environment variables, Go memory limit
scripts/compare.sh     local vs upstream comparison
```

## Invariants

- **Upstream's contract, with one exception.** URLs, status codes and error
  bodies (`bad size`, `bad tenant`, ...) match `images.evetech.net`; clients
  swap the host and nothing else. The one deliberate break is WebP as the
  default format. Validation lives in `internal/eveurl` and has its own
  tests; change it only to follow upstream.
- **Upscaling is nearest neighbor**, as upstream does it, so upscaled icons
  are pixel-identical to upstream's. Downscaling is Catmull-Rom.
- **The pack is deterministic.** Same download, same bytes: the writer sorts
  entries and stores identical contents once. `task mirror` leaves the file
  alone when nothing changed, which is what lets the image build reuse the
  pack layer. The pack is not in git, so the tag carries its hash.
- **The mirror protects the pack.** It refuses to write one when more than
  1% of requests fail or the pack would lose more than 5% of its entries
  (`-force` overrides the latter), and an image that fails but existed
  before is kept from the previous pack. Keep those guards when changing
  the mirror.
- **Memory is the past failure.** A pod with a 1 GiB limit and no Go memory
  limit was OOM-killed with 332 MiB in the cache. The server sets
  `GOMEMLIMIT` to 85% of the cgroup limit and warns when `CACHE_MAX_BYTES`
  is over half of it; the pod runs with 1.5 GiB for the default 512 MiB
  cache. Any new per-request buffer counts against that.
- **The cache keeps only the format served.** An image is re-encoded once,
  when it arrives, and stored in the format the client asked for; one that
  does not decode (upstream sends truncated JPEGs) is stored as sent.
- **Type images missing from the pack are logged once per format**, at WARN,
  and counted in `eveimg_pack_missing_total`: that is how a stale pack shows
  up. Player images coming from upstream are expected and stay at debug.
- **404 bursts are normal here.** Clients probe icons that do not exist, so
  fail8ban's `http-4xx-burst` scenario leaves eve-images out
  (`clusters/ore/fail8ban/resources/` in the kube repo). Keep it out if the
  hostname changes.

## Tests

`task test` needs no network: upstream is faked with `httptest`. For a
change in what gets served, also run `task run` on a sample pack and
`task compare` against upstream.

## Metrics and dashboard

Metrics are `eveimg_*` on the admin port (README lists them). The Grafana
dashboard (`clusters/ore/monitoring/dashboards/eve-image-server.yaml` in the
kube repo, uid `eve-image-server`) was generated by a script that is not in
this repo: edit the JSON in that file, or move the generator into
`scripts/dashboard.py` the way eve-sde-server and eve-kills-server have it.
Loki lines arrive in CRI format, so LogQL needs
`| pattern "<_> <_> <_> <body>" | line_format "{{.body}}" | json` before
field filters.

## Writing

README.md is kept current in the same commit as the behavior it describes:
URL scheme, configuration table, metrics list and the measured numbers.
Commit messages have an imperative subject and a body that says why, with
concrete figures when there are any, and no attribution lines.
