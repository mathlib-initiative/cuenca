package buildrun

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/btrfs"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

// Two builds of one project on one head. The first finds no template; its
// retained head is sealed. On a filesystem with subvolumes the second starts
// from that template: the dependency outputs are there, so the Mathlib cache
// command does not run, and Lake's build still runs. On another filesystem
// the second build starts empty, says why, and runs the cache command again.
func TestBuildStartsFromTheTemplateOfAnEarlierBuild(t *testing.T) {
	dir := t.TempDir()
	mathlibDir, calls := filepath.Join(dir, "mathlib-cache"), filepath.Join(dir, "calls")
	cfg, p := setup(t, `
set -eu
case "$*" in
 *"exe mathlib/cache get"*)
   mkdir -p .lake/build
   printf restored > .lake/build/prepared-cache
   printf mathlib\\n >> '`+calls+`'
   exit 0;;
 *"build --no-build"*) exit 97;;
 *"build"*) test -f .lake/build/prepared-cache; printf build\\n >> '`+calls+`'; exit 0;;
 *) exit 98;;
esac
`)
	config := filepath.Join(dir, "cache.toml")
	file(t, config, "cache configuration")
	sum := sha256.Sum256([]byte("cache configuration"))
	cfg.WorkerCache, cfg.Output = true, OutputHead
	cfg.Workers, cfg.HeadWorkerSlots = 0, 1
	cfg.LakeCache = &buildcontext.CacheProfile{CacheKey: cfg.Spec.CacheKey, Directory: filepath.Join(dir, "native-cache"), MathlibCacheDirectory: mathlibDir, Config: config, ConfigSHA256: hex.EncodeToString(sum[:]), Service: "cache", Scope: "cuenca/test"}
	cfg.Spec.TemplateProject = "demo"
	// The test filesystem is small; the space floors are for a real head.
	p.SetTemplateLimits(workspace.TemplateLimits{PerKey: 2, PerScope: 6})
	subvolumes := btrfs.Supported(p.StateDirectory())
	t.Cleanup(func() {
		// The test directory cannot delete a read-only snapshot file by file.
		sealed, _ := filepath.Glob(filepath.Join(p.StateDirectory(), "templates", "*", "data"))
		for _, snapshot := range sealed {
			if err := btrfs.Destroy(snapshot); err != nil {
				t.Error(err)
			}
		}
	})
	run := func(attempt string) Result {
		t.Helper()
		c := cfg
		c.Spec.AttemptID, c.Directory = attempt, filepath.Join(dir, attempt)
		r, err := Run(t.Context(), c)
		if err != nil || r.State != "succeeded" || !r.HeadRetained || !r.Cleanup {
			t.Fatalf("%s: %+v %v", attempt, r, err)
		}
		return r
	}
	release := func(r Result) {
		t.Helper()
		if _, err := p.Release(t.Context(), r.Handles[0]); err != nil {
			t.Fatal(err)
		}
	}
	miss := workspace.TemplateMissNotBtrfs
	if subvolumes {
		miss = workspace.TemplateMissNoMatch
	}

	first := run("build-1")
	if first.Template != "" || first.TemplateMiss != miss || first.HeadCachePreparation == nil || !first.HeadCachePreparation.MathlibCacheGet {
		t.Fatalf("first build: template %q miss %q preparation %+v", first.Template, first.TemplateMiss, first.HeadCachePreparation)
	}
	// The host seals at the release of a published build; a seal that fails
	// leaves the release as it is.
	if sealed, err := p.Seal(t.Context(), first.Handles[0], workspace.TrustedScope); (err == nil) != subvolumes {
		t.Fatalf("seal with subvolumes=%v: %+v %v", subvolumes, sealed, err)
	}
	release(first)

	second := run("build-2")
	defer release(second)
	events, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if subvolumes {
		if second.Template != "build-1" || second.TemplateMiss != "" || second.HeadCachePreparation != nil || string(events) != "mathlib\nbuild\nbuild\n" {
			t.Fatalf("second build: template %q miss %q preparation %+v calls %q", second.Template, second.TemplateMiss, second.HeadCachePreparation, events)
		}
		return
	}
	if second.Template != "" || second.TemplateMiss != miss || second.HeadCachePreparation == nil || string(events) != "mathlib\nbuild\nmathlib\nbuild\n" {
		t.Fatalf("second build: template %q miss %q preparation %+v calls %q", second.Template, second.TemplateMiss, second.HeadCachePreparation, events)
	}
}
