# samvad-news-harvester

[![CI](https://github.com/samvad-hq/samvad-news-harvester/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/samvad-hq/samvad-news-harvester/actions/workflows/ci.yml)
[![Go Report Card](https://goreportcard.com/badge/github.com/samvad-hq/samvad-news-harvester)](https://goreportcard.com/report/github.com/samvad-hq/samvad-news-harvester)
[![Go Version](https://img.shields.io/github/go-mod/go-version/samvad-hq/samvad-news-harvester)](go.mod)
[![License: ISC](https://img.shields.io/badge/license-ISC-blue.svg)](LICENSE)

Samvad News Harvester crawls news sitemaps, identifies articles by a stable
ID, and delivers them as JSON events to one or more sinks (a webhook, a
queue, or just your own logs).

It reads **news sitemaps only, never RSS or Atom**. News sitemaps are
published specifically for crawler consumption and advertised from
`robots.txt`; many publishers, by contrast, restrict their RSS feeds to
personal, non-commercial use in their terms of service. This was a
deliberate scope decision, not an oversight.

The harvester never fetches or stores article bodies. It reads the `<head>`
of a page — Open Graph title, description and image — and nothing else.

## Quickstart

No account, no credentials, no cloud service. Install or clone and run:

```bash
go install github.com/samvad-hq/samvad-news-harvester/v2/cmd/harvester@latest
```

Or run from a local checkout:

```bash
git clone https://github.com/samvad-hq/samvad-news-harvester
cd samvad-news-harvester
cp configs/sources.example.yaml configs/sources.yaml
cp configs/sinks.example.yaml configs/sinks.yaml
go run ./cmd/harvester -once
```

The default sink writes each article to stdout, so this produces visible
output without an account anywhere. A real line from an actual run looks
like this:

```json
{"time":"2026-09-07T07:44:14.769744+05:30","level":"INFO","msg":"article","sink":"local-log","source_id":"livemint","source_name":"Mint","article_id":"6ae93468511dcc248bdadf592776cc6f31e8ed36ea23f820263eb5bee4100cff","title":"Nike's S&P 100 exit: Strategic blunders, fierce rivals, and the road to recovery, according to experts | Company Business News","url":"https://www.livemint.com/companies/nikes-s-p-100-exit-strategic-blunders-fierce-rivals-and-the-road-to-recovery-according-to-experts-11788742976902.html","published_at":"2026-09-07T02:03:34Z"}
```

(See [Event shape](#event-shape) below for the full JSON event a webhook or
queue sink receives — the log sink above prints a flattened subset of it.)
Swap in a webhook or a cloud queue by editing `configs/sinks.yaml` — see
[docs/configuration.md](docs/configuration.md).

### With Docker

No Go toolchain needed. This brings up the harvester and a Redis state store
(holding seen IDs, outbox retries, and HTTP cache validators) together:

```bash
docker compose up --build
```

The image bakes the example configuration in as its default, so this
produces the same visible output with no credentials and no setup. To
crawl your own sources, copy the examples to `configs/sources.yaml` and
`configs/sinks.yaml` and uncomment the `volumes:` block in
`docker-compose.yml`.

Compose uses `STATE_BACKEND=redis` rather than the bbolt default,
because a container's filesystem does not survive a rebuild — which is
exactly the case that backend exists for. See
[docs/configuration.md](docs/configuration.md#choosing-a-state-backend).

The image is a static binary on `scratch`, running as uid 65532. It has
no shell and no package manager.

### Flags & Admin Endpoints

`-once` runs a single crawl, drains any due outbox entries, and exits; with
no flags the process stays up with independent per-source schedules on
`CRAWL_INTERVAL` (default `15m`) plus an HTTP admin server on `ADMIN_ADDR`
(default `127.0.0.1:8080`, set empty to disable):

- `GET /healthz`: process liveness (`200 OK`)
- `GET /readyz`: verifies the configured state backend (`200 OK` or opaque `503`)
- `GET /metrics`: Prometheus text exposition (`harvester_crawl_duration_seconds`,
  `harvester_http_cache_total`, `harvester_articles_total`,
  `harvester_sink_deliveries_total`, `harvester_outbox_pending`,
  `harvester_outbox_retries_total`, `harvester_outbox_dropped_total`)

`-version` reports which build is running:

```bash
go run ./cmd/harvester -version
# samvad-news-harvester devel (c2d2606fa329) built 2026-12-15T14:00:00Z go1.26.12 darwin/arm64
```

`-validate` checks environment config, `configs/sources.yaml`, and
`configs/sinks.yaml` without crawling anything:

```bash
go run ./cmd/harvester -validate
# configuration is valid: 26 sources, 1 sinks
```

**`-once`'s exit code.** The process exits non-zero only when *every*
enabled source failed, not when any of them did. Some sources
answering 403 or timing out on a given run is expected — three of the 26
configured sources fail by design and have no working fixture — so
exiting non-zero on any single failure would give a cron wrapper a
permanently red exit code it learns to ignore. A total failure (every
enabled source, none delivered) is the case actually worth surfacing to an
orchestrator. `-once` always logs the crawl's errors regardless of which
case it hits; only the exit code is conditional. The long-running mode
(no flags) never exits on crawl failures at all — see
[docs/architecture.md](docs/architecture.md#failure-handling).

## How it works

```mermaid
flowchart LR
    A["fetch stream<br/>304 / lastmod skip"] --> B["identify<br/>canonical URL + sha256"]
    B --> C["state unseen<br/>Bolt / Redis"]
    C --> D["enrich head<br/>streaming x/net/html"]
    D --> E["coalesce & fanout<br/>EncodedEvent batches"]
    E --> F["commit state & cache<br/>seen + outbox + http_cache"]
```

Each enabled source runs on its own staggered scheduler bounded globally by
`SOURCE_CONCURRENCY`. Slow publishers no longer block fast ones, and unseen
articles stream straight through `EnrichOne` into coalesced delivery
batches without waiting for slow enrichment siblings to finish. See
[docs/architecture.md](docs/architecture.md) for the full pipeline and
failure guarantees.

## Delivery is at-least-once

**Healthy sinks do not receive duplicates when a neighbour fails.** Each
event is encoded once as `EncodedEvent`, sent across enabled sinks (using
SQS `SendMessageBatch`, SNS `PublishBatch`, Pub/Sub bundling, or optional
batched HTTP webhooks), and committed under `context.WithoutCancel`:
`article.id` is recorded as `seen` while only failing `(article_id, sink_id)`
pairs enter the persistent `outbox` for exponential-backoff retry.

**Consumers should still key on `article.id`**, which is the SHA-256 of the
canonical URL and stays stable across tracking parameters, trailing slashes,
and scheme/host case. Running with `STATE_BACKEND=none`, losing storage, or
hitting an interrupted `outbox` commit can still redeliver an event, so
idempotency on `article.id` guarantees exact deduplication downstream.

**Events arrive in no particular order.** Sources schedule independently and
articles stream as metadata arrives. Order by `article.published_at` if
ordering matters downstream.

## Event shape

A real event, captured by pointing an `http` sink at a local listener
during a `-once` run — this is the exact JSON body every non-log sink
receives:

```json
{
  "schema_version": 2,
  "source_id": "thehindu",
  "source_name": "The Hindu",
  "article": {
    "id": "0cf1a235fcf922532a34935e3aecb25bd078990129c5529964425960ffe4ceaf",
    "title": "Delhi building collapse: Death toll rises to six, 11 rescued from debris in Satya Niketan",
    "url": "https://www.thehindu.com/news/cities/Delhi/delhi-building-collapse-in-satya-niketan-death-toll-rises-september-7-2026-updates/article71437297.ece",
    "description": "Rescue operations continue in Delhi building collapse; 11 rescued, 6 confirmed dead, with investigations underway against the owner.",
    "image_url": "https://th-i.thgim.com/public/incoming/fg5nv/article71437294.ece/alternates/LANDSCAPE_1200/06th-SHRIMANSI-G94GGF0IR.3.jpg.jpg",
    "keywords": ["Delhi", "disaster management", "disaster and accident", "Breaking news", "accident (general)", "police", "death"],
    "published_at": "2026-09-07T02:09:14Z"
  },
  "collected_at": "2026-09-07T02:23:56.725342Z"
}
```

`article.original_url` appears only when the sitemap's link differed from
the canonical form (a tracking parameter, a trailing slash, mixed host
case). `article.description`, `image_url`, `keywords`, and zero
`published_at` are omitted when empty.

## Configuration

Everything is environment variables plus two YAML (or JSON) files:
`configs/sources.yaml` (what to crawl) and `configs/sinks.yaml` (where to
deliver). Full reference, including every `STATE_*` / `OUTBOX_*` /
`ADMIN_ADDR` setting, backend trade-offs, IAM default credentials on AWS,
and upgrade notes: [docs/configuration.md](docs/configuration.md).

One source entry:

```yaml
sources:
  - id: thehindu
    name: The Hindu
    type: news_sitemap
    url: https://www.thehindu.com/sitemap/googlenews/all/all.xml
    headers:
      user_agent: "Mozilla/5.0 (compatible; samvad-harvester/2.0; +https://github.com/samvad-hq/samvad-news-harvester)"
```

One sink entry:

```yaml
sinks:
  - id: local-log
    type: log
    enabled: true
    log:
      level: info
```

## Blocked publishers

Three of the 26 configured sources — `ndtv`, `firstpost` and
`telegraphindia` — answered 403 to a direct request on 2026-09-06 and have
no recorded test fixture. The remedy is the per-source `proxy` field:

```yaml
  - id: ndtv
    name: NDTV
    type: news_sitemap
    url: https://www.ndtv.com/sitemap/google-news-sitemap
    proxy: ${PROXY_URL}
    headers: *default_headers
```

`${VAR}` is expanded from the environment at load time, so the proxy URL
itself never needs to be committed.

**A proxy addresses IP reputation, which is usually what is being
refused.** These publishers sit behind bot-management services that score
the requesting address, and a datacenter IP — a GCP or Railway egress, for
instance — is scored differently from a residential one. A residential
proxy is the practical remedy, and is why the `proxy` field exists.

It does not disguise the TLS handshake. `internal/httpx` uses Go's
standard `net/http`, so the ClientHello it sends carries Go's default
cipher and extension ordering, which is a stable JA3/JA4 signature that
does not resemble any browser's. A publisher fingerprinting at that layer
can still refuse a request that arrives from a clean address. Nothing in
the Go standard library changes this; it would take a client that builds
its own ClientHello. That is not something this service does today, and
adding it is not currently planned.

## Adding a source type

`Fetcher` is not a Go interface you import. Write a concrete type with a
`Fetch` method; Go's structural typing does the rest — nothing declares
that your type implements anything. For example, a publisher that exposes
its own JSON article-listing API rather than a sitemap:

```go
// internal/source/jsonapi.go
type JSONAPI struct{ /* ... */ }

func (j *JSONAPI) Fetch(ctx context.Context, src source.Config) ([]news.Article, error) {
	// return articles with ID = news.ID(canonicalURL) and
	// URL = canonicalURL, where canonicalURL, err := news.CanonicalURL(link)
}
```

(This is a hypothetical for illustration — no such fetcher exists today.
`news_sitemap`, wired below, is the only one that does.)

Then register the type in `cmd/harvester/main.go`. The real map, as it
exists today, has exactly one entry:

```go
// cmd/harvester/main.go — current wiring
Fetchers: map[string]harvest.Fetcher{
	source.TypeNewsSitemap: source.NewSitemap(
		fetchClients,
		log,
		source.WithIndexConcurrency(cfg.IndexConcurrency),
		source.WithHostLimiter(limiter),
	),
},
```

Adding the hypothetical `JSONAPI` type above would mean adding a second
entry to that same map:

```go
// cmd/harvester/main.go — after adding JSONAPI (illustrative, not current)
Fetchers: map[string]harvest.Fetcher{
	source.TypeNewsSitemap: source.NewSitemap(fetchClients, log),
	source.TypeJSONAPI:     source.NewJSONAPI(fetchClients, log),
},
```

along with a `TypeJSONAPI` constant and a `NewJSONAPI` constructor in
`internal/source` — neither of which exists yet. Define your own `TypeXxx`
constant, accept it in `source.Config.Validate`, and add your own entry to
the map. That is the whole contract — there is no registry to update and
no interface to satisfy explicitly.

## Adding a sink

Implement `sink.Sink` (`Name() string` and `Send(ctx, news.EncodedEvent) error`)
and optionally `sink.BatchSink` (`SendBatch(ctx, []news.EncodedEvent) []error`),
add a config block next to `HTTPConfig`/`SQSConfig` in
`internal/sink/config.go`, and add a `case` for it in `Build` inside
`internal/sink/build.go`. Five implementations (`log`, `http`, `aws-sqs`,
`aws-sns`, `gcp-pubsub`) are selected at runtime from configuration.

## `v0.2.0` vs V2 comparison

Measured on Apple M1 (`darwin/arm64`), Go `1.26.12` for V2 against `v0.2.0`
(`2802f55`) on Go `1.25.14` — see
[docs/decisions.md](docs/decisions.md#v020-vs-v2-comparison-scorecard) for
the full benchmark table:

| Area | `v0.2.0` | V2 |
|---|---|---|
| **500 KB `<head>` HTML parse** | `6.95 ms` / `4.09 MB` / `66,163` allocs (`goquery`) | `4.54 µs` / `5.55 KB` / `73` allocs (**~1,529x faster**, **~737x less heap**) |
| **HTTP sitemap fetch (`274 KB`)** | `4.68 ms` / `2.68 MB` (buffers body, double-parses XML) | `3.89 ms` / `1.49 MB` (`-44.5%` heap on `200`) · `0.04 ms` / `7.7 KB` on `304` (**~115x faster**) |
| **All 23 sitemap fixtures (`3.52 MB`)** | `56.79 ms` (`62.0 MB/s`) | `46.71 ms` (`75.4 MB/s`, single-pass streaming + `.xml.gz` + `<lastmod>` skip) |
| **Scheduler & pipeline** | Global `RunOnce` tick; `Enrich` barrier blocks delivery | Staggered per-source schedulers; streaming `EnrichOne` into coalesced batches |
| **State & partial failure recovery** | Unmarked replay to every sink; Bolt read-path cleanup | Unified `state` (`seen` + failure-only `outbox` + `http_cache`); background Bolt sweep |
| **Sinks & wire cost** | Marshal per sink; 1 RPC per article on SQS/SNS | Single `EncodedEvent` marshal; SQS/SNS 10-item batching + IAM default creds; optional HTTP batch |
| **Test coverage / binary / scan** | `79.2%` `-race` / `27M` binary | `82.4%` `-race` / `28M` binary (`0` lint issues, `0` `govulncheck` vulnerabilities) |

## Documentation

- [docs/architecture.md](docs/architecture.md) — streaming pipeline stages,
  scheduler and concurrency model, failure/outbox handling, and interface
  inventory.
- [docs/configuration.md](docs/configuration.md) — environment variables,
  state backend selection, source/sink schemas, and upgrade guides.
- [docs/decisions.md](docs/decisions.md) — V2 design rationale, ADRs, and
  measured `v0.2.0` vs V2 comparison scorecard.
- [SECURITY.md](SECURITY.md) — vulnerability reporting, trust boundaries,
  SSRF/admin protections, and known limits.
- [CONTRIBUTING.md](CONTRIBUTING.md) — toolchain requirements, the checks
  a pull request must pass, and the conventions the code holds to.

## Development

Requires **Go 1.26** (`1.26.12` pinned via `go.mod` toolchain) and
**golangci-lint v2** (`make lint` checks and tells you how to install it
if you have v1).

```bash
make test                    # go test ./...
make race                    # go test -race ./...
make lint                    # go vet + golangci-lint
scripts/capture-fixtures.sh  # re-record sitemap XML fixtures
```

CI additionally runs `gofmt -l`, a race-enabled test with coverage, and
`govulncheck`, which reports only vulnerabilities this code can actually
reach rather than everything in the dependency tree.

Sitemap fixtures under `internal/source/testdata/` are committed on
purpose: publisher XML drifts, and a shape change is exactly the failure
that should break CI instead of reaching production silently. Re-run
`scripts/capture-fixtures.sh` when adding a source or when a live parse
starts failing, and commit the result.

## License

ISC — see [LICENSE](LICENSE).
