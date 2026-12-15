package httpx

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	dnsCacheTTL     = 30 * time.Second
	maxDNSCacheSize = 1024
)

var cgnatBlock = mustParseCIDR("100.64.0.0/10")

var limitedBroadcast = net.IPv4(255, 255, 255, 255)

func mustParseCIDR(s string) *net.IPNet {
	_, block, err := net.ParseCIDR(s)
	if err != nil {
		// s is a compile-time constant; a parse failure here is a bug in
		// this file, not a runtime condition.
		panic("httpx: invalid CIDR literal " + s)
	}
	return block
}

type dialConnector interface {
	dialContext(ctx context.Context, network, address string) (net.Conn, error)
}

// guardedDialer returns the dialer New should use for cfg.
//
// Direct guarded clients resolve DNS once inside dialContext, verify every
// returned IP is public, and dial that checked IP literal directly with
// net.Dialer.Control kept as a final backstop. Proxied clients cannot inspect
// the target dial in Control because every TCP connection goes to the proxy,
// so they rely on urlGuard in Stream and CheckRedirect instead.
func guardedDialer(cfg clientConfig) dialConnector {
	if cfg.allowPrivate || cfg.proxy != nil {
		return directDialer{&net.Dialer{}}
	}

	return &singleResolutionDialer{
		dialer:   &net.Dialer{Control: rejectPrivateAddresses},
		resolver: net.DefaultResolver,
	}
}

type directDialer struct {
	*net.Dialer
}

func (d directDialer) dialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return d.DialContext(ctx, network, address)
}

type singleResolutionDialer struct {
	dialer   *net.Dialer
	resolver *net.Resolver
}

func (d *singleResolutionDialer) dialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("httpx: parse dial address %q: %w", address, err)
	}

	if ip := net.ParseIP(host); ip != nil {
		if isPrivateNetworkAddress(ip) {
			return nil, fmt.Errorf("httpx: refusing to dial private network address %s", ip)
		}
		return d.dialer.DialContext(ctx, network, address)
	}

	addrs, err := d.resolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}

	for _, addr := range addrs {
		if isPrivateNetworkAddress(addr.IP) {
			return nil, fmt.Errorf("httpx: refusing to dial private network address %s", addr.IP)
		}
	}

	var lastErr error
	for _, addr := range addrs {
		conn, dialErr := d.dialer.DialContext(ctx, network, net.JoinHostPort(addr.IP.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}

	if lastErr != nil {
		return nil, lastErr
	}

	return nil, fmt.Errorf("httpx: no addresses resolved for %q", host)
}

func rejectPrivateAddresses(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("httpx: parse dial address %q: %w", address, err)
	}

	ip := net.ParseIP(host)
	if ip == nil {
		return fmt.Errorf("httpx: refusing to dial unresolved address %q", address)
	}

	if isPrivateNetworkAddress(ip) {
		return fmt.Errorf("httpx: refusing to dial private network address %s", ip)
	}

	return nil
}

func isPrivateNetworkAddress(ip net.IP) bool {
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
	}

	return ip.IsLoopback() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsPrivate() ||
		ip.IsUnspecified() ||
		cgnatBlock.Contains(ip) ||
		ip.IsMulticast() ||
		ip.Equal(limitedBroadcast)
}

// guardLiteralIP validates URL syntax and blocks private IP literals before
// dialing without issuing an extra DNS lookup on direct clients.
func guardLiteralIP(u *url.URL) error {
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("httpx: unsupported url scheme %q", u.Scheme)
	}

	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("httpx: url %q has no host", u.String())
	}

	if ip := net.ParseIP(host); ip != nil && isPrivateNetworkAddress(ip) {
		return fmt.Errorf("httpx: refusing to request private network address %s", ip)
	}

	return nil
}

type dnsCacheEntry struct {
	allowed   bool
	expiresAt time.Time
}

// urlGuard checks proxied destinations before issue and on redirects, using a
// short-TTL cache so high-volume article scrapes avoid repeated DNS lookups.
type urlGuard struct {
	mu      sync.Mutex
	entries map[string]dnsCacheEntry
	lookup  func(ctx context.Context, host string) ([]net.IPAddr, error)
}

func newURLGuard() *urlGuard {
	return &urlGuard{
		entries: make(map[string]dnsCacheEntry),
		lookup:  net.DefaultResolver.LookupIPAddr,
	}
}

func (g *urlGuard) check(ctx context.Context, u *url.URL) error {
	if err := guardLiteralIP(u); err != nil {
		return err
	}

	host := strings.ToLower(u.Hostname())
	if net.ParseIP(host) != nil {
		return nil
	}

	now := time.Now()
	if allowed, ok := g.cached(host, now); ok {
		if !allowed {
			return fmt.Errorf("httpx: refusing to request %q, which resolves to private network addresses", host)
		}
		return nil
	}

	lookupFn := g.lookup
	if lookupFn == nil {
		lookupFn = net.DefaultResolver.LookupIPAddr
	}

	addrs, err := lookupFn(ctx, host)
	if err != nil {
		// Fail closed: an unresolvable host (e.g., proxy-only internal DNS)
		// must never pass through an SSRF guard unchecked.
		return fmt.Errorf("httpx: resolve %q: %w", host, err)
	}

	allowed := len(addrs) > 0
	for _, addr := range addrs {
		if isPrivateNetworkAddress(addr.IP) {
			allowed = false
			break
		}
	}

	g.store(host, allowed, now)

	if !allowed {
		return fmt.Errorf("httpx: refusing to request %q, which resolves to private network addresses", host)
	}

	return nil
}

func (g *urlGuard) cached(host string, now time.Time) (bool, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	entry, ok := g.entries[host]
	if !ok || now.After(entry.expiresAt) {
		if ok {
			delete(g.entries, host)
		}
		return false, false
	}

	return entry.allowed, true
}

func (g *urlGuard) store(host string, allowed bool, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if len(g.entries) >= maxDNSCacheSize {
		for k, v := range g.entries {
			if now.After(v.expiresAt) {
				delete(g.entries, k)
			}
		}
		if len(g.entries) >= maxDNSCacheSize {
			clear(g.entries)
		}
	}

	g.entries[host] = dnsCacheEntry{
		allowed:   allowed,
		expiresAt: now.Add(dnsCacheTTL),
	}
}
