package buildcontext

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/mathlib-initiative/cuenca/go/internal/lakemap"
	"github.com/mathlib-initiative/cuenca/go/internal/retrymap"
)

// RetryMap is the retry map that an attempt's spec pins (attempt.Spec
// RetryMapSHA256): a source object on this machine, and the binding that it
// must have. Expect.Attempt and Expect.CatalogGeneration are not compared:
// the map names the attempt before this one, and the build's profile gives
// the generation.
type RetryMap struct {
	Path   string
	SHA256 string
	Expect retrymap.Binding
}

// retryMapName is the file of the rows in the build's frozen input directory.
const retryMapName = "retry-map.jsonl"

// readRetryMap reads and checks the pinned retry map, or gives the reason
// why the build does not use it.
func readRetryMap(r *RetryMap, cache *CacheProfile, c Description) (retrymap.Map, string) {
	if !cache.IsolateMappings {
		return retrymap.Map{}, "the build has no isolated cache view"
	}
	data, err := readCacheFile(r.Path, retrymap.MaxBytes)
	if err != nil {
		return retrymap.Map{}, "the retry map is not on this machine"
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != r.SHA256 {
		return retrymap.Map{}, "the retry map differs from its pin"
	}
	m, err := retrymap.Decode(data)
	if err != nil {
		return retrymap.Map{}, err.Error()
	}
	got, want := m.Binding, r.Expect
	got.Attempt, got.CatalogGeneration, want.Attempt, want.CatalogGeneration = "", "", "", ""
	switch {
	case got != want || m.CacheKey != cache.CacheKey || c.SourceSHA256 != "" && m.SourceSHA256 != c.SourceSHA256:
		return retrymap.Map{}, "the retry map belongs to another request, source, project or toolchain"
	case m.Attempt == c.AttemptID:
		return retrymap.Map{}, "the retry map names this attempt"
	case m.CatalogGeneration != cache.CatalogGeneration:
		return retrymap.Map{}, "the retry map belongs to another catalog generation"
	case len(m.Rows) == 0:
		return retrymap.Map{}, "the retry map is empty"
	}
	return m, ""
}

// importRetryMap adds the rows of the pinned retry map with one stock `lake
// cache add` into the build's isolated view, after importMappings. The view is
// private to this build: the index generations are sealed before, and the
// workspace map record (recordWorkspaceMaps) names only the profile's maps, so
// the rows enter no index, no template record and no profile. The retry asks
// Lake to record all outputs it uses, including restores. A map that is missing
// or does not check is a cache miss; a failed import fails the build, as any
// import does.
func importRetryMap(c Description, cache *CacheProfile, dir string, run func([]string) error, stderr io.Writer) (bool, error) {
	if cache.RetryMap == nil {
		return false, nil
	}
	m, reason := readRetryMap(cache.RetryMap, cache, c)
	if reason != "" {
		cacheIndexLog(stderr, "retry map not used: %s", reason)
		return false, nil
	}
	path := filepath.Join(dir, retryMapName)
	if err := os.WriteFile(path, m.LakeMap(lakemap.Schema), 0600); err != nil {
		return false, err
	}
	// The same route as an imported delta: root-package rows of the profile.
	if err := run(CacheMapping{}.addArguments(path, cache)); err != nil {
		return false, fmt.Errorf("import Lake retry map: %w", err)
	}
	cacheIndexLog(stderr, "Lake retry map import rows=%d from=%s", len(m.Rows), m.Attempt)
	return true, nil
}
