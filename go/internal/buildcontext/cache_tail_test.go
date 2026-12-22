package buildcontext

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/btrfs"
)

const tailHeader = "\"2026-03-17\"\n"

func tailLine(n int, value string) string {
	return fmt.Sprintf("[\"%016x\",{\"v\":\"%s\"}]\n", n, value)
}

// lakeCacheAdd is an independent model of stock lake cache add: line 1 is the
// header, and every later line ["hash", out, ...] overwrites the output file
// of its hash. Lake skips a line that it cannot parse.
func lakeCacheAdd(tree map[string]string, data string) {
	lines := strings.Split(data, "\n")
	for _, line := range lines[1:] {
		var fields []any
		if json.Unmarshal([]byte(line), &fields) != nil || len(fields) < 2 {
			continue
		}
		hash, ok := fields[0].(string)
		if !ok {
			continue
		}
		out, _ := json.Marshal(fields[1])
		tree[hash] = string(out)
	}
}

func lakeImport(maps ...string) map[string]string {
	tree := map[string]string{}
	for _, data := range maps {
		lakeCacheAdd(tree, data)
	}
	return tree
}

func byteMaps(maps []string) [][]byte {
	var out [][]byte
	for _, data := range maps {
		out = append(out, []byte(data))
	}
	return out
}

// A delta on top of the old generation must give the tree of a full import.
func TestTailMapDeltaMatchesFullImport(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	randomMap := func(keys []int) string {
		var b strings.Builder
		b.WriteString(tailHeader)
		for _, k := range keys {
			b.WriteString(tailLine(k, fmt.Sprint("v", r.IntN(3))))
		}
		return b.String()
	}
	for round := range 500 {
		prefix := randomMap([]int{r.IntN(12), r.IntN(12), r.IntN(12)})
		var old []string
		seen := map[int]bool{}
		for range 1 + r.IntN(2) {
			var keys []int
			for range r.IntN(6) {
				k := r.IntN(12)
				keys, seen[k] = append(keys, k), true
			}
			old = append(old, randomMap(keys))
		}
		// The new tail keeps every old key, changes some values, adds some
		// keys, repeats some keys, and may split the maps differently.
		keys := slices.Sorted(maps.Keys(seen))
		for range r.IntN(4) {
			keys = append(keys, r.IntN(16))
		}
		r.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })
		split := r.IntN(len(keys) + 1)
		current := []string{randomMap(keys[:split]), randomMap(keys[split:])}
		delta, entries, reason := tailMapDelta(byteMaps(old), byteMaps(current))
		if reason != "" {
			t.Fatalf("round %d: delta refused: %s", round, reason)
		}
		got := lakeImport(append([]string{prefix}, old...)...)
		if entries > 0 {
			if n := strings.Count(string(delta), "\n") - 1; n != entries {
				t.Fatalf("round %d: delta has %d lines for %d entries", round, n, entries)
			}
			lakeCacheAdd(got, string(delta))
		} else if delta != nil {
			t.Fatalf("round %d: empty delta has data", round)
		}
		want := lakeImport(append([]string{prefix}, current...)...)
		if !maps.Equal(got, want) {
			t.Fatalf("round %d: delta tree differs from full import\nold=%q\nnew=%q\ndelta=%q", round, old, current, delta)
		}
	}
}

func TestTailMapDeltaEntries(t *testing.T) {
	old := []string{tailHeader + tailLine(1, "a") + tailLine(2, "a")}
	current := []string{tailHeader + tailLine(1, "a") + tailLine(2, "b"), tailHeader + tailLine(3, "c") + tailLine(3, "d")}
	delta, entries, reason := tailMapDelta(byteMaps(old), byteMaps(current))
	if reason != "" || entries != 2 {
		t.Fatalf("entries = %d, reason = %q", entries, reason)
	}
	if want := tailHeader + tailLine(2, "b") + tailLine(3, "d"); string(delta) != want {
		t.Fatalf("delta = %q, want %q", delta, want)
	}
	// The same entries in another map layout need no import.
	same := []string{tailHeader + tailLine(1, "a"), tailHeader + tailLine(2, "a")}
	if delta, entries, reason := tailMapDelta(byteMaps(old), byteMaps(same)); reason != "" || entries != 0 || delta != nil {
		t.Fatalf("unchanged entries gave delta %q, %d, %q", delta, entries, reason)
	}
}

// Every shape that a delta cannot reproduce exactly falls back to a full import.
func TestTailMapDeltaRefusesUncertainShapes(t *testing.T) {
	old := tailHeader + tailLine(1, "a") + tailLine(2, "a")
	for name, current := range map[string]string{
		"removed hash":      tailHeader + tailLine(1, "a"),
		"other header":      "\"2027-01-01\"\n" + tailLine(1, "a") + tailLine(2, "a"),
		"missing header":    "",
		"empty line":        tailHeader + tailLine(1, "a") + "\n" + tailLine(2, "a"),
		"carriage return":   tailHeader + tailLine(1, "a") + strings.TrimSuffix(tailLine(2, "a"), "\n") + "\r\n",
		"uppercase hash":    tailHeader + tailLine(1, "a") + tailLine(2, "a") + "[\"00000000000000AB\",{}]\n",
		"short hash":        tailHeader + tailLine(1, "a") + tailLine(2, "a") + "[\"0abc\",{}]\n",
		"numeric hash":      tailHeader + tailLine(1, "a") + tailLine(2, "a") + "[12,{}]\n",
		"escaped hash":      tailHeader + tailLine(1, "a") + tailLine(2, "a") + "[\"\\u0030000000000000003\",{}]\n",
		"no output":         tailHeader + tailLine(1, "a") + tailLine(2, "a") + "[\"0000000000000003\"]\n",
		"not compact":       tailHeader + tailLine(1, "a") + tailLine(2, "a") + "[\"0000000000000003\", {}]\n",
		"invalid JSON":      tailHeader + tailLine(1, "a") + tailLine(2, "a") + "[\"0000000000000003\",\n",
		"invalid UTF-8":     tailHeader + tailLine(1, "a") + tailLine(2, "a") + "[\"0000000000000003\",\"\xff\"]\n",
		"object not array":  tailHeader + tailLine(1, "a") + tailLine(2, "a") + "{\"0000000000000003\":{}}\n",
		"hash line in head": tailLine(1, "a") + tailLine(2, "a"),
	} {
		t.Run(name, func(t *testing.T) {
			delta, entries, reason := tailMapDelta(byteMaps([]string{old}), byteMaps([]string{current}))
			if reason == "" {
				t.Fatalf("uncertain tail gave delta %q with %d entries", delta, entries)
			}
		})
	}
	// A stored map in an uncertain shape also stops the delta.
	if _, _, reason := tailMapDelta(byteMaps([]string{tailHeader + "[1,{}]\n"}), byteMaps([]string{old})); reason == "" {
		t.Fatal("uncertain stored tail gave a delta")
	}
}

func TestPrivateIndexKeySeparatesRoutes(t *testing.T) {
	p := CacheProfile{Service: "private", Scope: "cuenca/tree"}
	key := privateIndexKey(mappingPin("public"), &p)
	if !DigestValid(key) || key == mappingPin("public") {
		t.Fatalf("invalid private key %q", key)
	}
	for _, change := range []func(*CacheProfile, *string){
		func(p *CacheProfile, _ *string) { p.Service = "other" },
		func(p *CacheProfile, _ *string) { p.Scope = "cuenca/other" },
		func(_ *CacheProfile, public *string) { *public = mappingPin("other public") },
	} {
		profile, public := p, mappingPin("public")
		change(&profile, &public)
		if privateIndexKey(public, &profile) == key {
			t.Fatal("a different route or public prefix reused the private key")
		}
	}
}

// tailTestLake models stock lake cache add closely enough for the index: one
// output file per input hash, with the route in its contents. The build dumps
// the outputs tree into the output map and then writes an output of its own.
func tailTestLake(t *testing.T, toolchain string) {
	t.Helper()
	writeCacheTestFile(t, filepath.Join(toolchain, "bin", "lake"), `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo fixture-lake; exit 0; fi
shift
printf '%s|%s|%s\n' "$1" "$LAKE_CACHE_DIR" "${3:-}" >> "$CACHE_TEST_CALLS"
mkdir -p "$LAKE_CACHE_DIR/outputs/tree"
if [ "$1" = cache ]; then
  if [ "${CACHE_TEST_IMPORT_FAIL:-}" = yes ]; then exit 19; fi
  sed 1d "$3" | while IFS= read -r line; do
    hash=$(printf '%s' "$line" | cut -c3-18)
    printf '%s %s %s\n' "$4" "$5" "$line" > "$LAKE_CACHE_DIR/outputs/tree/$hash.json"
  done
else
  echo '"2026-03-17"' > "$3"
  for f in "$LAKE_CACHE_DIR"/outputs/tree/*.json; do
    if [ -e "$f" ]; then printf '%s ' "${f##*/}"; cat "$f"; fi
  done >> "$3"
  printf 'built\n' > "$LAKE_CACHE_DIR/outputs/tree/built.json"
fi
`, 0700)
}

func setTestMap(t *testing.T, p *CacheProfile, i int, data string) {
	t.Helper()
	writeCacheTestFile(t, p.Mappings[i].Path, data, 0600)
	p.Mappings[i].SHA256 = mappingPin(data)
}

func cleanupMappingIndexTrees(t *testing.T, directory string) {
	t.Helper()
	for _, name := range []string{publicIndexName, publicIndexStage, publicIndexWork, privateIndexName, privateIndexStage} {
		indexDir := filepath.Join(directory, name)
		t.Cleanup(func() {
			if err := removeMappingIndexTree(indexDir); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestPrivateMappingIndexBtrfsDeltaMatchesFullImport(t *testing.T) {
	desc, p, outputs, tc := cacheBuildFixture(t)
	dir := filepath.Dir(desc)
	if !btrfs.Supported(dir) {
		t.Skip("test requires a Btrfs temporary directory")
	}
	indexTestProfile(t, p, filepath.Join(dir, "work"))
	tailTestLake(t, tc)
	cleanupMappingIndexTrees(t, p.Directory)
	setTestMap(t, p, 0, tailHeader+tailLine(1, "base")+tailLine(2, "base"))
	setTestMap(t, p, 1, tailHeader+tailLine(2, "overlay")+tailLine(3, "overlay"))
	generation := filepath.Join(p.Directory, privateIndexName)
	calls := filepath.Join(dir, "calls")
	var log bytes.Buffer
	build := func(tail string, extra ...string) (string, error) {
		t.Helper()
		setTestMap(t, p, 2, tail)
		forgetWorkspaceMaps(t, desc)
		log.Reset()
		if err := os.Remove(calls); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		err := buildWithCache(t.Context(), desc, nil, append(indexTestEnvironment(dir), extra...), p, outputs, &log, &log)
		if err != nil {
			return "", err
		}
		return readIndexTestText(t, outputs), nil
	}
	mustBuild := func(tail, mode string) string {
		t.Helper()
		dump, err := build(tail)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(log.String(), "index="+mode+" ") {
			t.Fatalf("want index=%s: %s", mode, &log)
		}
		return dump
	}
	sealedWithoutBuildOutputs := func() {
		t.Helper()
		if readOnly, err := btrfs.ReadOnly(filepath.Join(generation, "outputs")); err != nil || !readOnly {
			t.Fatalf("private generation is not sealed: %t, %v", readOnly, err)
		}
		if _, err := os.Lstat(filepath.Join(generation, "outputs", "tree", "built.json")); !os.IsNotExist(err) {
			t.Fatalf("a build output entered the private generation: %v", err)
		}
	}

	first := tailHeader + tailLine(3, "p1") + tailLine(4, "p1")
	mustBuild(first, "miss")
	sealedWithoutBuildOutputs()

	// A cumulative tail with one changed and one new hash imports two entries.
	second := tailHeader + tailLine(3, "p1") + tailLine(4, "p2") + tailLine(5, "p2")
	delta := mustBuild(second, tailDelta)
	if !strings.Contains(log.String(), "delta_entries=2 ") || strings.Count(readIndexTestText(t, calls), privateDeltaFile) != 1 {
		t.Fatalf("delta was not imported once: %s\n%s", &log, readIndexTestText(t, calls))
	}
	sealedWithoutBuildOutputs()

	// The same request after a full import of the same maps gives the same tree.
	if err := removeMappingIndexTree(generation); err != nil {
		t.Fatal(err)
	}
	if full := mustBuild(second, "hit"); full != delta {
		t.Fatalf("delta tree differs from full import:\ndelta: %s\nfull:  %s", delta, full)
	}
	if repeat := mustBuild(second, tailHit); repeat != delta || strings.Contains(readIndexTestText(t, calls), "cache|") {
		t.Fatalf("tail hit imported maps or changed the tree: %s\n%s", repeat, readIndexTestText(t, calls))
	}

	// A hash that leaves the tail needs the public prefix again.
	removed := tailHeader + tailLine(3, "p1") + tailLine(5, "p2")
	dump := mustBuild(removed, "hit")
	if !strings.Contains(log.String(), "an input hash left the tail") || strings.Contains(dump, fmt.Sprintf("%016x.json", 4)) {
		t.Fatalf("removed hash survived: %s\n%s", &log, dump)
	}

	// A corrupted stored map is not used for a delta.
	writeCacheTestFile(t, filepath.Join(generation, privateMapsDir, tailMapName(0)), tailHeader, 0600)
	added := removed + tailLine(6, "p3")
	if dump := mustBuild(added, "hit"); !strings.Contains(log.String(), "digest mismatch") || !strings.Contains(dump, fmt.Sprintf("%016x.json", 6)) {
		t.Fatalf("corrupted stored map was used: %s\n%s", &log, dump)
	}

	// A failed delta import fails the build and leaves the generation as it was.
	record := readIndexTestText(t, filepath.Join(generation, privateTailFile))
	failed := added + tailLine(7, "p4")
	if _, err := build(failed, "CACHE_TEST_IMPORT_FAIL=yes"); err == nil {
		t.Fatal("failed delta import was ignored")
	}
	if got := readIndexTestText(t, filepath.Join(generation, privateTailFile)); got != record {
		t.Fatalf("failed import changed the generation: %s", got)
	}
	recovered := mustBuild(failed, tailDelta)
	if !strings.Contains(log.String(), "delta_entries=1 ") || !strings.Contains(recovered, fmt.Sprintf("%016x.json", 7)) {
		t.Fatalf("next build did not recover: %s\n%s", &log, recovered)
	}
	sealedWithoutBuildOutputs()
	for _, name := range []string{publicIndexWork, publicIndexStage, privateIndexStage} {
		if _, err := os.Lstat(filepath.Join(p.Directory, name)); !os.IsNotExist(err) {
			t.Fatalf("%s remains: %v", name, err)
		}
	}

	// Another private route never receives this route's tail.
	p.Scope = "cuenca/other"
	dump = mustBuild(failed, "hit")
	if !strings.Contains(log.String(), "private mapping index not reused: different key") || strings.Contains(dump, "--scope=cuenca/tree") {
		t.Fatalf("another route reused the private generation: %s\n%s", &log, dump)
	}
}

// A project whose profile has only its own root map gets the private index.
func TestPrivateMappingIndexBtrfsSingleRootMap(t *testing.T) {
	desc, p, outputs, tc := cacheBuildFixture(t)
	dir := filepath.Dir(desc)
	if !btrfs.Supported(dir) {
		t.Skip("test requires a Btrfs temporary directory")
	}
	indexTestProfile(t, p, filepath.Join(dir, "work"))
	p.Mappings = p.Mappings[2:]
	tailTestLake(t, tc)
	cleanupMappingIndexTrees(t, p.Directory)
	calls := filepath.Join(dir, "calls")
	var log bytes.Buffer
	build := func(tail, mode string) string {
		t.Helper()
		setTestMap(t, p, 0, tail)
		forgetWorkspaceMaps(t, desc)
		log.Reset()
		if err := os.Remove(calls); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if err := buildWithCache(t.Context(), desc, nil, indexTestEnvironment(dir), p, outputs, &log, &log); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(log.String(), "index="+mode+" prefix_maps=0 tail_maps=1 ") {
			t.Fatalf("want index=%s: %s", mode, &log)
		}
		return readIndexTestText(t, outputs)
	}
	first := tailHeader + tailLine(1, "p1") + tailLine(2, "p1")
	// A build that does not publish runs the import and seals nothing.
	setTestMap(t, p, 0, first)
	unpublished := *p
	unpublished.Sandbox = &LakeSandbox{}
	c, err := Load(desc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(p.Directory, 0700); err != nil {
		t.Fatal(err)
	}
	imported, cleanup, err := importMappings(c, &unpublished, p.Config, []string{p.Mappings[0].Path}, t.TempDir(), filepath.Join(dir, "no-record"), true,
		func(string) {}, func([]string) error { return nil }, &log)
	cleanup()
	if err != nil || imported.mode != "miss" {
		t.Fatalf("import of an unpublished build: %+v %v\n%s", imported, err, &log)
	}
	if _, err := os.Lstat(filepath.Join(p.Directory, privateIndexName)); !os.IsNotExist(err) {
		t.Fatalf("an unpublished build sealed a generation: %v", err)
	}
	full := build(first, "miss")
	if _, err := os.Lstat(filepath.Join(p.Directory, publicIndexName)); !os.IsNotExist(err) {
		t.Fatalf("an empty prefix published a public generation: %v", err)
	}
	if readOnly, err := btrfs.ReadOnly(filepath.Join(p.Directory, privateIndexName, "outputs")); err != nil || !readOnly {
		t.Fatalf("private generation is not sealed: %t, %v", readOnly, err)
	}
	if repeat := build(first, tailHit); repeat != full || strings.Contains("\n"+readIndexTestText(t, calls), "\ncache|") {
		t.Fatalf("tail hit imported maps or changed the tree: %s\n%s", repeat, readIndexTestText(t, calls))
	}
	second := first + tailLine(3, "p2")
	delta := build(second, tailDelta)
	if !strings.Contains(log.String(), "delta_entries=1 ") || strings.Count(readIndexTestText(t, calls), privateDeltaFile) != 1 {
		t.Fatalf("delta was not imported once: %s\n%s", &log, readIndexTestText(t, calls))
	}
	if err := removeMappingIndexTree(filepath.Join(p.Directory, privateIndexName)); err != nil {
		t.Fatal(err)
	}
	if again := build(second, "miss"); again != delta {
		t.Fatalf("delta tree differs from full import:\ndelta: %s\nfull:  %s", delta, again)
	}
}
