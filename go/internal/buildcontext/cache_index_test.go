package buildcontext

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/btrfs"
)

const indexSystemConfig = `
[[cache.service]]
name = "public"
kind = "s3"
artifactEndpoint = "https://example.invalid/public"
revisionEndpoint = "https://example.invalid/public"

[[cache.service]]
name = "private"
kind = "s3"
artifactEndpoint = "https://example.invalid/private"
revisionEndpoint = "https://example.invalid/private"
`

func indexTestProfile(t *testing.T, p *CacheProfile, workspace string) {
	t.Helper()
	writeCacheTestFile(t, filepath.Join(workspace, "lakefile.toml"), "name = 'tree'\n", 0600)
	writeCacheTestFile(t, p.Config, indexSystemConfig, 0600)
	p.ConfigSHA256 = mappingPin(indexSystemConfig)
	p.IsolateMappings = true
	p.Service, p.Scope = "private", "cuenca/tree"
	p.Mappings = []CacheMapping{
		{Service: "public", Scope: "tree/base", SHA256: mappingPin("base\n")},
		{Service: "public", Scope: "tree/overlay", SHA256: mappingPin("overlay\n")},
		{SHA256: mappingPin("private\n")},
	}
	for i, value := range []string{"base\n", "overlay\n", "private\n"} {
		p.Mappings[i].Path = filepath.Join(filepath.Dir(p.Config), "map-"+strings.TrimSpace(value))
		writeCacheTestFile(t, p.Mappings[i].Path, value, 0600)
	}
}

func TestPublicMappingIndexKeyTracksRootAndOrderedPublicRoutes(t *testing.T) {
	dir := t.TempDir()
	c := Description{Workspace: dir, CacheKey: "env", Toolchain: Toolchain{Lean: "lean", Lake: "lake", Platform: "platform"}}
	p := CacheProfile{Config: filepath.Join(dir, "system.toml")}
	indexTestProfile(t, &p, dir)
	initial, prefix := mappingIndexKey(c, &p, p.Config)
	if !DigestValid(initial) || prefix != 2 {
		t.Fatalf("initial cache identity = %q, prefix = %d", initial, prefix)
	}
	changes := []struct {
		name   string
		change func(*Description, *CacheProfile)
		same   bool
	}{
		{"source", func(c *Description, _ *CacheProfile) { c.SourceSHA256 = mappingPin("another source") }, true},
		{"private tail", func(_ *Description, p *CacheProfile) { p.Mappings[2].SHA256 = mappingPin("another private map") }, true},
		{"public order", func(_ *Description, p *CacheProfile) { p.Mappings[0], p.Mappings[1] = p.Mappings[1], p.Mappings[0] }, false},
		{"public digest", func(_ *Description, p *CacheProfile) { p.Mappings[1].SHA256 = mappingPin("another public map") }, false},
		{"public route", func(_ *Description, p *CacheProfile) { p.Mappings[0].Scope = "tree/other" }, false},
		{"config", func(_ *Description, p *CacheProfile) { p.ConfigSHA256 = mappingPin("another system config") }, false},
		{"environment", func(c *Description, _ *CacheProfile) { c.CacheKey = "other env" }, false},
		{"toolchain", func(c *Description, _ *CacheProfile) { c.Toolchain.Lake = "another Lake" }, false},
	}
	for _, tc := range changes {
		t.Run(tc.name, func(t *testing.T) {
			desc, profile := c, p
			profile.Mappings = append([]CacheMapping(nil), p.Mappings...)
			tc.change(&desc, &profile)
			got, count := mappingIndexKey(desc, &profile, profile.Config)
			if count != 2 || (got == initial) != tc.same {
				t.Fatalf("key = %q, prefix = %d, unchanged = %t", got, count, got == initial)
			}
		})
	}
	for _, root := range []string{"name = 'tree' \n", "name = 'other'\n"} {
		writeCacheTestFile(t, filepath.Join(dir, "lakefile.toml"), root, 0600)
		if got, count := mappingIndexKey(c, &p, p.Config); count != 2 || got == initial {
			t.Fatalf("root TOML bytes did not invalidate the cache: %q, %d", got, count)
		}
	}
}

// A profile with only its own root map has an empty public prefix and still
// has an index identity, so its private generation is reused.
func TestMappingIndexKeyAllowsAnEmptyPublicPrefix(t *testing.T) {
	dir := t.TempDir()
	c := Description{Workspace: dir, CacheKey: "env"}
	p := CacheProfile{Config: filepath.Join(dir, "system.toml")}
	indexTestProfile(t, &p, dir)
	full, _ := mappingIndexKey(c, &p, p.Config)
	p.Mappings = p.Mappings[2:]
	key, prefix := mappingIndexKey(c, &p, p.Config)
	if !DigestValid(key) || prefix != 0 || key == full {
		t.Fatalf("single root map: key %q, prefix %d", key, prefix)
	}
	p.Mappings[0].SHA256 = mappingPin("another private map")
	if again, _ := mappingIndexKey(c, &p, p.Config); again != key {
		t.Fatal("a change to the private map changed the public identity")
	}
	if tail := preparePrivateTail(&p, key, prefix, []string{p.Mappings[0].Path}, dir); tail.key == "" || len(tail.digests) != 1 {
		t.Fatalf("single root map has no private tail: %+v", tail)
	}
	p.Mappings = nil
	if key, _ := mappingIndexKey(c, &p, p.Config); key != "" {
		t.Fatal("a profile without maps has an index identity")
	}
}

func TestPublicMappingIndexExcludedShapes(t *testing.T) {
	dir := t.TempDir()
	c := Description{Workspace: dir}
	p := CacheProfile{Config: filepath.Join(dir, "system.toml")}
	indexTestProfile(t, &p, dir)
	for _, tc := range []struct {
		name   string
		change func(*CacheProfile)
	}{
		{"shared mappings", func(p *CacheProfile) { p.IsolateMappings = false }},
		{"non-root package", func(p *CacheProfile) { p.Mappings[0].Package = "mathlib" }},
		{"undeclared service", func(p *CacheProfile) { p.Mappings[0].Service = "unlisted" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := p
			profile.Mappings = append([]CacheMapping(nil), p.Mappings...)
			tc.change(&profile)
			if key, n := mappingIndexKey(c, &profile, profile.Config); key != "" || n != 0 {
				t.Fatalf("unsupported profile got key %q and prefix %d", key, n)
			}
		})
	}
	for _, config := range []string{
		"# [[cache.service]]\n# name = 'public'\n",
		"[[CACHE.service]]\nname = 'public'\n",
		"[[cache.service]]\nName = 'public'\n",
	} {
		writeCacheTestFile(t, p.Config, config, 0600)
		if key, _ := mappingIndexKey(c, &p, p.Config); key != "" {
			t.Fatalf("a service absent from the exact TOML keys enabled the index: %s", config)
		}
	}
	writeCacheTestFile(t, p.Config, indexSystemConfig, 0600)
	if err := os.Symlink("missing", filepath.Join(dir, "lakefile.lean")); err != nil {
		t.Fatal(err)
	}
	if key, _ := mappingIndexKey(c, &p, p.Config); key != "" {
		t.Fatal("an alternate root config enabled the index")
	}
}

func indexTestLake(t *testing.T, toolchain string) {
	t.Helper()
	writeCacheTestFile(t, filepath.Join(toolchain, "bin", "lake"), `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo fixture-lake; exit 0; fi
shift
printf '%s|%s\n' "$1" "$LAKE_CACHE_DIR" >> "$CACHE_TEST_CALLS"
if [ "$1" = cache ]; then
  cat "$3" >> "$CACHE_TEST_IMPORTED"
  mkdir -p "$LAKE_CACHE_DIR/outputs/tree"
  cat "$3" > "$LAKE_CACHE_DIR/outputs/tree/key.json"
else
  cat "$LAKE_CACHE_DIR/outputs/tree/key.json" > "$3"
fi
`, 0700)
}

func TestPublicMappingIndexFallbackKeepsImportOrder(t *testing.T) {
	desc, p, outputs, tc := cacheBuildFixture(t)
	dir := filepath.Dir(desc)
	workspace := filepath.Join(dir, "work")
	indexTestProfile(t, p, workspace)
	writeCacheTestFile(t, filepath.Join(workspace, "lakefile.lean"), "alternate configuration\n", 0600)
	indexTestLake(t, tc)
	base := indexTestEnvironment(dir)
	var log bytes.Buffer
	if err := buildWithCache(t.Context(), desc, nil, base, p, outputs, &log, &log); err != nil {
		t.Fatal(err)
	}
	if got := readIndexTestText(t, filepath.Join(dir, "imported")); got != "base\noverlay\nprivate\n" {
		t.Fatalf("public and private imports changed order: %q", got)
	}
	if got := readIndexTestText(t, outputs); got != "private\n" {
		t.Fatalf("private mapping did not override the public mapping: %q", got)
	}
	if !strings.Contains(log.String(), "index=fallback") || !strings.Contains(readIndexTestText(t, filepath.Join(dir, "calls")), "lake-cache-inputs-") {
		t.Fatal("fallback did not use the standard private cache view")
	}
}

func TestPublicMappingIndexBtrfsReusesSealedPrefix(t *testing.T) {
	desc, p, outputs, tc := cacheBuildFixture(t)
	dir := filepath.Dir(desc)
	if !btrfs.Supported(dir) {
		t.Skip("test requires a Btrfs temporary directory")
	}
	indexTestProfile(t, p, filepath.Join(dir, "work"))
	indexTestLake(t, tc)
	cleanupMappingIndexTrees(t, p.Directory)
	for _, name := range []string{publicIndexStage, publicIndexWork, privateIndexStage} {
		stale := filepath.Join(p.Directory, name, "outputs")
		if err := os.MkdirAll(filepath.Dir(stale), 0700); err != nil {
			t.Fatal(err)
		}
		if err := btrfs.Create(stale); err != nil {
			t.Fatal(err)
		}
		writeCacheTestFile(t, filepath.Join(stale, "tree", "key.json"), "unpublished\n", 0600)
	}
	base := indexTestEnvironment(dir)
	var log bytes.Buffer
	if err := buildWithCache(t.Context(), desc, nil, base, p, outputs, &log, &log); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "index=miss prefix_maps=2 tail_maps=1") {
		t.Fatalf("first build did not index the prefix: %s", &log)
	}
	sealed := filepath.Join(p.Directory, publicIndexName, "outputs")
	if readOnly, err := btrfs.ReadOnly(sealed); err != nil || !readOnly {
		t.Fatalf("published outputs are not read-only: %t, %v", readOnly, err)
	}
	if got := readIndexTestText(t, filepath.Join(sealed, "tree", "key.json")); got != "overlay\n" {
		t.Fatalf("public generation contains private or out-of-order data: %q", got)
	}
	if got := readIndexTestText(t, outputs); got != "private\n" {
		t.Fatalf("first build lost its private override: %q", got)
	}
	writeCacheTestFile(t, p.Mappings[2].Path, "new private\n", 0600)
	p.Mappings[2].SHA256 = mappingPin("new private\n")
	log.Reset()
	forgetWorkspaceMaps(t, desc)
	if err := buildWithCache(t.Context(), desc, nil, base, p, outputs, &log, &log); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "index=hit prefix_maps=2 tail_maps=1") {
		t.Fatalf("second build did not reuse the prefix: %s", &log)
	}
	if got := readIndexTestText(t, filepath.Join(dir, "imported")); got != "base\noverlay\nprivate\nnew private\n" {
		t.Fatalf("second build did not import only the new tail: %q", got)
	}
	if got := readIndexTestText(t, outputs); got != "new private\n" {
		t.Fatalf("second build lost its private override: %q", got)
	}
	if got := readIndexTestText(t, filepath.Join(sealed, "tree", "key.json")); got != "overlay\n" {
		t.Fatalf("second build altered the sealed index: %q", got)
	}
	writeCacheTestFile(t, p.Mappings[1].Path, "new public\n", 0600)
	p.Mappings[1].SHA256 = mappingPin("new public\n")
	log.Reset()
	forgetWorkspaceMaps(t, desc)
	if err := buildWithCache(t.Context(), desc, nil, base, p, outputs, &log, &log); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "index=miss prefix_maps=2 tail_maps=1") {
		t.Fatalf("changed public map reused the old index: %s", &log)
	}
	if got := readIndexTestText(t, filepath.Join(sealed, "tree", "key.json")); got != "new public\n" {
		t.Fatalf("old public generation survived the map change: %q", got)
	}
	if got := readIndexTestText(t, outputs); got != "new private\n" {
		t.Fatalf("regenerated prefix overrode the private map: %q", got)
	}
	for _, name := range []string{publicIndexStage, publicIndexWork, privateIndexStage} {
		if _, err := os.Lstat(filepath.Join(p.Directory, name)); !os.IsNotExist(err) {
			t.Fatalf("staging directory %s remains: %v", name, err)
		}
	}
}

// forgetWorkspaceMaps removes the record of the last build's maps, so that the
// next build of the fixture workspace imports as a new workspace does.
func forgetWorkspaceMaps(t *testing.T, description string) {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(filepath.Dir(description), TemplateMaps)); err != nil {
		t.Fatal(err)
	}
}

func indexTestEnvironment(dir string) []string {
	return append(os.Environ(), "LAKE_DIST_PRODUCED_LOG="+filepath.Join(dir, "produced.log"),
		"CACHE_TEST_CALLS="+filepath.Join(dir, "calls"), "CACHE_TEST_IMPORTED="+filepath.Join(dir, "imported"))
}

func readIndexTestText(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}
