package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// envRef matches ${VAR}. Only the braced form is expanded so literal dollar
// signs in values or credentials remain untouched.
var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// Item is one entry in a configuration list. Both source.Config and
// sink.Config implement it, letting one generic validator check both files.
type Item interface {
	// Ident returns the entry's unique identifier, used to reject duplicates.
	Ident() string
	// Validate reports whether the entry is usable.
	Validate() error
}

func expandEnv(raw []byte) []byte {
	return envRef.ReplaceAllFunc(raw, func(m []byte) []byte {
		name := envRef.FindSubmatch(m)[1]
		return []byte(os.Getenv(string(name)))
	})
}

// DecodeFile reads path and decodes it strictly into dst, rejecting unknown
// fields so typos fail at startup. The format is chosen by file extension:
// .yaml and .yml as YAML, .json as JSON.
//
// Only braced ${VAR} references are expanded from the environment before
// decoding. An unset variable expands to an empty string so validation names
// the missing field.
func DecodeFile(path string, dst any) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return errors.New("config: file path is empty")
	}

	raw, err := os.ReadFile(path) //nolint:gosec // the path is operator-supplied configuration
	if err != nil {
		return fmt.Errorf("config: read %s: %w", path, err)
	}

	expanded := expandEnv(raw)

	switch ext := strings.ToLower(filepath.Ext(path)); ext {
	case ".yaml", ".yml":
		dec := yaml.NewDecoder(bytes.NewReader(expanded))
		dec.KnownFields(true)
		err := dec.Decode(dst)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("config: decode yaml %s: %w", path, err)
		}

		var extra struct{}
		if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
			return fmt.Errorf("config: decode yaml %s: unexpected extra document", path)
		}
	case ".json":
		dec := json.NewDecoder(bytes.NewReader(expanded))
		dec.DisallowUnknownFields()
		if err := dec.Decode(dst); err != nil {
			return fmt.Errorf("config: decode json %s: %w", path, err)
		}

		var extra json.RawMessage
		if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
			return fmt.Errorf("config: decode json %s: unexpected trailing data", path)
		}
	default:
		return fmt.Errorf("config: %s has unsupported extension %q (use .yaml, .yml or .json)", path, ext)
	}

	return nil
}

// ValidateList checks every entry and rejects duplicate identifiers,
// reporting all problems at once rather than stopping at the first.
func ValidateList[T Item](items []T) error {
	if len(items) == 0 {
		return errors.New("config: file contains no entries")
	}

	var errs []error
	seen := make(map[string]int, len(items))

	for i, it := range items {
		// Check validity and duplicates independently so both errors surface.
		if err := it.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("entry %d: %w", i, err))
		}

		id := it.Ident()
		if first, dup := seen[id]; dup {
			errs = append(errs, fmt.Errorf("entry %d: duplicate id %q, first used by entry %d", i, id, first))
		} else {
			seen[id] = i
		}
	}

	return errors.Join(errs...)
}
