package source

import (
	"encoding/xml"
	"errors"
	"io"
	"strings"
	"time"
)

type urlEntry struct {
	Loc     string       `xml:"loc"`
	LastMod string       `xml:"lastmod"`
	News    newsDetail   `xml:"http://www.google.com/schemas/sitemap-news/0.9 news"`
	Images  []imageEntry `xml:"http://www.google.com/schemas/sitemap-image/1.1 image"`
}

type newsDetail struct {
	PublicationDate string `xml:"http://www.google.com/schemas/sitemap-news/0.9 publication_date"`
	Keywords        string `xml:"http://www.google.com/schemas/sitemap-news/0.9 keywords"`
	Title           string `xml:"http://www.google.com/schemas/sitemap-news/0.9 title"`
}

type imageEntry struct {
	Loc string `xml:"http://www.google.com/schemas/sitemap-image/1.1 loc"`
}

type indexEntry struct {
	Loc     string
	LastMod time.Time
}

type rawIndexEntry struct {
	Loc     string `xml:"loc"`
	LastMod string `xml:"lastmod"`
}

type documentKind int

const (
	kindUnknown documentKind = iota
	kindURLSet
	kindIndex
)

type parsedDocument struct {
	kind              documentKind
	root              string
	urls              []urlEntry
	urlsTruncated     bool
	children          []indexEntry
	childrenTruncated bool
}

// decodeDocument parses a sitemap or sitemapindex in a single streaming pass,
// halting as soon as maxURLsPerSitemap, maxIndexChildren, or an unknown root
// element is seen.
func decodeDocument(r io.Reader) (parsedDocument, error) {
	// Strict false lets malformed entities such as "&K;" pass through as
	// literal text instead of failing a whole publisher crawl.
	dec := xml.NewDecoder(r)
	dec.Strict = false

	rootSE, err := firstStartElement(dec)
	if err != nil {
		return parsedDocument{}, err
	}

	switch rootSE.Name.Local {
	case "urlset":
		urls, truncated, err := decodeURLSet(dec, maxURLsPerSitemap)
		if err != nil {
			return parsedDocument{}, err
		}
		return parsedDocument{
			kind:          kindURLSet,
			root:          rootSE.Name.Local,
			urls:          urls,
			urlsTruncated: truncated,
		}, nil

	case "sitemapindex":
		children, truncated, err := decodeSitemapIndex(dec, maxIndexChildren)
		if err != nil {
			return parsedDocument{}, err
		}
		return parsedDocument{
			kind:              kindIndex,
			root:              rootSE.Name.Local,
			children:          children,
			childrenTruncated: truncated,
		}, nil

	default:
		return parsedDocument{
			kind: kindUnknown,
			root: rootSE.Name.Local,
		}, nil
	}
}

func firstStartElement(dec *xml.Decoder) (xml.StartElement, error) {
	for {
		tok, err := dec.Token()
		if err != nil {
			return xml.StartElement{}, err
		}
		if se, ok := tok.(xml.StartElement); ok {
			return se, nil
		}
	}
}

func decodeURLSet(dec *xml.Decoder, maxURLs int) ([]urlEntry, bool, error) {
	var entries []urlEntry

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return entries, false, nil
		}
		if err != nil {
			return nil, false, err
		}

		switch t := tok.(type) {
		case xml.EndElement:
			if t.Name.Local == "urlset" {
				return entries, false, nil
			}
		case xml.StartElement:
			if t.Name.Local != "url" {
				if err := dec.Skip(); err != nil {
					return nil, false, err
				}
				continue
			}

			if len(entries) >= maxURLs {
				return entries, true, nil
			}

			var entry urlEntry
			if err := dec.DecodeElement(&entry, &t); err != nil {
				return nil, false, err
			}
			entries = append(entries, entry)
		}
	}
}

func decodeSitemapIndex(dec *xml.Decoder, maxChildren int) ([]indexEntry, bool, error) {
	var children []indexEntry

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return children, false, nil
		}
		if err != nil {
			return nil, false, err
		}

		switch t := tok.(type) {
		case xml.EndElement:
			if t.Name.Local == "sitemapindex" {
				return children, false, nil
			}
		case xml.StartElement:
			if t.Name.Local != "sitemap" {
				if err := dec.Skip(); err != nil {
					return nil, false, err
				}
				continue
			}

			if len(children) >= maxChildren {
				return children, true, nil
			}

			var raw rawIndexEntry
			if err := dec.DecodeElement(&raw, &t); err != nil {
				return nil, false, err
			}

			loc := strings.TrimSpace(raw.Loc)
			if loc == "" {
				continue
			}

			entry := indexEntry{Loc: loc}
			if lm, ok := parsePublicationDate(raw.LastMod); ok {
				entry.LastMod = lm
			}
			children = append(children, entry)
		}
	}
}

var publicationLayouts = []string{
	time.RFC3339,
	"2006-01-02T15:04:05Z0700",
	time.RFC1123Z,
	time.RFC1123,
	"2006-01-02 15:04:05",
	"2006-01-02",
}

func parsePublicationDate(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}

	for _, layout := range publicationLayouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), true
		}
	}

	return time.Time{}, false
}

func parseKeywords(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}

	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if kw := strings.TrimSpace(p); kw != "" {
			out = append(out, kw)
		}
	}

	if len(out) == 0 {
		return nil
	}
	return out
}

func firstImage(images []imageEntry) string {
	for _, img := range images {
		if loc := strings.TrimSpace(img.Loc); loc != "" {
			return loc
		}
	}
	return ""
}
