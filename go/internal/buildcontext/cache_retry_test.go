package buildcontext

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/lakemap"
	"github.com/mathlib-initiative/cuenca/go/internal/retrymap"
)

func retryFixture(t *testing.T, change func(*retrymap.Binding)) (*CacheProfile, string) {
	t.Helper()
	b := retrymap.Binding{RequestID: "req1", Attempt: "req1-a1", Project: "rh", CacheKey: "key",
		ToolchainSHA256: strings.Repeat("d", 64), SourceSHA256: strings.Repeat("5", 64), CatalogGeneration: strings.Repeat("7", 32)}
	if change != nil {
		change(&b)
	}
	data, err := retrymap.Encode(b, map[string]string{"00000000000000b1": "00000000000000a1.ltar"})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "object")
	if err := os.WriteFile(path, data, 0400); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	expect := retrymap.Binding{RequestID: "req1", Project: "rh", CacheKey: "key", ToolchainSHA256: strings.Repeat("d", 64), SourceSHA256: strings.Repeat("5", 64)}
	return &CacheProfile{IsolateMappings: true, CacheKey: "key", Service: "cuenca", Scope: "owner/repo", CatalogGeneration: strings.Repeat("7", 32),
		RetryMap: &RetryMap{Path: path, SHA256: hex.EncodeToString(sum[:]), Expect: expect}}, path
}

// The pinned rows go into the frozen input directory and through one stock
// `lake cache add` of the profile route.
func TestRetryMapImportsIntoTheIsolatedView(t *testing.T) {
	cache, _ := retryFixture(t, nil)
	dir := t.TempDir()
	var calls [][]string
	var log bytes.Buffer
	run := func(args []string) error { calls = append(calls, args); return nil }
	if used, err := importRetryMap(Description{AttemptID: "req1-a2"}, cache, dir, run, &log); !used || err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, retryMapName)
	if len(calls) != 1 || strings.Join(calls[0], " ") != "cache add "+path+" --service=cuenca --scope=owner/repo" {
		t.Fatalf("calls %v", calls)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if m, err := lakemap.Parse(data); err != nil || m.Len() != 1 {
		t.Fatalf("not a native map: %v", err)
	}
	if !strings.Contains(log.String(), "Lake retry map import rows=1 from=req1-a1") {
		t.Fatalf("log %q", log.String())
	}
	// A failed import fails the build.
	failing := func([]string) error { return errors.New("lake failed") }
	if used, err := importRetryMap(Description{AttemptID: "req1-a2"}, cache, t.TempDir(), failing, nil); used || err == nil {
		t.Fatal("a failed import passed")
	}
	// The frozen copy of a profile keeps it.
	var frozen CacheProfile
	frozen.InheritRuntime(cache)
	if frozen.RetryMap == nil || *frozen.RetryMap != *cache.RetryMap {
		t.Fatal("the frozen profile lost the retry map")
	}
}

// Anything that does not check is a cache miss: nothing runs, the build goes on.
func TestRetryMapMissesInsteadOfTrusting(t *testing.T) {
	for name, c := range map[string]struct {
		change  func(*retrymap.Binding)
		profile func(*CacheProfile, string)
		attempt string
	}{
		"other request":    {change: func(b *retrymap.Binding) { b.RequestID = "req2" }},
		"other source":     {change: func(b *retrymap.Binding) { b.SourceSHA256 = strings.Repeat("6", 64) }},
		"other project":    {change: func(b *retrymap.Binding) { b.Project = "other" }},
		"other toolchain":  {change: func(b *retrymap.Binding) { b.ToolchainSHA256 = strings.Repeat("c", 64) }},
		"other generation": {change: func(b *retrymap.Binding) { b.CatalogGeneration = "" }},
		"this attempt":     {attempt: "req1-a1"},
		"other workspace":  {attempt: "source"},
		"shared store":     {profile: func(p *CacheProfile, _ string) { p.IsolateMappings = false }},
		"other key":        {profile: func(p *CacheProfile, _ string) { p.CacheKey = "other" }},
		"missing object":   {profile: func(p *CacheProfile, path string) { p.RetryMap.Path = path + ".gone" }},
		"other pin":        {profile: func(p *CacheProfile, _ string) { p.RetryMap.SHA256 = strings.Repeat("0", 64) }},
		"corrupt object": {profile: func(p *CacheProfile, path string) {
			os.Chmod(path, 0600)
			data, _ := os.ReadFile(path)
			data = bytes.Replace(data, []byte("a1.ltar"), []byte("a1.oltar"), 1)
			os.WriteFile(path, data, 0600)
			sum := sha256.Sum256(data)
			p.RetryMap.SHA256 = hex.EncodeToString(sum[:])
		}},
	} {
		t.Run(name, func(t *testing.T) {
			cache, path := retryFixture(t, c.change)
			if c.profile != nil {
				c.profile(cache, path)
			}
			d := Description{AttemptID: "req1-a2"}
			switch c.attempt {
			case "source":
				d.SourceSHA256 = strings.Repeat("6", 64)
			case "":
			default:
				d.AttemptID = c.attempt
			}
			var log bytes.Buffer
			run := func([]string) error { t.Fatal("a refused retry map ran Lake"); return nil }
			if used, err := importRetryMap(d, cache, t.TempDir(), run, &log); used || err != nil || !strings.Contains(log.String(), "retry map not used") {
				t.Fatalf("%v %q", err, log.String())
			}
		})
	}
	// Without a retry map nothing happens.
	cache, _ := retryFixture(t, nil)
	cache.RetryMap = nil
	if used, err := importRetryMap(Description{}, cache, t.TempDir(), func([]string) error { t.Fatal("ran"); return nil }, nil); used || err != nil {
		t.Fatal(err)
	}
}
