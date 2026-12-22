package attemptrun

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/cacheprofiles"
	"github.com/mathlib-initiative/cuenca/go/internal/execution"
)

// The attempt's project selects the installed profile, and the head's Lake
// gets the offline executor's sandbox. Nothing else selects a profile.
func TestConfigureSelectsTheProjectProfile(t *testing.T) {
	layout, store, cfg := machine(t, "true", func(s *attempt.Spec) { s.Project, s.WorkerCache = "tauceti", true })
	record, err := store.Load("r-a1")
	if err != nil {
		t.Fatal(err)
	}
	profiles := t.TempDir()
	for _, project := range []string{"rh", "tauceti"} {
		config := filepath.Join(profiles, record.Spec.CacheKey, project, "config.toml")
		file(t, config, "cache")
		sum := sha256.Sum256([]byte("cache"))
		b, err := json.Marshal(buildcontext.CacheProfile{CacheKey: strings.Repeat("e", 64), Directory: "/state/native-lake-cache/e", Config: config, ConfigSHA256: hex.EncodeToString(sum[:]), Service: "cache", Scope: "owner/" + project,
			CatalogGeneration: strings.Repeat("ab", 16)})
		if err != nil {
			t.Fatal(err)
		}
		file(t, filepath.Join(profiles, record.Spec.CacheKey, project, "profile.json"), string(b))
	}
	cfg.LakeCacheProfiles = profiles
	cfg.Executor = execution.Profile{Mode: "offline", RootFS: "/opt/cuenca/rootfs", Bubblewrap: "/opt/cuenca/bwrap"}
	build, err := Configure(cfg, layout, store, record, nil, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	p := build.LakeCache
	if build.LakeCacheProfiles != "" || p == nil || p.Scope != "owner/tauceti" || p.Project != "tauceti" || p.Sandbox == nil ||
		p.CatalogGeneration != strings.Repeat("ab", 16) ||
		p.Sandbox.RootFS != cfg.Executor.RootFS || p.Sandbox.Bubblewrap != cfg.Executor.Bubblewrap {
		t.Fatalf("%+v", build.LakeCache)
	}
	// The machine's configuration stays as it was for the next attempt.
	if cfg.LakeCache != nil || cfg.LakeCacheProfiles != profiles {
		t.Fatal("Configure changed the machine's configuration")
	}

	// An unknown or missing project fails before any preparation.
	for _, project := range []string{"", "flt"} {
		record.Spec.Project = project
		if _, err := Configure(cfg, layout, store, record, nil, time.Minute); !errors.Is(err, cacheprofiles.ErrUnknownProject) {
			t.Fatalf("project %q: %v", project, err)
		}
	}
	// Without the offline executor there is no sandbox, so no build.
	record.Spec.Project = "rh"
	trusted := cfg
	trusted.Executor = execution.Profile{}
	if _, err := Configure(trusted, layout, store, record, nil, time.Minute); err == nil || !strings.Contains(err.Error(), "offline") {
		t.Fatalf("trusted executor: %v", err)
	}
	// Without worker_cache the attempt fails before any preparation: the
	// sandboxed head needs the isolated mappings of that mode.
	record.Spec.WorkerCache = false
	if _, err := Configure(cfg, layout, store, record, nil, time.Minute); err == nil || !strings.Contains(err.Error(), "worker_cache") {
		t.Fatalf("attempt without worker_cache: %v", err)
	}
}
