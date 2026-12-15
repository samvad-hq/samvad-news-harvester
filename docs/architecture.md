# Architecture

This document covers the streaming V2 pipeline in `internal/harvest`, the
per-source scheduling and concurrency model, how failures and shutdown commits
preserve delivery durability, and the codebase's thirteen interfaces.

## Pipeline stages

In daemon mode (`Harvester.Run`), each enabled source runs on its own
independent staggered schedule bounded globally by `SOURCE_CONCURRENCY`.
Within one source, unseen articles stream continuously from `<head>`
enrichment into coalesced sink delivery batches without waiting for every
sibling article to finish scraping.

```mermaid
flowchart LR
    Sched["Source Scheduler\n(staggered + SOURCE_CONCURRENCY)"] --> CacheGet["GetHTTPCache\n(ETag, LastModified, lastmod)"]
    CacheGet --> Fetch["FetchCached Stream\n(decodeDocument / .xml.gz)"]
    Fetch -->|"304 Not Modified"| Done["Skip Source\n(RecordCrawl metric)"]
    Fetch -->|"200 OK"| Unseen["State.Unseen\n(Bolt Digest / Redis MGET)"]
    Unseen --> Enrich["EnrichOne Workers\n(stop at /head or body)"]
    Enrich -->|"buffered chan"| Coalesce["Non-blocking Coalesce\n(up to 10 / DELIVERY_CONCURRENCY)"]
    Coalesce --> Fanout["EncodedEvent Fanout\n(SendBatch / SQS / SNS / HTTP)"]
    Fanout --> Commit["State.Commit\n(WithoutCancel: seen + failed outbox)"]
    Commit -->|"all batches committed"| CachePut["PutHTTPCache\n(advance validators)"]
```

### 1. Fetch

**Package:** `internal/source` (`Sitemap.FetchCached` / `Sitemap.Fetch`)

Performs a conditional HTTP GET against `url` (sending `If-None-Match` and
`If-Modified-Since` loaded from `state.GetHTTPCache` before the request). On
`304 Not Modified`, parsing and state lookups are skipped immediately and
`harvester_http_cache_total{outcome="not_modified"}` increments.

On `200 OK`, `httpx.Client.Stream` hands the response body directly to a
single-pass streaming XML decoder (`decodeDocument`), handling `.xml.gz` or
`Content-Encoding: gzip` safely via `StreamResponse.Uncompressed` under a strict
decompressed size cap. If the root element is `<sitemapindex>`, child sitemaps
(depth capped at `4`, children capped at `200`) are fetched concurrently up to
`INDEX_CONCURRENCY`, skipping any child whose `<lastmod>` has not advanced past
the stored `ChildLastMods` map. Individual `<urlset>` documents are capped at
5000 entries (`maxURLsPerSitemap`) and stop reading the HTTP stream as soon as
the cap is reached.

Index children on unrelated hosts (`!sameRegistrableHost`, evaluated using
`publicsuffix.EffectiveTLDPlusOne` with exact IP comparison and empty-host
rejection) are skipped rather than followed. Validators (`ETag`,
`Last-Modified`, and `ChildLastMods`) are staged in memory and written back via
`PutHTTPCache` only after downstream state commits succeed.

**SSRF guard.** Both sitemap fetches and enrichment scrapes use `httpx.Client`,
which rejects loopback, link-local, unique-local, RFC1918-private, CGNAT
(`100.64.0.0/10`), multicast, broadcast, and unspecified targets. Direct
clients resolve DNS once inside `singleResolutionDialer` (`dialConnector`) and
connect directly to a validated IP with a `net.Dialer.Control` backstop, so
redirects re-enter the check on every connection without duplicate DNS
round trips. Proxied sources run URL-level DNS validation (`urlGuard`) both
before dispatch and inside `CheckRedirect` (backed by a short-TTL resolved host
cache), failing closed on DNS resolution errors and rejecting responses that
include any private IP alongside public ones. Explicit operator `proxy`
addresses remain exempted for the tunnel connection itself, while private
network opt-out (`httpx.WithPrivateNetworksAllowed`) is used solely in
`httptest` unit and CLI tests.

### 2. Identify

**Package:** `internal/news` (`CanonicalURL`, `Digest`, `ID`, `EncodeEvent`)

Every `<loc>` URL is canonicalised and SHA-256 hashed before touching storage.
Bolt stores the raw `[32]byte` `Digest` directly as `seen` keys, halving B+tree
key footprint relative to 64-byte hex.

### 3. State check

**Package:** `internal/state` (`State.Unseen`)

Checks all discovered IDs in one batch before enrichment or delivery begins:

- **`Bolt`**: one concurrent `db.View` read over bucket `seen`, returning
  only missing IDs while leaving expiry sweeps to a dedicated background ticker
  (`Bolt.RunCleanup` on `STATE_CLEANUP_INTERVAL`). Opening Bolt checks a `meta`
  `schema_version=2` record so incompatible v0.2 `dedupe.db` files fail loudly.
- **`Redis`**: chunked `MGET` commands (`samvad:v2:seen:<id>`) of up to 1,000
  keys per round trip.
- **`None`**: deduplicates within the input slice only and leaves state unstored.

### 4. Streaming `<head>` enrich & delivery

**Packages:** `internal/enrich` (`Scraper.EnrichOne`), `internal/sink`
(`EncodedEvent`, `Fanout.SendBatch`), and `internal/harvest` (`deliverStreamed`)

Unless a source sets `enrich: false`, `ARTICLE_CONCURRENCY` workers stream each
unseen article body (`512 KiB` HTTP cap, `isHTMLContentType` gate) through
`golang.org/x/net/html` (`parseHeadMeta`), closing the HTTP body immediately
once `</head>` or `<body>` opens (`3.33 µs` and `5.0 KB` on a 500 KB HTML test
page vs `6.95 ms` and `4.09 MB` under v0.2 `goquery`).

Each enriched article flows immediately into a buffered channel where the
consumer uses non-blocking `select { ... default: }` coalescing to batch up to
`min(10, DELIVERY_CONCURRENCY)` ready articles with zero timer goroutines. Each
article is JSON-marshaled once into `news.EncodedEvent` (`schema_version: 2`,
omitting duplicate `article.source_id` and zero `published_at`) before fanning
out concurrently across enabled sinks:

- **`aws-sqs`**: `SendMessageBatch` chunked at `10` entries / `220 KiB` payload,
  supporting both static keys and AWS SDK default IAM credentials.
- **`aws-sns`**: `PublishBatch` chunked at `10` entries / `220 KiB` payload,
  supporting both static keys and AWS SDK default IAM credentials.
- **`http`**: pooled HTTP client, redacted URLs on error, single-JSON or
  optional JSON array delivery (`http.batch: true`).
- **`gcp-pubsub`**: publishes pre-encoded bytes with `source_id` attribute.
- **`log`**: structured `slog` output at configured level.

### 5. Durable commit & outbox

**Packages:** `internal/state` (`Commit`, `DueOutbox`, `ApplyOutbox`) and
`internal/harvest` (`outbox.go`)

After each batch attempt, `Harvester` commits `CommitBatch{SeenIDs,
FailedEntries}` under `context.WithoutCancel(ctx)` with `SHUTDOWN_TIMEOUT`:

- Every processed article (unless completely aborted on shutdown cancellation
  before any sink accepted it) is recorded in `seen`.
- Only the `(article_id, sink_id)` pairs that failed delivery enter the
  `outbox` bucket/schedule (`OutboxEntry`), preventing duplicate deliveries to
  healthy sibling sinks while preserving failed events even after sitemap rotation.
- Inside `Redis.Commit`, outbox entries are written before `seen` marks inside
  `TxPipeline` so a partial crash prefers recovery over silent loss.
- Only after every batch commits cleanly without aborting does `runSource` call
  `PutHTTPCache` to advance `ETag`, `Last-Modified`, and `ChildLastMods`.

A background outbox drainer (`DrainOutbox`, ticking every `<= 30s` in daemon
mode and once per `-once` run) pulls due entries grouped by `SinkID`, sends
batches via `Fanout.SendSink`, applies deterministic exponential backoff +
jitter (`30s` -> `15m`) with per-sink failure cooldowns, and prunes unknown,
corrupt, expired (`OUTBOX_MAX_AGE`), or over-limit (`OUTBOX_MAX_ATTEMPTS`) items
while incrementing telemetry counters.

```mermaid
sequenceDiagram
    participant H as Harvester Pipeline
    participant SA as Healthy Sink A
    participant SB as Failing Sink B
    participant S as StateStore (Bolt or Redis)
    participant O as DrainOutbox Worker

    H->>SA: SendBatch(EncodedEvent)
    H->>SB: SendBatch(EncodedEvent)
    SA-->>H: ok
    SB-->>H: error (503 / timeout)

    Note over H,S: context.WithoutCancel(ctx) bounded by SHUTDOWN_TIMEOUT
    H->>S: Commit(SeenIDs + OutboxEntry for Sink B)
    Note over S: Redis writes outbox before seen / Bolt writes atomic tx
    S-->>H: commit ok
    H->>S: PutHTTPCache(ETag, LastModified, ChildLastMods)

    Note over O,SB: Later poll (backoff + per-sink cooldown)
    O->>S: DueOutbox(now)
    O->>SB: SendSink(Sink B, batch)
    SB-->>O: ok
    O->>S: ApplyOutbox(Delivered: Sink B)
```

## Scheduling, rate limiting, and observability

- **`Harvester.Run`** spawns one loop per enabled source staggered across up to
  `min(interval/2, 30s)` so startup crawls spread cleanly across time, each
  acquiring the shared `SOURCE_CONCURRENCY` semaphore. Each source has a single
  scheduler loop, preventing overlapping crawls of the same source while keeping
  slow publishers from stalling fast ones.
- **`INDEX_CONCURRENCY`** (default `4`) caps concurrent child sitemap fetches
  within one `<sitemapindex>`.
- **`ARTICLE_CONCURRENCY`** (default `10`) and **`DELIVERY_CONCURRENCY`**
  (default `8`) bound streaming `<head>` scrapes and coalesced delivery batches
  per source.
- **`PER_HOST_RPS`** (default `2`, or per-source `per_host_rps`) paces all
  sitemap, index child, and article scrapes via `httpx.HostLimiter`, using
  `sync.RWMutex` read paths, `429`/`503` bounded cooldowns (`Cooldown`), and
  periodic `SweepIdle` eviction.
- **`internal/telemetry`** binds `ADMIN_ADDR` (default `127.0.0.1:8080`) in
  daemon mode to expose `/healthz`, `/readyz` (checking `ReadyChecker` with opaque
  503 errors), and lock-free Prometheus `/metrics`.

## Failure handling

| Stage | Failure | Consequence |
|---|---|---|
| Fetch | Request errors, times out, invalid XML, or non-200/304 | Source skipped for this crawl; stored `http_cache` stays untouched; siblings continue. |
| State (`Unseen`) | Bolt/Redis read error | Source skipped for this crawl; nothing enriched, delivered, or marked. |
| Enrich | Non-HTML, timeout, or bad page markup | Keeps sitemap title/date; article proceeds normally to delivery. |
| Deliver | Some or all sinks reject an event | Healthy sinks stay single-delivery; `seen` + failing `(article_id, sink_id)` outbox commit cleanly under `WithoutCancel`; `-once` still counts failure for `FailedSources`. |
| Commit (`seen`/`outbox`) | Bolt/Redis write fails | Event stays unseen for replay; `http_cache` is **never** advanced. |
| Outbox | Entry hits `OUTBOX_MAX_AGE`, `OUTBOX_MAX_ATTEMPTS`, removed sink, or corrupt JSON | Dropped from outbox (`ApplyOutbox.Drop`), logged at `ERROR`, and counted under `harvester_outbox_dropped_total`. |

## Interface inventory

There are **thirteen** production interfaces in the codebase, declared at the
consumer or shared constraint site rather than collected into central files:

**Two sink polymorphism interfaces (`internal/sink/sink.go`):**

| Interface | Purpose |
|---|---|
| `sink.Sink` | Implemented by `Log`, `HTTP`, `SQS`, `SNS`, and `PubSub` selected dynamically from `configs/sinks.yaml`. |
| `sink.BatchSink` | Optional extension (`SendBatch`) implemented by `SQS` (`SendMessageBatch`), `SNS` (`PublishBatch`), and `HTTP` (JSON array `Batch` mode). |

**Ten consumer-declared seams (test seams & optional capabilities):**

| Interface | Declared in | Production implementations |
|---|---|---|
| `harvest.Fetcher` | `internal/harvest/harvest.go` | `*source.Sitemap` |
| `harvest.cachedFetcher` | `internal/harvest/harvest.go` | `*source.Sitemap` (`FetchCached` conditional HTTP opt-in) |
| `harvest.Enricher` | `internal/harvest/harvest.go` | `*enrich.Scraper` |
| `harvest.streamEnricher` | `internal/harvest/harvest.go` | `*enrich.Scraper` (`EnrichOne` streaming `<head>` path) |
| `harvest.StateStore` | `internal/harvest/harvest.go` | `*state.Bolt`, `*state.Redis`, `state.None` |
| `telemetry.ReadyChecker` | `internal/telemetry/server.go` | `*state.Bolt`, `*state.Redis`, `state.None` |
| `httpx.dialConnector` | `internal/httpx/guard.go` | `*net.Dialer` inside single-resolution SSRF dialer |
| `sink.sqsAPI`, `sink.snsAPI` | `internal/sink/sqs.go`, `sns.go` | `*sqs.Client`, `*sns.Client` (minimal AWS SDK subsets) |
| `main.managedState` | `cmd/harvester/main.go` | Combines `harvest.StateStore` and `telemetry.ReadyChecker` in CLI wiring |

**One generic constraint:**

| Interface | Declared in | Purpose |
|---|---|---|
| `config.Item` | `internal/config/file.go` | Constraint (`Ident()`, `Validate()`) shared by `ValidateList[T Item]` across `source.Config` and `sink.Config`. |

## What remains absent by design

- **No RSS or Atom feeds.** Publisher feeds routinely impose different license
  terms than crawlers reading news sitemaps advertised via `robots.txt`.
- **No distributed Redis locks.** Two harvesters sharing one Redis remain
  unsupported; horizontal claiming is future opt-in work.
- **No browser / TLS fingerprint impersonation.** Outbound HTTP uses standard
  Go TLS (`net/http`); publishers blocking Go's TLS signature use per-source
  `proxy` configs.
