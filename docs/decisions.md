# Decisions

The calls that shaped this service, and the reasoning behind each. They
are recorded because the reasoning is the part that does not survive in
the code: a reader can see *what* the service does from
[architecture.md](architecture.md), but not which alternatives were
weighed, or what would have to change for a decision to be worth
revisiting.

Each entry names what would make it wrong. A decision no evidence could
overturn is a preference, and preferences do not need a document.

---

## Sitemaps only, never RSS or Atom

**Decision.** The harvester reads news sitemaps. It does not read feeds,
and adding feed support is not planned.

**Why.** This is a licensing decision, not a technical one. News sitemaps
exist to be read by crawlers and are advertised from `robots.txt` — a
publisher who ships one is inviting automated consumption. Many of the
same publishers restrict their RSS and Atom feeds to personal,
non-commercial use in their terms of service. Feeds would be easier to
parse and cheaper to poll, and that is not the question.

**Revisit when.** A publisher's terms permit feed consumption for the use
in hand, or the deployment is genuinely personal and non-commercial. The
answer is per publisher, not global.

---

## Delivery is at-least-once (per sink in V2)

**Decision.** An article is recorded as `seen` once delivery has been
attempted across sinks, while only the `(article_id, sink_id)` pairs that
rejected it are queued into the persistent `outbox` inside the same state
commit (`CommitBatch`).

**Why.** In `v0.2.0`, marking an article `seen` only when *every* sink
accepted prevented silent loss on the failing sink, but forced every
healthy sink to receive a duplicate on the next crawl — and lost the event if
the article rotated off the publisher's sitemap before the failing sink
recovered. A failure-only per-sink outbox eliminates healthy-sink duplicates
during partial outages while retaining event payloads until delivery
succeeds or `OUTBOX_MAX_AGE` / `OUTBOX_MAX_ATTEMPTS` expires.

**What it costs.** Consumers must still deduplicate on `article.id`. Running
with `STATE_BACKEND=none`, losing the database, or crashing before
`State.Commit` persists still replays the event, so at-least-once stays the
explicit contract.

**Revisit when.** Downstream sinks ever require strict external transactional
outbox guarantees across independent databases rather than per-sink retry.

---

## Article identity is the SHA-256 of a canonical URL

**Decision.** `article.id` is `sha256(CanonicalURL(link))`. Canonicalisation
lowercases the scheme and host, drops the default port and the fragment,
strips tracking parameters, sorts the rest, and trims a trailing slash.
The canonical URL is kept on the article, not just hashed and thrown away.

**Why.** Identity is what deduplication, delivery and consumer-side
idempotency all agree on, so it has to be stable across the differences a
link picks up in the wild. Hashing the raw URL — the previous behaviour —
meant a `utm_source`, a trailing slash or a differently-cased host each
produced a second ID for one article, and dedupe missed precisely the case
it exists to catch. Keeping the canonical URL on the article lets a
consumer that deduplicates downstream apply the same normalisation instead
of inventing its own.

**What it costs.** IDs are not comparable with v1's, so the dedupe store
does not migrate. Stripping `ref` and `ref_src` is a judgement call: both
are overwhelmingly referral tracking, but a publisher could in principle
use one to select content, and that URL would collapse into its
unparameterised sibling.

**Revisit when.** A configured publisher is found using a stripped
parameter to select content rather than to track a referral.

---

## Interfaces are discovered, not designed

**Decision.** An interface exists only where there are several real
implementations, where a consumer needs a seam to substitute a fake in a
test, or where a shared algorithm needs a generic constraint. Everything
else is a concrete type with exported methods. Interfaces are declared at
their consumer, hold one or two methods, and constructors return concrete
types. There are thirteen in the service; the inventory and the reason for
each is in [architecture.md](architecture.md#interface-inventory).

**Why.** The previous codebase had four files named `interfaces.go`, and
the name was the symptom: Go places an interface next to the code that
consumes it, so a file collecting them guarantees they sit away from their
consumers. Six of those interfaces had exactly one implementation, so they
were indirection with no payoff — and constructors returning interfaces
hid every other method of the concrete type from callers.

**What it costs.** Adding a source type means editing the repository
rather than implementing an exported contract from outside it. Go requires
recompilation for that anyway, so nothing is actually lost.

**Revisit when.** A second implementation of something concrete appears
for a real reason. That is what happened to the state store (`None`, `Bolt`,
`Redis`), batch sinks (`SQS`, `SNS`, batch `HTTP`), and optional streaming
capabilities (`cachedFetcher`, `streamEnricher`).

---

## SSRF is guarded in two layers, and one of them is advisory

**Decision.** The HTTP client refuses private, loopback, link-local,
CGNAT, multicast, broadcast and unspecified destinations. A dial-level
hook checks every address the transport actually dials, including after a
redirect. A URL-level check runs before the request is issued.

**Why.** Sitemap `<loc>` children and article URLs are third-party XML a
publisher controls, and the adoption story is strangers adding their own
sources. Without a guard, a hostile or compromised publisher could point
the harvester at `169.254.169.254` or at a service on the operator's
network and have this process fetch it on their behalf.

The second layer exists because the first is blind for a proxied source:
every dial the hook sees targets the proxy's own address, never the
request's real destination, and an HTTPS request tunnels through that same
connection via CONNECT. Before the URL-level check, a proxied source had
no SSRF protection at all.

**What it costs, stated plainly.** For a proxied client the URL-level
check is advisory. Resolution happens twice — once here, once inside the
proxy — and nothing guarantees they agree. A publisher racing a DNS change
between the two can pass this check with a public address while the proxy
connects to a private one. The guard closes the common case and cannot
close that window. A self-hoster pointing the harvester at an internal
mirror must opt in explicitly.

**Revisit when.** The proxy path can be made to resolve once and dial a
checked address, which would need cooperation from the proxy protocol
rather than from this code.

---

## `-once` exits non-zero only when every enabled source failed

**Decision.** A partial failure exits 0. Only a crawl in which every
enabled source failed exits non-zero. Errors are logged either way;
only the exit code is conditional.

**Why.** Three of the 26 configured sources answer 403 by design and need
a proxy that may not be configured. Exiting non-zero on any failure would
give a cron wrapper a permanently red exit code, and an operator learns to
ignore one of those within a week. A total failure — nothing fetched,
nothing delivered — is the case actually worth waking someone for.

**Revisit when.** Per-source health is tracked well enough to distinguish
"this source has failed for six hours" from "this source failed once", at
which point the exit code stops being the only signal available.

---

## A proxy is configured per source, not per process

**Decision.** `proxy` is a field on a source, not an environment variable.

**Why.** Only some publishers refuse a direct request, and routing every
request through a third party costs money, adds latency, and hands that
third party the full crawl. Per-source keeps the blast radius to the
sources that need it.

**What it does not fix.** A proxy addresses IP reputation, which is
usually what is being refused. It does not disguise the TLS handshake:
`net/http` sends Go's default ClientHello, whose JA3/JA4 signature does
not resemble a browser's, and a publisher fingerprinting at that layer can
still refuse a request from a clean address. Changing that would need a
client that builds its own ClientHello, which this service does not do.

**Revisit when.** A configured publisher is confirmed to be blocking on
fingerprint rather than address, and the crawl matters enough to take on a
non-standard TLS stack.

---

## Redis is for durability, not for scale

**Decision.** `STATE_BACKEND=redis` stores `seen` digests, `outbox` retries,
and `http_cache` validators in Redis instead of a local bbolt file. Running
more than one harvester process against one Redis is not supported.

**Why.** Container platforms with an ephemeral filesystem lose the bbolt
file on every redeploy, and the next crawl then republishes every article.
That is the problem Redis solves here.

**What it deliberately does not do.** Delivery is marked after the fact,
not claimed before it, so two processes sharing one Redis can both read an
article as unseen and both deliver it. Preventing that needs a claim at
check time, which trades duplicates for losing an article outright if a
process dies between claiming and delivering — a different set of
semantics that should be chosen deliberately, not inherited by anyone who
happens to point two instances at one store.

**Revisit when.** Horizontal scale is actually needed, at which point the
claim-based path is a feature with its own design, not a configuration
change.

---

## Conditional GET, metrics, and outbox graduated — what stays out

**Decision.** V2 delivers the three deferrals listed in v0.2.0 (`304` HTTP
caching plus child `<lastmod>` skipping, loopback `/healthz` + `/readyz` +
`/metrics`, and the failure-only per-sink outbox). Distributed coordination
locks, an in-memory hot `seen` cache, and timer-goroutine micro-batchers stay
absent.

**Why.** Benchmark and architectural review showed an in-memory hot `seen`
cache adds a second source of truth without beating single-tx `Bolt.Unseen`
and pipelined `Redis.Unseen` (`MGET`), while non-blocking channel coalescing
achieves `SendMessageBatch`/`PublishBatch` grouping without a background
timer goroutine per crawl. Moving Bolt expiry cleanup onto an explicit
background ticker (`RunCleanup`) removed write locks from the read path.

**What it costs.** Single-instance topology remains the supported deployment
model, and slow-trickle streams with only 1 article queued at a time
deliver immediately as a 1-item batch rather than waiting for a timer window.

**Revisit when.** Telemetry shows outbox or Redis read latency becoming a
bottleneck or active-active multi-replica harvesting becomes a goal.

---

## Streaming `<head>` tokenization replaces `goquery`

**Decision.** Article enrichment streams from bounded HTTP bodies through
`golang.org/x/net/html` (`EnrichOne`) and stops reading as soon as `</head>`
or `<body>` opens, dropping `goquery` and `cascadia`.

**Why.** `v0.2.0` buffered up to `1 MiB` and constructed a full DOM tree
to answer `<title>` and `<meta>` selectors. Stopping at the head boundary on
a 500 KB HTML document cuts parse cost from `6.95 ms` / `4.09 MB` (`66,163`
allocations) to `4.54 µs` / `5.55 KB` (`73` allocations) and eliminates the
DOM tree dependency chain.

**What it costs.** Any metadata placed inside `<body>` instead of `<head>` is
ignored — consistent with HTML, Open Graph, and Twitter Card conventions.

**Revisit when.** A publisher relies exclusively on body markup (e.g.
JSON-LD emitted at the bottom of `<body>`).

---

## Stage HTTP cache validators behind durable commits

**Decision.** Conditional `ETag`, `Last-Modified`, and child `<lastmod>`
timestamps are staged in memory during `FetchCached` and saved via
`PutHTTPCache` only after `CommitBatch` (`outbox` + `seen`) finishes cleanly
without cancellation. Inside Redis `Commit`, `outbox` writes precede `seen`
marks inside `TxPipeline` using `context.WithoutCancel` up to
`SHUTDOWN_TIMEOUT`.

**Why.** Advancing `http_cache` before persisting `seen` and `outbox` would
cause the next crawl to get `304 Not Modified` (or `<lastmod>` skips) and
silently skip articles whose delivery state was lost on a crash or SIGTERM.

**What it costs.** A crash or forced SIGTERM between delivery and commit
leaves the cache unadvanced, risking one redundant uncached fetch rather
than silent article loss.

**Revisit when.** Never without transactional span across external HTTP
sinks — this invariant enforces at-least-once safety.

---

## `v0.2.0` vs V2 Comparison Scorecard

Measured on Apple M1 (`darwin/arm64`), comparing tagged `v0.2.0` (`2802f55`,
Go `1.25.14`) against V2 (`v2` module, Go `1.26.12`, `0` `govulncheck`
vulnerabilities):

| Metric | `v0.2.0` (`2802f55`) | V2 (Go `1.26.12`) | Change / Notes |
|---|---|---|---|
| **500 KB HTML `<head>` parse** (`BenchmarkParseHeadMeta500KBBody`) | `6,949,687 ns/op` / `4,091,413 B/op` / `66,163 allocs` | `4,544 ns/op` / `5,552 B/op` / `73 allocs` | **~1,529x faster**, **~737x less heap** (stops at `</head>`) |
| **HTTP sitemap fetch** (`hindustantimes.xml`, `274 KB` over loopback `httptest`) | `4,680,954 ns/op` / `2,684,390 B/op` / `28,209 allocs` | `3,887,915 ns/op` / `1,491,014 B/op` (uncached `200`) · `40,546 ns/op` / `7,710 B/op` / `80 allocs` (`304`) | **`-44.5%` heap** on streaming `200`; **~115x faster** / **~348x less heap** on `304 Not Modified` |
| **All 23 real sitemap fixtures** (`3,522,305 B` across `testdata/sitemaps/*.xml`) | `56,791,890 ns/op` (`62.02 MB/s`, double-parse) | `46,705,635 ns/op` (`75.41 MB/s`, streaming `decodeDocument`) | **~1.22x faster** single-pass XML parse across full fixture corpus (`gzip` `274 KB`: `4,212,987 ns/op`) |
| **Canonical URL derivation** (`BenchmarkCanonicalURL`) | `1,027 ns/op` / `752 B/op` / `13 allocs` | `791.6 ns/op` / `672 B/op` / `9 allocs` | Faster (`-31%` allocs) while preserving SHA-256 identity; adds `[32]byte` `Digest` for Bolt |
| **Event serialization** (`BenchmarkEncodeEvent`) | `1,044 ns/op` / `896 B/op` / `4 allocs` (repeated per sink) | `1,097 ns/op` / `880 B/op` / `4 allocs` (once per event) | Single `EncodedEvent` marshal across all sinks (`schema_version: 2`) |
| **100-article crawl pass** (`BenchmarkRunOnceStreamed100Articles`) | `94,794 ns/op` / `86,163 B/op` / `821 allocs` (sync slice enrich, unserialized `noop` sink) | `164,695 ns/op` / `125,320 B/op` / `846 allocs` (streaming workers + 100x JSON marshal + `WithoutCancel` commit) | Eliminates enrich stage barrier; amortizes cloud RPCs via 10-item batching |
| **`-race` statement coverage** | `79.2%` | `82.4%` | `+3.2%` overall (`config` 96.7%, `news` 94.9%, `telemetry` 90.4%, `harvest` 88.2%, `source` 87.7%) |
| **Static `CGO_ENABLED=0` binary** | `27M` | `28M` | `+1M` (`237` `go list -m all` modules incl. `pubsub/v2`; adds batching, `/healthz`/`/readyz`/`/metrics`, outbox) |
| **`golangci-lint` / `govulncheck`** | `0` issues | `0` lint issues / `0` vulnerabilities | Clean under `golangci-lint v2.13.2` and `govulncheck ./...` |
| **Slow-source isolation** | Global blocking `RunOnce` tick | Independent staggered per-source loops | No cross-source HOL blocking |
| **Partial sink failure recovery** | Unmarked whole-fanout redelivery | Healthy sinks clean; failure-only outbox | Eliminates healthy-sink duplicates + survives sitemap rotation |
| **SQS / SNS delivery** | 1 RPC per article; required static keys | `SendMessageBatch` / `PublishBatch` (10 / 220 KiB) + IAM default creds | Up to 10x RPC reduction; IRSA/role native |
