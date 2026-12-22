package buildcontext

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/diaglog"
)

// headPacks lets the fixture Lake accept the head build's remote packing,
// which a preparation never enables.
func headPacks(t *testing.T, lake string) {
	t.Helper()
	script, err := os.ReadFile(lake)
	if err != nil {
		t.Fatal(err)
	}
	writeCacheTestFile(t, lake, strings.Replace(string(script), "$LAKE_DIST_CACHE_PACK$LAKE_CACHE_KEY", "$LAKE_CACHE_KEY", 1), 0700)
}

func prepareFixture(t *testing.T) (string, *CacheProfile, string, []string) {
	t.Helper()
	desc, p, _, tc := cacheBuildFixture(t)
	script := `#!/bin/sh
if [ "$1" = --version ]; then echo fixture-lake; exit 0; fi
shift
[ "$LAKE_RESTORE_ARTIFACTS" = true ] || exit 41
[ "$LAKE_ARTIFACT_CACHE" = true ] || exit 42
[ "$LAKE_NO_CACHE" = true ] || exit 50
[ -z "$LAKE_WRAPPED_EXEC$LAKE_DIST_COORDINATOR$LAKE_DIST_CACHE_PACK$LAKE_CACHE_KEY$LAKE_CACHE_SERVICE$LAKE_CACHE_ARTIFACT_ENDPOINT" ] || exit 43
[ "$LAKE_DIST_CACHE_CHANGED_ONLY" = 1 ] || exit 44
[ -L "$LAKE_CACHE_DIR/artifacts" ] || exit 45
printf '%s|%s|%s\n' "$*" "$LAKE_CACHE_DIR" "$LAKE_CONFIG" >> "$CACHE_TEST_CALLS"
if [ "$1" = cache ]; then
 [ "$2" = add ] || exit 46
 if [ "$CACHE_TEST_IMPORT_EXIT" != "" ]; then exit "$CACHE_TEST_IMPORT_EXIT"; fi
 cat "$3" >> "$LAKE_CACHE_DIR/outputs/imported"
 cat "$3" >> "$CACHE_TEST_IMPORTED"
elif [ "$1" = build ]; then
 [ "$2" = --no-build ] || exit 47
 [ ! -f "$LAKE_CACHE_DIR/outputs/stale" ] || exit 48
 printf 'retained artifact\n' > "$LAKE_CACHE_DIR/artifacts/persistent.art"
 if [ "$CACHE_TEST_STARTED" != "" ]; then
  touch "$CACHE_TEST_STARTED"
  sleep 60 &
  wait
 fi
 exit "${CACHE_TEST_BUILD_EXIT:-0}"
else
 exit 49
fi
`
	writeCacheTestFile(t, filepath.Join(tc, "bin/lake"), script, 0700)
	dir := filepath.Dir(desc)
	logDir := filepath.Join(dir, "preparation")
	base := append(os.Environ(), "CACHE_TEST_CALLS="+filepath.Join(dir, "calls"), "CACHE_TEST_IMPORTED="+filepath.Join(dir, "imported"), "LAKE_WRAPPED_EXEC=must-not-run", "LAKE_DIST_COORDINATOR=must-not-connect", "LAKE_DIST_CACHE_PACK=1", "LAKE_CACHE_KEY=must-not-leak", "LAKE_NO_CACHE=false", "LAKE_CACHE_SERVICE=wrong", "LAKE_CACHE_ARTIFACT_ENDPOINT=https://wrong.invalid")
	return desc, p, logDir, base
}

func TestPrepareCacheUsesPrivateMappingsAndPreservesArtifacts(t *testing.T) {
	desc, p, logs, base := prepareFixture(t)
	writeCacheTestFile(t, filepath.Join(p.Directory, "outputs/stale"), "not accepted for this build", 0600)
	for i, contents := range []string{"first map\n", "second map\n"} {
		writeCacheTestFile(t, p.Mappings[0].Path, contents, 0600)
		p.Mappings[0].SHA256 = mappingPin(contents)
		receipt, err := PrepareCache(t.Context(), desc, []string{"+Main"}, base, p, logs, io.Discard, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if receipt.CacheMiss || receipt.ExitCode != 0 || receipt.ConfigSHA256 != p.ConfigSHA256 || len(receipt.MappingSHA256) != 1 || receipt.MappingSHA256[0] != p.Mappings[0].SHA256 {
			t.Fatalf("bad receipt: %+v", receipt)
		}
		if _, err := os.Stat(filepath.Join(logs, "lake-cache-prepare.json")); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(p.Directory, "artifacts/persistent.art")); err != nil {
			t.Fatal(err)
		}
		imported, err := os.ReadFile(filepath.Join(filepath.Dir(desc), "imported"))
		if err != nil {
			t.Fatal(err)
		}
		want := "first map\n"
		if i == 1 {
			want += "second map\n"
		}
		if string(imported) != want {
			t.Fatalf("unexpected imported mappings %q", imported)
		}
	}
	calls, err := os.ReadFile(filepath.Join(filepath.Dir(desc), "calls"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(calls)), "\n")
	if len(lines) != 4 {
		t.Fatalf("wrong calls %q", calls)
	}
	first := strings.Split(lines[0], "|")[1]
	second := strings.Split(lines[2], "|")[1]
	if first == second || first == p.Directory || second == p.Directory {
		t.Fatal("mapping views were reused")
	}
	for _, view := range []string{first, second} {
		if _, err := os.Stat(view); !os.IsNotExist(err) {
			t.Fatalf("private mappings not removed: %v", err)
		}
	}
	if !strings.HasPrefix(lines[1], "build --no-build +Main|") || !strings.HasPrefix(lines[3], "build --no-build +Main|") {
		t.Fatalf("wrong build arguments %q", calls)
	}
}

func TestPrepareCacheDistinguishesMissFromFailure(t *testing.T) {
	for _, test := range []struct {
		name, setting string
		miss, fail    bool
	}{
		{"hit", "CACHE_TEST_BUILD_EXIT=0", false, false},
		{"miss", "CACHE_TEST_BUILD_EXIT=3", true, false},
		{"build failure", "CACHE_TEST_BUILD_EXIT=1", false, true},
		{"import exit three", "CACHE_TEST_IMPORT_EXIT=3", false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			desc, p, logs, base := prepareFixture(t)
			receipt, err := PrepareCache(t.Context(), desc, nil, append(base, test.setting), p, logs, io.Discard, io.Discard)
			if (err != nil) != test.fail || receipt.CacheMiss != test.miss {
				t.Fatalf("receipt %+v error %v", receipt, err)
			}
			if test.fail {
				if _, err := os.Stat(filepath.Join(logs, "lake-cache-prepare.json")); !os.IsNotExist(err) {
					t.Fatal("failed preparation has a success receipt")
				}
			}
		})
	}
}

func TestPrepareCacheLeavesDiagnosticPolicyToHead(t *testing.T) {
	for _, policy := range []string{"--wfail", "--iofail"} {
		t.Run(policy, func(t *testing.T) {
			desc, p, logs, base := prepareFixture(t)
			lake := filepath.Join(filepath.Dir(desc), "toolchain/bin/lake")
			script, err := os.ReadFile(lake)
			if err != nil {
				t.Fatal(err)
			}
			// Model a fully cached target with replayed diagnostics: it needs
			// no compiler, but Lake's requested failure policy changes its exit.
			text := strings.Replace(string(script), `elif [ "$1" = build ]; then`, `elif [ "$1" = build ]; then
 echo 'warning: cached diagnostic' >&2
 for argument in "$@"; do
  case "$argument" in --wfail|--iofail) exit 1;; esac
 done`, 1)
			writeCacheTestFile(t, lake, text, 0700)
			targets := []string{"--quiet", policy, "+Main", "--verbose"}
			original := strings.Join(targets, "\x00")
			receipt, err := PrepareCache(t.Context(), desc, targets, base, p, logs, io.Discard, io.Discard)
			if err != nil || receipt.CacheMiss || receipt.ExitCode != 0 {
				t.Fatalf("cached diagnostics prevented worker preparation: %+v, %v", receipt, err)
			}
			if strings.Join(targets, "\x00") != original {
				t.Fatal("preparation changed the original request arguments")
			}
			calls, err := os.ReadFile(filepath.Join(filepath.Dir(desc), "calls"))
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(string(calls)), "\n")
			if len(lines) != 2 || !strings.HasPrefix(lines[1], "build --no-build --quiet +Main --verbose|") {
				t.Fatalf("preparation changed targets or unrelated options: %q", calls)
			}

			// The same request still fails on the authoritative head build.
			headPacks(t, lake)
			p.IsolateMappings = true
			base = append(base, "LAKE_DIST_PRODUCED_LOG="+filepath.Join(filepath.Dir(desc), "produced.log"), "LAKE_WRAPPED_EXEC=", "LAKE_DIST_COORDINATOR=", "LAKE_DIST_CACHE_PACK=")
			err = buildWithCache(t.Context(), desc, targets, base, p, filepath.Join(filepath.Dir(desc), "outputs.jsonl"), io.Discard, io.Discard)
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Fatalf("head did not enforce diagnostic policy: %v", err)
			}
			if strings.Join(targets, "\x00") != original {
				t.Fatal("head build changed the original request arguments")
			}
		})
	}
}

func TestPrepareCacheDiagnosticPolicyDoesNotHideRestoreErrors(t *testing.T) {
	desc, p, logs, base := prepareFixture(t)
	_, err := PrepareCache(t.Context(), desc, []string{"--wfail", "--iofail", "+Main"},
		append(base, "CACHE_TEST_BUILD_EXIT=1"), p, logs, io.Discard, io.Discard)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("restoration failure was accepted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(logs, "lake-cache-prepare.json")); !os.IsNotExist(err) {
		t.Fatal("failed restoration wrote a success receipt")
	}
}

func TestPrepareCacheChecksPinsAndCapabilitiesBeforeLake(t *testing.T) {
	for _, kind := range []string{"config", "mapping", "capability", "environment", "target"} {
		t.Run(kind, func(t *testing.T) {
			desc, p, logs, base := prepareFixture(t)
			var targets []string
			switch kind {
			case "config":
				writeCacheTestFile(t, p.Config, "changed", 0600)
			case "mapping":
				writeCacheTestFile(t, p.Mappings[0].Path, "changed", 0600)
			case "capability":
				if err := os.Remove(filepath.Join(filepath.Dir(desc), "toolchain/share/cuenca/driver-v1")); err != nil {
					t.Fatal(err)
				}
			case "environment":
				p.CacheKey = strings.Repeat("c", 64)
			case "target":
				targets = []string{"--rehash"}
			}
			if _, err := PrepareCache(t.Context(), desc, targets, base, p, logs, io.Discard, io.Discard); err == nil {
				t.Fatal("bad preparation accepted")
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(desc), "calls")); !os.IsNotExist(err) {
				t.Fatal("Lake ran before validation")
			}
		})
	}
}

func TestPrepareCacheCancellationHoldsAndReleasesLocks(t *testing.T) {
	desc, p, logs, base := prepareFixture(t)
	marker := filepath.Join(filepath.Dir(desc), "started")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := PrepareCache(ctx, desc, nil, append(base, "CACHE_TEST_STARTED="+marker), p, logs, io.Discard, io.Discard)
		done <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Lake did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if lock, err := Lock(filepath.Join(filepath.Dir(desc), "use.lock"), true, false); err == nil {
		lock.Close()
		t.Fatal("workspace released during preparation")
	}
	if lock, err := Lock(filepath.Join(p.Directory, "cuenca.lock"), true, false); err == nil {
		lock.Close()
		t.Fatal("cache lock released during preparation")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("wrong cancellation %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("preparation did not cancel")
	}
	for _, path := range []string{filepath.Join(filepath.Dir(desc), "use.lock"), filepath.Join(p.Directory, "cuenca.lock")} {
		lock, err := Lock(path, true, false)
		if err != nil {
			t.Fatal(err)
		}
		lock.Close()
	}
}

func TestPrepareCacheUsesCallerHeldWorkspaceLock(t *testing.T) {
	desc, p, logs, base := prepareFixture(t)
	lock, err := Lock(filepath.Join(filepath.Dir(desc), "use.lock"), true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err := PrepareCacheLocked(t.Context(), desc, nil, base, p, logs, lock, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := lock.Stat(); err != nil {
		t.Fatal("caller lock was closed")
	}
	other, err := Lock(filepath.Join(filepath.Dir(desc), "other.lock"), true, true)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := PrepareCacheLocked(t.Context(), desc, nil, base, p, logs, other, io.Discard, io.Discard); err == nil {
		t.Fatal("wrong use lock accepted")
	}
}

func TestHeadCacheMappingIsolationIsOptIn(t *testing.T) {
	desc, p, outputs, tc := cacheBuildFixture(t)
	p.IsolateMappings = true
	lake := filepath.Join(tc, "bin/lake")
	script, err := os.ReadFile(lake)
	if err != nil {
		t.Fatal(err)
	}
	script = []byte(strings.Replace(string(script), "shift\n", "shift\n[ -z \"$LAKE_CACHE_SERVICE$LAKE_CACHE_ARTIFACT_ENDPOINT$LAKE_CACHE_REVISION_ENDPOINT\" ] || exit 49\n[ \"$LAKE_NO_CACHE\" = true ] || exit 50\n", 1))
	writeCacheTestFile(t, lake, string(script), 0700)
	dir := filepath.Dir(desc)
	calls := filepath.Join(dir, "calls")
	base := append(os.Environ(), "LAKE_DIST_PRODUCED_LOG="+filepath.Join(dir, "produced.log"), "CACHE_TEST_CALLS="+calls, "CACHE_TEST_IMPORTED="+filepath.Join(dir, "imported"), "LAKE_NO_CACHE=false", "LAKE_CACHE_SERVICE=wrong", "LAKE_CACHE_ARTIFACT_ENDPOINT=https://wrong.invalid", "LAKE_CACHE_REVISION_ENDPOINT=https://wrong.invalid")
	if err := buildWithCache(t.Context(), desc, nil, base, p, outputs, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("bad calls %q", data)
	}
	a, b := strings.Split(lines[0], "|"), strings.Split(lines[1], "|")
	if a[2] == p.Directory || a[2] != b[2] || !strings.HasSuffix(a[2], "/cache") {
		t.Fatalf("head mappings not isolated: %q", data)
	}
}

func TestPrepareCacheImportsEachPinnedMapRoute(t *testing.T) {
	desc, p, logs, base := prepareFixture(t)
	p.Mappings[0].Service, p.Mappings[0].Scope = "upstream", "leanprover-community/riemann-hypothesis"
	p.Mappings = append(p.Mappings, CacheMapping{Path: p.Mappings[0].Path, SHA256: p.Mappings[0].SHA256})
	if _, err := PrepareCache(t.Context(), desc, nil, base, p, logs, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(desc), "calls"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 3 || !strings.Contains(lines[0], "--service=upstream --scope=leanprover-community/riemann-hypothesis|") || !strings.Contains(lines[1], "--service=cuenca --scope=cuenca/test|") {
		t.Fatalf("incorrect map routes %q", data)
	}
	for _, mapping := range []CacheMapping{{Service: "only-service"}, {Scope: "only-scope"}, {Service: "-bad", Scope: "scope"}, {Service: "service", Scope: "bad\nscope"}} {
		mapping.Path, mapping.SHA256 = p.Mappings[0].Path, p.Mappings[0].SHA256
		p.Mappings = []CacheMapping{mapping}
		if p.Validate() == nil {
			t.Fatalf("invalid route accepted %+v", mapping)
		}
	}
}

func TestCacheMappingPrecedenceKeepsPrivateMapsLast(t *testing.T) {
	_, p, _, _ := prepareFixture(t)
	base := p.Mappings[0]
	external := base
	external.Service, external.Scope = "upstream", "upstream/project"
	explicit := base
	explicit.Service, explicit.Scope = p.Service, p.Scope
	for _, private := range []CacheMapping{base, explicit} {
		p.Mappings = []CacheMapping{external, private}
		if err := p.Validate(); err != nil {
			t.Fatalf("baseline-before-private refused: %v", err)
		}
		p.Mappings = []CacheMapping{private, external}
		if err := p.Validate(); err == nil {
			t.Fatal("external mapping could override private mapping")
		}
	}
}

func TestCacheScopesCannotEscapePrivateMappingView(t *testing.T) {
	_, p, _, _ := prepareFixture(t)
	for _, scope := range []string{"../escape", "scope/../escape", "scope/./escape", "/absolute", "scope//empty", "scope/"} {
		original := p.Scope
		p.Scope = scope
		if err := p.Validate(); err == nil {
			t.Fatalf("invalid primary scope %q accepted", scope)
		}
		p.Scope = original
		p.Mappings[0].Service, p.Mappings[0].Scope = "upstream", scope
		if err := p.Validate(); err == nil {
			t.Fatalf("invalid external scope %q accepted", scope)
		}
		p.Mappings[0].Service, p.Mappings[0].Scope = "", ""
	}
	p.Mappings[0].Service, p.Mappings[0].Scope = "upstream", "owner/project.name"
	if err := p.Validate(); err != nil {
		t.Fatalf("ordinary upstream scope refused: %v", err)
	}
}

func TestCacheMappingPackageTargetsBothPreparationAndHead(t *testing.T) {
	for _, head := range []bool{false, true} {
		t.Run(map[bool]string{false: "worker", true: "head"}[head], func(t *testing.T) {
			desc, p, logs, base := prepareFixture(t)
			p.Mappings[0].Package = "mathlib"
			p.Mappings = append(p.Mappings, CacheMapping{Path: p.Mappings[0].Path, SHA256: p.Mappings[0].SHA256})
			if head {
				lake := filepath.Join(filepath.Dir(desc), "toolchain/bin/lake")
				script, err := os.ReadFile(lake)
				if err != nil {
					t.Fatal(err)
				}
				s := strings.Replace(string(script), `[ "$2" = --no-build ] || exit 47`, `[ "$2" = -o ] || exit 47; echo '"2026-03-17"' > "$3"`, 1)
				writeCacheTestFile(t, lake, s, 0700)
				headPacks(t, lake)
				p.IsolateMappings = true
				base = append(base, "LAKE_DIST_PRODUCED_LOG="+filepath.Join(filepath.Dir(desc), "produced.log"), "LAKE_WRAPPED_EXEC=", "LAKE_DIST_COORDINATOR=", "LAKE_DIST_CACHE_PACK=")
				if err := buildWithCache(t.Context(), desc, nil, base, p, filepath.Join(filepath.Dir(desc), "outputs.jsonl"), io.Discard, io.Discard); err != nil {
					t.Fatal(err)
				}
			} else if _, err := PrepareCache(t.Context(), desc, nil, base, p, logs, io.Discard, io.Discard); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(filepath.Dir(desc), "calls"))
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(string(data)), "\n")
			if len(lines) != 3 || !strings.Contains(lines[0], "--package=mathlib|") || strings.Contains(lines[1], "--package=") {
				t.Fatalf("wrong package selection: %q", data)
			}
		})
	}
}

func TestCacheMappingPackageValidationAndOrdering(t *testing.T) {
	_, p, _, _ := prepareFixture(t)
	root := p.Mappings[0]
	for _, name := range []string{"-mathlib", "../mathlib", "a/b", "a..b", ".a", "a.", "a b", "a\nb", strings.Repeat("a", 201)} {
		p.Mappings = []CacheMapping{root}
		p.Mappings[0].Package = name
		if p.Validate() == nil {
			t.Fatalf("invalid package %q accepted", name)
		}
	}
	for _, name := range []string{"mathlib", "Test.Package_1'", "_private"} {
		dependency := root
		dependency.Package = name
		p.Mappings = []CacheMapping{dependency, root}
		if err := p.Validate(); err != nil {
			t.Fatalf("normal package %q refused: %v", name, err)
		}
		p.Mappings = []CacheMapping{root, dependency}
		if p.Validate() == nil {
			t.Fatal("dependency map accepted after root private map")
		}
	}
}

func mathlibPrepareFixture(t *testing.T) (string, *CacheProfile, string, []string) {
	t.Helper()
	desc, p, logs, base := prepareFixture(t)
	p.MathlibCacheDirectory = filepath.Join(filepath.Dir(desc), "mathlib-cache")
	lake := filepath.Join(filepath.Dir(desc), "toolchain/bin/lake")
	data, err := os.ReadFile(lake)
	if err != nil {
		t.Fatal(err)
	}
	extra := `if [ "$1" = exe ]; then
 [ "$*" = 'exe mathlib/cache get' ] || exit 61
 [ "$MATHLIB_CACHE_DIR" = "$CACHE_TEST_MATHLIB_DIR" ] || exit 62
 [ "$MATHLIB_CACHE_GET_URL" = "https://cache.mathlib.org/mathlib4" ] || exit 64
 [ -z "${LAKE_WRAPPED_EXEC+x}${LAKE_CACHE_KEY+x}${MATHLIB_CACHE_S3_SECRET_ACCESS_KEY+x}${AWS_SECRET_ACCESS_KEY+x}" ] || exit 63
 printf helper-ran > "$MATHLIB_CACHE_DIR/retained"
 printf 'cache helper local compilation allowed\n'
 if [ "$CACHE_TEST_MATHLIB_STARTED" != "" ]; then
  touch "$CACHE_TEST_MATHLIB_STARTED"
  sleep 60 &
  wait
 fi
 exit "${CACHE_TEST_MATHLIB_EXIT:-0}"
elif [ "$1" = cache ]; then`
	writeCacheTestFile(t, lake, strings.Replace(string(data), `if [ "$1" = cache ]; then`, extra, 1), 0700)
	base = append(base, "CACHE_TEST_MATHLIB_DIR="+p.MathlibCacheDirectory, "MATHLIB_CACHE_DIR=/wrong", "MATHLIB_CACHE_GET_URL=https://wrong.invalid", "MATHLIB_CACHE_S3_SECRET_ACCESS_KEY=must-not-leak", "AWS_SECRET_ACCESS_KEY=must-not-leak")
	return desc, p, logs, base
}

func TestPrepareMathlibBeforeNativeCache(t *testing.T) {
	desc, p, logs, base := mathlibPrepareFixture(t)
	receipt, err := PrepareCache(t.Context(), desc, []string{"+Main"}, base, p, logs, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !receipt.MathlibCacheGet || receipt.MathlibCacheSeconds <= 0 {
		t.Fatalf("missing separate Mathlib receipt: %+v", receipt)
	}
	calls, err := os.ReadFile(filepath.Join(filepath.Dir(desc), "calls"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(calls)), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "exe mathlib/cache get|") || !strings.HasPrefix(lines[1], "cache add ") || !strings.HasPrefix(lines[2], "build --no-build +Main|") {
		t.Fatalf("incorrect preparation order: %q", calls)
	}
	if _, err := os.Stat(filepath.Join(p.MathlibCacheDirectory, "retained")); err != nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(filepath.Join(logs, "mathlib-cache-get.log"))
	if err != nil || !strings.Contains(string(log), "local compilation allowed") {
		t.Fatal("missing separate helper log", err)
	}
}

func TestPrepareMathlibFailureContinuesNativeRestore(t *testing.T) {
	for _, code := range []string{"1", "3"} {
		t.Run(code, func(t *testing.T) {
			desc, p, logs, base := mathlibPrepareFixture(t)
			var stderr strings.Builder
			steps := &diaglog.PhaseTimes{}
			receipt, err := PrepareCache(diaglog.WithPhaseTimes(t.Context(), steps), desc, nil, append(base, "CACHE_TEST_MATHLIB_EXIT="+code), p, logs, io.Discard, &stderr)
			if err != nil || receipt.MathlibCacheGet || receipt.MathlibCacheSeconds <= 0 {
				t.Fatalf("helper failure stopped preparation: %+v %v", receipt, err)
			}
			if !strings.Contains(stderr.String(), "build continues without the Mathlib cache") || !strings.Contains(steps.String(), "mathlib=") {
				t.Fatalf("missing fallback diagnostics: %q %s", stderr.String(), steps)
			}
			log, err := os.ReadFile(filepath.Join(logs, "mathlib-cache-get.log"))
			if err != nil || !strings.Contains(string(log), "local compilation allowed") {
				t.Fatalf("missing helper diagnostics: %q %v", log, err)
			}
			calls, _ := os.ReadFile(filepath.Join(filepath.Dir(desc), "calls"))
			if !strings.Contains(string(calls), "cache add ") || !strings.Contains(string(calls), "build --no-build") {
				t.Fatal("native restore did not run after helper failure")
			}
			if _, err := os.Stat(filepath.Join(logs, "lake-cache-prepare.json")); err != nil {
				t.Fatal("missing preparation receipt", err)
			}
		})
	}
}

func TestPrepareMathlibCancellationReleasesLocks(t *testing.T) {
	desc, p, logs, base := mathlibPrepareFixture(t)
	marker := filepath.Join(filepath.Dir(desc), "mathlib-started")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := PrepareCache(ctx, desc, nil, append(base, "CACHE_TEST_MATHLIB_STARTED="+marker), p, logs, io.Discard, io.Discard)
		done <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("helper did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	lockPath := filepath.Join(p.MathlibCacheDirectory, "cuenca.lock")
	if lock, err := Lock(lockPath, true, false); err == nil {
		lock.Close()
		t.Fatal("Mathlib cache lock not held during helper")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("helper did not cancel")
	}
	lock, err := Lock(lockPath, true, false)
	if err != nil {
		t.Fatal(err)
	}
	lock.Close()
}

func TestMathlibCacheDirectoryValidation(t *testing.T) {
	_, p, _, _ := prepareFixture(t)
	for _, path := range []string{"relative", "/cache/../elsewhere", "/cache/", "/cache\nother"} {
		p.MathlibCacheDirectory = path
		if p.Validate() == nil {
			t.Fatalf("invalid Mathlib cache path %q accepted", path)
		}
	}
	p.MathlibCacheDirectory = "/state/artifact-cache/mathlib"
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareDependenciesSkipsProjectGraph(t *testing.T) {
	desc, p, logs, base := mathlibPrepareFixture(t)
	lock, err := Lock(filepath.Join(filepath.Dir(desc), "use.lock"), true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	receipt, err := PrepareDependenciesLocked(t.Context(), desc, []string{"+Main"}, base, p, logs, lock, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !receipt.DependenciesOnly || !receipt.MathlibCacheGet || receipt.CacheMiss {
		t.Fatalf("incorrect dependency-only receipt: %+v", receipt)
	}
	calls, err := os.ReadFile(filepath.Join(filepath.Dir(desc), "calls"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(calls)), "\n")
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "exe mathlib/cache get|") {
		t.Fatalf("head preparation walked native graph: %q", calls)
	}
	if _, err := lock.Stat(); err != nil {
		t.Fatal("head use lock was closed")
	}
}
