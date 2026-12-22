package buildcontext

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/frontend"
	"github.com/mathlib-initiative/cuenca/go/internal/frontend/frontendtest"
)

func writeCacheTestFile(t *testing.T, path, contents string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), mode); err != nil {
		t.Fatal(err)
	}
}

func mappingPin(data string) string {
	sum := sha256.Sum256([]byte(data))
	return hex.EncodeToString(sum[:])
}

func TestCacheMappingPinAndFrozenCopy(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "input.jsonl")
	data := "\"2026-03-17\"\n[\"0123456789abcdef\",\"fedcba9876543210.ltar\"]\n"
	writeCacheTestFile(t, input, data, 0600)
	p := &CacheProfile{Mappings: []CacheMapping{{Path: input, SHA256: mappingPin(data)}}}
	stage := filepath.Join(dir, "stage")
	if err := os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	paths, err := freezeCacheMappings(p, stage)
	if err != nil || len(paths) != 1 || paths[0] == input {
		t.Fatalf("freeze: %v, %v", paths, err)
	}
	writeCacheTestFile(t, input, "changed after verification", 0600)
	got, err := os.ReadFile(paths[0])
	if err != nil || string(got) != data {
		t.Fatalf("the input change affected the frozen map: %q, %v", got, err)
	}
	if _, err := freezeCacheMappings(p, stage); err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("changed mapping was accepted: %v", err)
	}
}

func TestCacheProfileRejectsUnknownTrailingAndOversizedData(t *testing.T) {
	dir := t.TempDir()
	p := CacheProfile{CacheKey: strings.Repeat("b", 64), Directory: filepath.Join(dir, "cache"), Config: filepath.Join(dir, "config.toml"), ConfigSHA256: mappingPin(""), Service: "cuenca", Scope: "cuenca/test"}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string]string{
		"unknown":   strings.TrimSuffix(string(b), "}") + ",\"credential\":\"forbidden\"}",
		"trailing":  string(b) + " {}",
		"oversized": string(b) + strings.Repeat(" ", 1<<20) + "{}",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, name+".json")
			writeCacheTestFile(t, path, contents, 0600)
			if _, err := LoadCacheProfile(path); err == nil {
				t.Fatal("invalid profile was accepted")
			}
		})
	}
}

func cacheBuildFixture(t *testing.T) (string, *CacheProfile, string, string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tc := filepath.Join(dir, "toolchain")
	writeCacheTestFile(t, filepath.Join(tc, "bin", "lean"), "#!/bin/sh\necho fixture-lean\n", 0700)
	writeCacheTestFile(t, filepath.Join(tc, "bin", "lake"), `#!/bin/sh
if [ "$1" = --version ]; then echo fixture-lake; exit 0; fi
shift
if [ "$LAKE_RESTORE_ARTIFACTS" != true ]; then exit 21; fi
printf '%s|%s|%s|%s|%s\n' "$1" "$LAKE_ARTIFACT_CACHE" "$LAKE_CACHE_DIR" "$LAKE_CONFIG" "$LAKE_CACHE_KEY" >> "$CACHE_TEST_CALLS"
if [ "$1" = cache ]; then
  cat "$3" >> "$CACHE_TEST_IMPORTED"
  if [ "$CACHE_TEST_IMPORT_FAIL" = yes ]; then exit 19; fi
elif [ "$1" = build ]; then
  if [ "$2" != -o ]; then exit 20; fi
  # Remote packing is on, and the pack log is the attempt's own file.
  if [ "$LAKE_DIST_CACHE_PACK" != 1 ]; then exit 22; fi
  case "$LAKE_DIST_PACK_LOG" in */inherited-packs.jsonl|"") exit 22;; esac
  printf 'native output map\n' > "$3"
fi
`, 0700)
	frontendtest.Install(t, tc)
	workspace := filepath.Join(dir, "work")
	lakeDir := filepath.Join(workspace, ".lake")
	for _, root := range []string{workspace, lakeDir} {
		writeCacheTestFile(t, filepath.Join(root, ".lake-cuenca-attempt"), "cache-test\n", 0600)
	}
	writeCacheTestFile(t, filepath.Join(dir, "packages.json"), "{}", 0600)
	writeCacheTestFile(t, filepath.Join(dir, "use.lock"), "", 0600)
	toolchain, err := InspectToolchain(tc)
	if err != nil {
		t.Fatal(err)
	}
	desc := Description{Version: FlexibleVersion, AttemptID: "cache-test", ParticipantID: "head", SourceSHA256: strings.Repeat("a", 64), CacheKey: strings.Repeat("b", 64), ToolchainSHA256: strings.Repeat("d", 64), Workspace: "work", LakeDir: "work/.lake", PackagesFile: "packages.json", ToolchainRoot: tc, Toolchain: toolchain, UseLock: filepath.Join(dir, "use.lock"), BuildDirectories: []string{"work/.lake/build"}}
	b, err := json.Marshal(desc)
	if err != nil {
		t.Fatal(err)
	}
	description := filepath.Join(dir, Filename)
	writeCacheTestFile(t, description, string(b), 0600)
	input := filepath.Join(dir, "input.jsonl")
	data := "\"2026-03-17\"\n"
	writeCacheTestFile(t, input, data, 0600)
	p := &CacheProfile{CacheKey: strings.Repeat("b", 64), Directory: filepath.Join(dir, "cache"), Config: filepath.Join(dir, "config.toml"), ConfigSHA256: mappingPin(""), Service: "cuenca", Scope: "cuenca/test", Mappings: []CacheMapping{{Path: input, SHA256: mappingPin(data)}}}
	writeCacheTestFile(t, p.Config, "", 0600)
	return description, p, filepath.Join(dir, "outputs.jsonl"), tc
}

func TestCacheImportPrecedesBuildAndDoesNotInheritUploadCredential(t *testing.T) {
	desc, p, outputs, _ := cacheBuildFixture(t)
	dir := filepath.Dir(desc)
	calls := filepath.Join(dir, "calls")
	base := append(os.Environ(), "LAKE_CACHE_KEY=must-not-reach-build", "LAKE_RESTORE_ARTIFACTS=false", "LAKE_DIST_PRODUCED_LOG="+filepath.Join(dir, "produced.log"), "LAKE_DIST_PACK_LOG="+filepath.Join(dir, "inherited-packs.jsonl"), "CACHE_TEST_CALLS="+calls, "CACHE_TEST_IMPORTED="+filepath.Join(dir, "imported"))
	if err := buildWithCache(t.Context(), desc, []string{"Main"}, base, p, outputs, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("wrong commands: %q", b)
	}
	var frozenConfig string
	for i, command := range []string{"cache", "build"} {
		fields := strings.Split(lines[i], "|")
		if len(fields) != 5 || fields[0] != command || fields[1] != "true" || fields[2] != p.Directory || fields[4] != "" {
			t.Fatalf("wrong command order or environment: %q", b)
		}
		if fields[3] == p.Config || !strings.HasPrefix(fields[3], filepath.Join(dir, "lake-cache-inputs-")) {
			t.Fatalf("config was not frozen privately: %q", fields[3])
		}
		if i == 0 {
			frozenConfig = fields[3]
		} else if fields[3] != frozenConfig {
			t.Fatal("config changed between import and build")
		}
	}
	profile, err := LoadCacheProfile(filepath.Join(dir, "lake-cache-profile.json"))
	if err != nil || profile.ConfigSHA256 != p.ConfigSHA256 {
		t.Fatalf("missing pinned cache evidence: %v", err)
	}
	if b, err := os.ReadFile(outputs); err != nil || string(b) != "native output map\n" {
		t.Fatalf("native output map was not retained: %q %v", b, err)
	}
}

func TestCacheImportFailurePreventsBuild(t *testing.T) {
	desc, p, outputs, _ := cacheBuildFixture(t)
	dir := filepath.Dir(desc)
	calls := filepath.Join(dir, "calls")
	base := append(os.Environ(), "LAKE_DIST_PRODUCED_LOG="+filepath.Join(dir, "produced.log"), "CACHE_TEST_CALLS="+calls, "CACHE_TEST_IMPORTED="+filepath.Join(dir, "imported"), "CACHE_TEST_IMPORT_FAIL=yes")
	if err := buildWithCache(t.Context(), desc, nil, base, p, outputs, io.Discard, io.Discard); err == nil {
		t.Fatal("mapping import failure was ignored")
	}
	b, _ := os.ReadFile(calls)
	if strings.Contains(string(b), "build|") {
		t.Fatalf("build ran after failed mapping import: %q", b)
	}
	if _, err := os.Stat(outputs); !os.IsNotExist(err) {
		t.Fatalf("output map exists after import failure: %v", err)
	}
}

func TestCacheCannotRunOnToolchainWithoutDriverMarker(t *testing.T) {
	desc, p, outputs, tc := cacheBuildFixture(t)
	if err := os.Remove(filepath.Join(tc, "share", "cuenca", "driver-v1")); err != nil {
		t.Fatal(err)
	}
	err := buildWithCache(t.Context(), desc, nil, os.Environ(), p, outputs, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "driver-v1") {
		t.Fatalf("unsupported runtime was accepted: %v", err)
	}
}

func TestCachePinMismatchStopsBeforeLake(t *testing.T) {
	desc, p, outputs, _ := cacheBuildFixture(t)
	dir := filepath.Dir(desc)
	calls := filepath.Join(dir, "calls")
	writeCacheTestFile(t, p.Config, "[cache]\n", 0600)
	base := append(os.Environ(), "LAKE_DIST_PRODUCED_LOG="+filepath.Join(dir, "produced.log"), "CACHE_TEST_CALLS="+calls)
	err := buildWithCache(t.Context(), desc, nil, base, p, outputs, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "configuration digest mismatch") {
		t.Fatalf("changed configuration was accepted: %v", err)
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatalf("Lake ran before config validation: %v", err)
	}
}

func TestCacheExclusiveUseStopsBeforeLake(t *testing.T) {
	desc, p, outputs, _ := cacheBuildFixture(t)
	dir := filepath.Dir(desc)
	if err := os.MkdirAll(p.Directory, 0700); err != nil {
		t.Fatal(err)
	}
	lock, err := Lock(filepath.Join(p.Directory, "cuenca.lock"), true, true)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	calls := filepath.Join(dir, "calls")
	base := append(os.Environ(), "LAKE_DIST_PRODUCED_LOG="+filepath.Join(dir, "produced.log"), "CACHE_TEST_CALLS="+calls)
	// The build waits for the store while it is held, until its context ends.
	ctx, stop := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer stop()
	err = buildWithCache(ctx, desc, nil, base, p, outputs, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "native Lake cache already in use") || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shared mutable cache was accepted: %v", err)
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatalf("Lake ran without exclusive use: %v", err)
	}
}

func TestCacheRejectsRedirectedInput(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	link := filepath.Join(dir, "link")
	writeCacheTestFile(t, real, "pinned", 0600)
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readCacheFile(link, 1024); err == nil {
		t.Fatal("cache accepted a symlink input")
	}
	if _, err := readCacheFile(dir, 1024); err == nil {
		t.Fatal("cache accepted a directory input")
	}
}

func TestSuccessfulCachedDriverMustProduceMap(t *testing.T) {
	for _, id := range []frontend.Name{"", "other"} {
		desc, p, outputs, tc := cacheBuildFixture(t)
		writeCacheTestFile(t, filepath.Join(tc, "bin/cuenca-build-driver"), "#!/bin/sh\nexit 0\n", 0700)
		dir := filepath.Dir(desc)
		env := append(os.Environ(), "LAKE_DIST_PRODUCED_LOG="+filepath.Join(dir, "produced.log"), "CACHE_TEST_CALLS="+filepath.Join(dir, "calls"), "CACHE_TEST_IMPORTED="+filepath.Join(dir, "imported"))
		err := BuildReporting(t.Context(), desc, BuildRequest{Frontend: id}, env, p, outputs, io.Discard, io.Discard, nil)
		if err == nil || !strings.Contains(err.Error(), "without an output map") {
			t.Fatalf("driver %q: %v", id, err)
		}
	}
}
