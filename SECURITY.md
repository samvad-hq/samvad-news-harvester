# Security Policy

## Reporting a vulnerability

Please report security issues privately, through GitHub's
[private vulnerability reporting](https://github.com/samvad-hq/samvad-news-harvester/security/advisories/new)
rather than as a public issue.

Include what you need to make the problem reproducible: the version or
commit, the configuration that triggers it, and what you observed. If it
involves a specific publisher's sitemap or a specific sink, say which —
the interesting cases in this service usually depend on the shape of
untrusted input.

Expect an acknowledgement within a week. This is a small project with no
paid staff and no bug bounty; what it can offer is a straight answer and
credit in the changelog if you want it.

Secret scanning with push protection is enabled on this repository, so a
webhook URL or cloud key committed by accident is caught before it
reaches the remote. That is a backstop, not a substitute for keeping
credentials in the environment and referencing them as `${VAR}` in the
configuration files.

## Supported versions

The most recent release only. Older tags do not receive fixes.

## What this service treats as untrusted

Two things, and the distinction matters when judging whether something is
a vulnerability:

**Publisher input is untrusted.** Sitemap XML, the `<loc>` URLs inside it,
sitemap index children, and every article page fetched during enrichment
all come from third parties who can change them at will. The service is
designed on the assumption that a publisher may be hostile or compromised.

**Operator configuration is trusted.** `configs/sources.yaml`,
`configs/sinks.yaml`, the environment, and any `proxy` URL are supplied by
whoever runs the service. A sink URL pointing at a private address, or a
proxy on a private network, is a legitimate configuration rather than an
attack.

## Protections in place

- **SSRF.** The HTTP client refuses to dial loopback, link-local,
  unique-local, RFC1918-private, carrier-grade-NAT, multicast, broadcast
  and unspecified addresses. Direct connections resolve DNS once inside a
  validated dialer, so redirects re-enter the check on every dialed IP
  with no TOCTOU gap. Proxied clients run an additional URL-level check
  both before issuing requests and inside `CheckRedirect`, failing closed on
  DNS lookup errors and rejecting mixed public-plus-private responses.
  Sitemap index children are scoped via `publicsuffix.EffectiveTLDPlusOne`
  (with exact matching for IPs and empty-host rejection).
- **Credential redaction.** Webhook URLs are redacted to scheme and host
  in every error and log line, because for Slack, Discord and Teams the
  URL path is the bearer credential. Proxy and Redis URLs are never echoed
  in errors (malformed proxy/source URLs unwrap `*url.Error` so raw
  `user:pass` strings never appear). Cloud credentials are reported as
  missing by name, never with their value.
- **Admin endpoint isolation.** When enabled, the `/healthz`, `/readyz`,
  and `/metrics` server binds loopback (`127.0.0.1:8080`) by default, returns
  opaque JSON status bodies on readiness errors without internal causes,
  and exposes only operational counters and histograms (never article
  titles, URLs, payloads, or secrets).
- **Bounded streaming reads.** Sitemap and article HTML responses stream
  from capped readers (`8 MiB` for sitemaps and bounded `.xml.gz` streams;
  `512 KiB` and `</head>`/`<body>` early termination for enrichment) rather
  than buffering full pages first. Strict YAML/JSON config decoding
  rejects unknown fields, multi-document YAML streams, and trailing JSON
  tokens.
- **No code execution from input.** The service parses XML and `<head>`
  HTML tokens. It does not execute JavaScript, does not follow arbitrary
  schemes, and never writes fetched article bodies to disk.

## Known limits

Stated because a limit you know about is safer than one you assume away:

- **The SSRF guard is advisory for a proxied source.** When a source sets
  `proxy`, the dial-level check sees only the proxy's address, so a
  URL-level check stands in. That check resolves the hostname
  independently of the proxy, and a publisher racing a DNS change between
  the two lookups can pass it while the proxy connects somewhere private.
  This cannot be closed from inside this codebase.
- **Delivery is at-least-once**, so a sink may receive the same event more
  than once (for example with `STATE_BACKEND=none` or an interrupted
  outbox commit). This is a correctness contract, not a defect.
- **The state store is not authenticated by this service.** Whatever guards
  your Redis instance or the filesystem holding the bbolt database (which
  stores seen IDs, cached HTTP headers, and retry event payloads in
  `outbox`) is what guards your state.
- **Pinned toolchain advisories.** When built under `go1.25.14` (pinned to
  match CI and `Dockerfile`), `govulncheck ./...` reports reachable
  advisories in `go1.25.14` stdlib (`16` fixed in `go1.26.9`–`1.26.12`),
  `golang.org/x/net@v0.55.0`, `google.golang.org/grpc@v1.82.1`, and
  `go.opentelemetry.io/otel/trace@v1.43.0`.
