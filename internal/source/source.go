// Package source describes where the harvester looks for news and knows
// how to read those documents. A source is one publisher endpoint — a news
// sitemap — plus request headers, optional proxy, and crawl overrides.
package source

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/samvad-hq/samvad-news-harvester/v2/internal/config"
)

// TypeNewsSitemap is the only source type.
const TypeNewsSitemap = "news_sitemap"

// Headers are the request headers sent to a source. They are typed rather
// than a map so misspelled keys fail during config decoding.
type Headers struct {
	UserAgent      string `yaml:"user_agent" json:"user_agent"`
	Accept         string `yaml:"accept" json:"accept"`
	AcceptLanguage string `yaml:"accept_language" json:"accept_language"`
	CacheControl   string `yaml:"cache_control" json:"cache_control"`
}

// HTTPHeader converts non-empty headers into a canonicalized http.Header.
func (h Headers) HTTPHeader() http.Header {
	out := make(http.Header, 4)

	setIfNonEmpty(out, "User-Agent", h.UserAgent)
	setIfNonEmpty(out, "Accept", h.Accept)
	setIfNonEmpty(out, "Accept-Language", h.AcceptLanguage)
	setIfNonEmpty(out, "Cache-Control", h.CacheControl)

	return out
}

// Map renders the headers as a string map, omitting empty values.
func (h Headers) Map() map[string]string {
	hdr := h.HTTPHeader()
	out := make(map[string]string, len(hdr))
	for k, vals := range hdr {
		if len(vals) > 0 {
			out[k] = vals[0]
		}
	}
	return out
}

func setIfNonEmpty(hdr http.Header, key, value string) {
	if trimmed := strings.TrimSpace(value); trimmed != "" {
		hdr.Set(key, trimmed)
	}
}

// Config is one source as declared in the sources file.
type Config struct {
	// ID is the stable short name used in logs, metrics, and events.
	ID string `yaml:"id" json:"id"`
	// Name is the publisher's display name.
	Name string `yaml:"name" json:"name"`
	// Type selects the fetcher. Only TypeNewsSitemap is supported.
	Type string `yaml:"type" json:"type"`
	// URL is the sitemap endpoint.
	URL string `yaml:"url" json:"url"`
	// Enabled toggles crawling for this source. Omitted defaults to true.
	Enabled *bool `yaml:"enabled" json:"enabled"`
	// Interval overrides CRAWL_INTERVAL for this source when positive.
	Interval time.Duration `yaml:"interval" json:"interval"`
	// PerHostRPS overrides PER_HOST_RPS for this source when positive.
	PerHostRPS float64 `yaml:"per_host_rps" json:"per_host_rps"`
	// Enrich toggles <head> metadata scraping. Omitted defaults to true.
	Enrich *bool `yaml:"enrich" json:"enrich"`
	// Proxy optionally routes this source's requests through a proxy.
	Proxy string `yaml:"proxy" json:"proxy"`
	// Headers are sent with every request to this source.
	Headers Headers `yaml:"headers" json:"headers"`
}

// Ident returns the source ID, satisfying config.Item.
func (c Config) Ident() string { return c.ID }

// IsEnabled reports whether this source should be crawled.
func (c Config) IsEnabled() bool { return c.Enabled == nil || *c.Enabled }

// ShouldEnrich reports whether articles from this source should be enriched.
func (c Config) ShouldEnrich() bool { return c.Enrich == nil || *c.Enrich }

// Validate reports every problem with the entry at once.
func (c Config) Validate() error {
	var errs []error

	if strings.TrimSpace(c.ID) == "" {
		errs = append(errs, errors.New("id is required"))
	}
	if strings.TrimSpace(c.Name) == "" {
		errs = append(errs, errors.New("name is required"))
	}
	if c.Type != TypeNewsSitemap {
		errs = append(errs, fmt.Errorf("unsupported type %q (only %q is supported)", c.Type, TypeNewsSitemap))
	}
	if err := validateHTTPURL("url", c.URL); err != nil {
		errs = append(errs, err)
	}
	if strings.TrimSpace(c.Headers.UserAgent) == "" {
		errs = append(errs, errors.New("headers.user_agent is required"))
	}
	if p := strings.TrimSpace(c.Proxy); p != "" {
		if err := validateHTTPURL("proxy", p); err != nil {
			errs = append(errs, err)
		}
	}
	if c.Interval < 0 {
		errs = append(errs, errors.New("interval must not be negative"))
	}
	if c.PerHostRPS < 0 {
		errs = append(errs, errors.New("per_host_rps must not be negative"))
	}

	return errors.Join(errs...)
}

func validateHTTPURL(field, raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fmt.Errorf("%s is required", field)
	}

	u, err := url.Parse(raw)
	if err != nil {
		// Unwrap *url.Error so proxy user:pass credentials never leak via e.URL.
		var uerr *url.Error
		if errors.As(err, &uerr) {
			return fmt.Errorf("%s is not a valid url: %w", field, uerr.Err)
		}
		return fmt.Errorf("%s is not a valid url", field)
	}

	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%s %q must be http or https", field, stripUserinfo(u))
	}
	if u.Host == "" {
		return fmt.Errorf("%s %q must include a host", field, stripUserinfo(u))
	}

	return nil
}

func stripUserinfo(u *url.URL) string {
	stripped := *u
	stripped.User = nil
	return stripped.String()
}

// LoadFile reads and validates the sources file. YAML and JSON are both
// accepted, chosen by file extension.
func LoadFile(path string) ([]Config, error) {
	var file struct {
		Sources []Config `yaml:"sources" json:"sources"`
	}
	if err := config.DecodeFile(path, &file); err != nil {
		return nil, err
	}

	for i := range file.Sources {
		file.Sources[i] = sanitize(file.Sources[i])
	}

	if err := config.ValidateList(file.Sources); err != nil {
		return nil, fmt.Errorf("sources %s: %w", path, err)
	}

	return file.Sources, nil
}

func sanitize(c Config) Config {
	c.ID = strings.TrimSpace(c.ID)
	c.Name = strings.TrimSpace(c.Name)
	c.Type = strings.ToLower(strings.TrimSpace(c.Type))
	c.URL = strings.TrimSpace(c.URL)
	c.Proxy = strings.TrimSpace(c.Proxy)
	return c
}
