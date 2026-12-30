package plugins

import (
	"fmt"
	"io/fs"
	"path"
	"strings"
)

// LoadAll returns every embedded plugin catalog keyed by version.
func LoadAll() (map[string]*Catalog, error) {
	entries, err := fs.ReadDir(dataFS, "data")
	if err != nil {
		return nil, fmt.Errorf("read plugin catalog data dir: %w", err)
	}
	out := make(map[string]*Catalog, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		version := strings.TrimSuffix(e.Name(), ".yaml")
		body, err := fs.ReadFile(dataFS, path.Join("data", e.Name()))
		if err != nil {
			return nil, fmt.Errorf("read plugin catalog %s: %w", e.Name(), err)
		}
		cat, err := parseVersion(version, body, map[string]bool{})
		if err != nil {
			return nil, err
		}
		out[version] = cat
	}
	return out, nil
}
