package httpx

import (
	"context"
	"errors"
	"net"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestURLGuardFailsClosedOnDNSFailureAndMixedPrivateAddresses(t *testing.T) {
	t.Parallel()

	t.Run("dns failure fails closed", func(t *testing.T) {
		t.Parallel()
		g := &urlGuard{
			entries: make(map[string]dnsCacheEntry),
			lookup: func(context.Context, string) ([]net.IPAddr, error) {
				return nil, errors.New("no such host")
			},
		}
		u, err := url.Parse("http://metadata.google.internal/computeMetadata/v1/")
		require.NoError(t, err)
		require.ErrorContains(t, g.check(context.Background(), u), "no such host")
	})

	t.Run("mixed public and private ips rejected", func(t *testing.T) {
		t.Parallel()
		g := &urlGuard{
			entries: make(map[string]dnsCacheEntry),
			lookup: func(context.Context, string) ([]net.IPAddr, error) {
				return []net.IPAddr{
					{IP: net.ParseIP("93.184.216.34")},
					{IP: net.ParseIP("127.0.0.1")},
				}, nil
			},
		}
		u, err := url.Parse("http://mixed.example/news")
		require.NoError(t, err)
		require.ErrorContains(t, g.check(context.Background(), u), "private network")
	})

	t.Run("all public ips allowed", func(t *testing.T) {
		t.Parallel()
		g := &urlGuard{
			entries: make(map[string]dnsCacheEntry),
			lookup: func(context.Context, string) ([]net.IPAddr, error) {
				return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
			},
		}
		u, err := url.Parse("http://public.example/news")
		require.NoError(t, err)
		require.NoError(t, g.check(context.Background(), u))
	})
}
