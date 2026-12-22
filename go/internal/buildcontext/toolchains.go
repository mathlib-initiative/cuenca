package buildcontext

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
)

var cacheKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,300}$`)
var toolchainPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+:[A-Za-z0-9_.-]+$`)

// CacheKeyValid checks a cache namespace that is also one path component.
func CacheKeyValid(s string) bool {
	return s != "." && s != ".." && cacheKeyPattern.MatchString(s)
}

// ToolchainEntry pins one archive. Directory is present only on a host.
type ToolchainEntry struct {
	CacheKey  string `json:"cache_key"`
	SHA256    string `json:"sha256"`
	Directory string `json:"directory,omitempty"`
}

type ToolchainTable map[string]ToolchainEntry

func (t ToolchainTable) Validate(host bool) error {
	if len(t) == 0 {
		return fmt.Errorf("toolchains must not be empty")
	}
	keys := map[string]bool{}
	for pin, entry := range t {
		if !toolchainPattern.MatchString(pin) || !CacheKeyValid(entry.CacheKey) || !DigestValid(entry.SHA256) || keys[entry.CacheKey] {
			return fmt.Errorf("invalid or duplicate toolchain entry %q", pin)
		}
		if host && (!filepath.IsAbs(entry.Directory) || filepath.Clean(entry.Directory) != entry.Directory) || !host && entry.Directory != "" {
			return fmt.Errorf("toolchain %q has an invalid directory", pin)
		}
		keys[entry.CacheKey] = true
	}
	return nil
}

func LoadToolchains(path string) (ToolchainTable, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var table ToolchainTable
	if err := Decode(f, &table); err != nil {
		return nil, err
	}
	return table, table.Validate(true)
}

func (t ToolchainTable) ForCacheKey(key string) (ToolchainEntry, bool) {
	for _, entry := range t {
		if entry.CacheKey == key {
			return entry, true
		}
	}
	return ToolchainEntry{}, false
}
