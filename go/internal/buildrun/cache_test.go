package buildrun

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

func TestSeedlessWorkerVerifiesInputsAndPreservesPreparationEvidence(t *testing.T) {
	cfg, manager := setup(t, `
set -eu
case "$*" in
  *"cache add"*) exit 0;;
  *"build --no-build"*) exit 99;;
  *"build"*) test ! -f "$LAKE_CACHE_DIR/outputs/stale"; exit 0;;
  *) exit 98;;
esac
`)
	dir := t.TempDir()
	config := filepath.Join(dir, "cache.toml")
	file(t, config, "cache configuration")
	sum := sha256.Sum256([]byte("cache configuration"))
	cfg.WorkerCache, cfg.Output = true, OutputNone
	cfg.LakeCache = &buildcontext.CacheProfile{CacheKey: cfg.Spec.CacheKey, Directory: filepath.Join(dir, "persistent"), Config: config, ConfigSHA256: hex.EncodeToString(sum[:]), Service: "cache", Scope: "cuenca/test"}
	file(t, filepath.Join(cfg.LakeCache.Directory, "outputs/stale"), "old map")
	r, err := Run(t.Context(), cfg)
	if err != nil || r.State != "succeeded" || !r.Cleanup || len(r.CachePreparations) != cfg.Workers {
		t.Fatalf("seedless build: %+v %v", r, err)
	}
	for _, receipt := range r.CachePreparations {
		if receipt.AttemptID != cfg.Spec.AttemptID || receipt.SourceSHA256 != cfg.Spec.Source.SHA256 || !receipt.DependenciesOnly || receipt.CacheMiss || receipt.ExitCode != 0 {
			t.Fatalf("incorrect cache preparation evidence: %+v", receipt)
		}
	}
	for i, handle := range r.Handles {
		record, err := manager.Inspect(t.Context(), handle)
		if err != nil || record.State != "released" || (record.Spec.CachePreparation != nil) != (i != 0) {
			t.Fatalf("participant did not use seedless cache contract: %+v %v", record, err)
		}
	}
}

func TestNativeCacheWorkerJoinsWithFrozenMappings(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "finish")
	cfg, _ := setup(t, `
set -eu
case "$*" in
  *"cache add"*) exit 0;;
  *"build --no-build"*) exit 3;;
  *"build"*) while [ ! -f '`+gate+`' ]; do sleep 0.02; done;;
  *) exit 98;;
esac
`)
	dir := t.TempDir()
	config := filepath.Join(dir, "cache.toml")
	file(t, config, "cache configuration")
	sum := sha256.Sum256([]byte("cache configuration"))
	cfg.WorkerCache, cfg.Output = true, OutputNone
	cfg.LakeCache = &buildcontext.CacheProfile{CacheKey: cfg.Spec.CacheKey, Directory: filepath.Join(dir, "persistent"), Config: config, ConfigSHA256: hex.EncodeToString(sum[:]), Service: "cache", Scope: "cuenca/test"}
	a, _, _, first := remoteFixture(t, cfg, 30*time.Second)
	b, _, manager, joined := remoteFixture(t, cfg, 30*time.Second)
	cfg.RemoteWorkers, cfg.CoordinatorHost = []hostservice.Endpoint{a}, "127.0.0.1"
	admission := &admissionList{}
	cfg.Admission, cfg.MaxLateWorkers, cfg.MaxLateSlots = admission.read, 1, cfg.Slots
	type outcome struct {
		result Result
		err    error
	}
	done := make(chan outcome, 1)
	go func() { r, err := Run(t.Context(), cfg); done <- outcome{r, err} }()
	deadline := time.Now().Add(20 * time.Second)
	for {
		data, _ := os.ReadFile(filepath.Join(cfg.Directory, "result.json"))
		var r Result
		_ = json.Unmarshal(data, &r)
		if r.State == "building" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("initial cached worker did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// A publisher can advance the live profile while this build is running.
	// Admission must use the attempt's frozen inputs, not read that profile again.
	file(t, config, "later cache configuration")
	admission.set(LateWorker{Endpoint: b, Slots: cfg.Slots})
	for len(manager.Active()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("cached worker did not join")
		}
		time.Sleep(20 * time.Millisecond)
	}
	file(t, gate, "finish")
	got := <-done
	if got.err != nil || !got.result.Cleanup || len(got.result.CachePreparations) != 2 {
		t.Fatalf("cached admission: %+v %v", got.result, got.err)
	}
	old, e1 := first.Inspect(t.Context(), got.result.Handles[1])
	new, e2 := joined.Inspect(t.Context(), got.result.Handles[2])
	if e1 != nil || e2 != nil || old.Spec.CachePreparation == nil || new.Spec.CachePreparation == nil || old.Spec.CachePreparation.SHA256 != new.Spec.CachePreparation.SHA256 || new.State != "released" {
		t.Fatalf("admission changed frozen inputs: %+v %+v %v %v", old, new, e1, e2)
	}
}

func TestHeadDependencyCachePrecedesExecutionAndOutputGuard(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		helperExit, buildExit int
	}{
		{"restored", 0, 0},
		{"unavailable-build-succeeds", 1, 0},
		{"unavailable-build-fails", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			resultDir := filepath.Join(dir, "result")
			mathlibDir := filepath.Join(dir, "mathlib-cache")
			calls := filepath.Join(dir, "calls")
			cfg, _ := setup(t, `
set -eu
case "$*" in
 *"exe mathlib/cache get"*)
   test ! -e '`+resultDir+`/coordinator.log'
   test -z "${LAKE_WRAPPED_EXEC:-}"
   test -z "${TEST_OPERATOR_SECRET:-}"
   test "$MATHLIB_CACHE_DIR" = '`+mathlibDir+`'
   if [ `+fmt.Sprint(tc.helperExit)+` = 0 ]; then
     mkdir -p .lake/build
     printf restored > .lake/build/prepared-cache
   fi
   printf mathlib\\n >> '`+calls+`'
   exit `+fmt.Sprint(tc.helperExit)+`;;
 *"build --no-build"*) exit 97;;
 *"build"*)
   if [ `+fmt.Sprint(tc.helperExit)+` = 0 ]; then test -f .lake/build/prepared-cache; else test ! -f .lake/build/prepared-cache; fi
   test -n "$LAKE_WRAPPED_EXEC"
   printf build\\n >> '`+calls+`'
   exit `+fmt.Sprint(tc.buildExit)+`;;
 *) exit 98;;
esac
`)
			config := filepath.Join(dir, "cache.toml")
			file(t, config, "cache configuration")
			sum := sha256.Sum256([]byte("cache configuration"))
			cfg.Directory = resultDir
			cfg.WorkerCache, cfg.Output = true, OutputNone
			cfg.Workers, cfg.HeadWorkerSlots = 0, 1
			cfg.LakeCache = &buildcontext.CacheProfile{CacheKey: cfg.Spec.CacheKey, Directory: filepath.Join(dir, "native-cache"), MathlibCacheDirectory: mathlibDir, Config: config, ConfigSHA256: hex.EncodeToString(sum[:]), Service: "cache", Scope: "cuenca/test"}
			t.Setenv("TEST_OPERATOR_SECRET", "do not inherit")
			r, err := Run(t.Context(), cfg)
			if !r.Cleanup {
				t.Fatalf("preparation not cleaned: %+v %v", r, err)
			}
			if (err != nil) != (tc.buildExit != 0) || r.BuildExitCode == nil || *r.BuildExitCode != tc.buildExit || r.Reason != "" {
				t.Fatalf("build outcome lost: %+v %v", r, err)
			}
			if tc.buildExit == 0 && (r.State != "succeeded" || r.Failure != "") || tc.buildExit != 0 && (r.State != "failed" || r.Failure != FailureBuild) {
				t.Fatalf("incorrect build result: %+v", r)
			}
			if r.HeadCachePreparation == nil || r.HeadCachePreparation.MathlibCacheGet != (tc.helperExit == 0) || !r.HeadCachePreparation.DependenciesOnly || r.HeadCachePreparation.CacheMiss {
				t.Fatalf("incorrect head preparation receipt: %+v", r)
			}
			if r.HeadCachePreparation.ParticipantID != "head" || len(r.CachePreparations) != 0 {
				t.Fatalf("head receipt mixed with workers: %+v", r)
			}
			events, e := os.ReadFile(calls)
			if e != nil || string(events) != "mathlib\nbuild\n" {
				t.Fatalf("wrong preparation ordering: %q %v", events, e)
			}
		})
	}
}

func TestMathlibPreparationRejectsLegacyWorkerMode(t *testing.T) {
	cfg, _ := setup(t, "exit 0")
	dir := t.TempDir()
	cfg.LakeCache = &buildcontext.CacheProfile{CacheKey: cfg.Spec.CacheKey, Directory: filepath.Join(dir, "native"), Config: filepath.Join(dir, "config.toml"), ConfigSHA256: strings.Repeat("a", 64), Service: "cache", Scope: "cuenca/test", MathlibCacheDirectory: filepath.Join(dir, "mathlib")}
	if _, err := Run(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "seedless worker cache mode") {
		t.Fatalf("unsafe mixed cache preparation accepted: %v", err)
	}
}

func TestCleanProjectFreezesEmptyNativeMappingsAndKeepsOutputCapture(t *testing.T) {
	dir := t.TempDir()
	nativeDir, mathlibDir := filepath.Join(dir, "native"), filepath.Join(dir, "mathlib")
	cfg, manager := setup(t, `
set -eu
case "$*" in
 *"exe mathlib/cache get"*)
   test "$MATHLIB_CACHE_DIR" = '`+mathlibDir+`'
   mkdir -p .lake/build
   touch .lake/build/prepared-cache
   exit 0;;
 *"cache add"*|*"build --no-build"*) exit 98;;
 *"build"*)
   test -f .lake/build/prepared-cache
   test "$LAKE_NO_CACHE" = true
   test "$LAKE_DIST_CACHE_PACK" = 1
   test "$LAKE_DIST_CACHE_CHANGED_ONLY" = 1
   test "$LAKE_CACHE_DIR" != '`+nativeDir+`'
   test ! -e "$LAKE_CACHE_DIR/outputs/stale"
   while [ "$#" -gt 1 ]; do
     if [ "$1" = "-o" ]; then
       test "$LAKE_DIST_PACK_LOG" = "$(dirname "$2")/cache-packs.jsonl"
       printf '"test-outputs"\n' > "$2"
       exit 3
     fi
     shift
   done
   exit 99;;
 *) exit 97;;
esac
`)
	config, mapping := filepath.Join(dir, "cache.toml"), filepath.Join(dir, "map.jsonl")
	file(t, config, "cache configuration")
	configDigest := sha256.Sum256([]byte("cache configuration"))
	// Neither a map file nor the stale shared output map may become an input.
	file(t, filepath.Join(nativeDir, "outputs/stale"), "old map")
	cfg.Workers, cfg.WorkerCache, cfg.CleanProject = 1, true, true
	cfg.Output, cfg.KeepFailedHead = OutputHead, true
	// The template fields of a session attempt (attemptrun): a clean build takes none of them.
	cfg.Spec.TemplateProject, cfg.Spec.TemplateScopes = "demo", []string{"my-session", workspace.TrustedScope}
	cfg.LakeCache = &buildcontext.CacheProfile{CacheKey: cfg.Spec.CacheKey, Directory: nativeDir,
		MathlibCacheDirectory: mathlibDir, Config: config, ConfigSHA256: hex.EncodeToString(configDigest[:]),
		Service: "cache", Scope: "cuenca/test", CatalogGeneration: strings.Repeat("c", 32),
		Mappings: []buildcontext.CacheMapping{{Path: mapping, SHA256: strings.Repeat("a", 64), Package: "sample"}}}
	r, err := Run(t.Context(), cfg)
	if err == nil || r.State != "failed" || r.Failure != FailureBuild || r.BuildExitCode == nil || *r.BuildExitCode != 3 || !r.Cleanup || !r.HeadRetained {
		t.Fatalf("clean compiler outcome: %+v, %v", r, err)
	}
	defer func() {
		if _, err := manager.Release(t.Context(), r.Handles[0]); err != nil {
			t.Error(err)
		}
	}()
	if r.HeadCachePreparation == nil || !r.HeadCachePreparation.MathlibCacheGet || len(r.HeadCachePreparation.MappingSHA256) != 0 ||
		len(r.CachePreparations) != 1 || len(r.CachePreparations[0].MappingSHA256) != 0 {
		t.Fatalf("unexpected clean preparation: %+v", r)
	}
	effective, err := buildcontext.LoadCacheProfile(filepath.Join(cfg.Directory, "lake-cache-profile.json"))
	if err != nil {
		t.Fatal(err)
	}
	// The head's evidence names the catalog generation of its profile; the worker bundle does not carry it.
	if !effective.IsolateMappings || len(effective.Mappings) != 0 || effective.MathlibCacheDirectory != mathlibDir ||
		effective.CatalogGeneration != cfg.LakeCache.CatalogGeneration ||
		cfg.LakeCache.IsolateMappings || len(cfg.LakeCache.Mappings) != 1 {
		t.Fatalf("unexpected effective profile %+v from %+v", effective, cfg.LakeCache)
	}
	if outputs, err := os.ReadFile(filepath.Join(cfg.Directory, "lake-outputs.jsonl")); err != nil || string(outputs) != "\"test-outputs\"\n" {
		t.Fatalf("partial outputs: %q, %v", outputs, err)
	}
}

func TestCleanProjectRejectsOtherBuildModes(t *testing.T) {
	for name, change := range map[string]func(*Config){
		"no profile":      func(c *Config) { c.LakeCache = nil },
		"no worker cache": func(c *Config) { c.WorkerCache = false },
		"other source":    func(c *Config) { c.Spec.Source.Format = "fixture" },
	} {
		t.Run(name, func(t *testing.T) {
			cfg, _ := setup(t, "exit 0")
			dir := t.TempDir()
			cfg.WorkerCache, cfg.CleanProject = true, true
			cfg.LakeCache = &buildcontext.CacheProfile{CacheKey: cfg.Spec.CacheKey,
				Directory: filepath.Join(dir, "native"), Config: filepath.Join(dir, "config.toml"),
				ConfigSHA256: strings.Repeat("a", 64), Service: "cache", Scope: "cuenca/test"}
			change(&cfg)
			r, err := Run(t.Context(), cfg)
			if err == nil || !strings.Contains(err.Error(), "clean_project requires") || r.Reason != ReasonSetup || len(r.Handles) != 0 {
				t.Fatalf("incompatible clean_project build: %+v, %v", r, err)
			}
		})
	}
}

// The head's spec takes the catalog generation of the build's final profile,
// so its template key and its evidence name the same generation.
func TestHeadSpecTakesTheCatalogGenerationOfTheProfile(t *testing.T) {
	cfg, _ := setup(t, "exit 0")
	dir := t.TempDir()
	cfg.Spec.CatalogGeneration = strings.Repeat("d", 32)
	if err := cfg.normalize(&Result{}); err != nil || cfg.Spec.CatalogGeneration != "" {
		t.Fatalf("a build without a profile: %q, %v", cfg.Spec.CatalogGeneration, err)
	}
	cfg.LakeCache = &buildcontext.CacheProfile{CacheKey: cfg.Spec.CacheKey, Directory: filepath.Join(dir, "native"),
		Config: filepath.Join(dir, "config.toml"), ConfigSHA256: strings.Repeat("a", 64), Service: "cache", Scope: "cuenca/test",
		CatalogGeneration: strings.Repeat("e", 32)}
	if err := cfg.normalize(&Result{}); err != nil || cfg.Spec.CatalogGeneration != cfg.LakeCache.CatalogGeneration {
		t.Fatalf("a build with a profile: %q, %v", cfg.Spec.CatalogGeneration, err)
	}
}
