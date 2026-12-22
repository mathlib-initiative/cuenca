package hostservice

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
)

// The stores of a cache key that left the toolchain table go without an
// installation, once no attempt of the key is retained, and so do the
// project index of a project without a profile and every Mathlib directory
// that no profile names. A store that a build holds stays until the build
// ends.
func TestRetiredStoresGoWithoutAnInstallation(t *testing.T) {
	_, _, s := host(t, filepath.Join(t.TempDir(), "toolchain"), environment)
	state := t.TempDir()
	s.State = filepath.Join(state, "host")
	s.StoresOf = func(key string) Stores {
		return Stores{Head: filepath.Join(state, "native-lake-cache", key), WorkerNative: filepath.Join(state, "host", "workspaces", "native-cache", key),
			Outbox: filepath.Join(state, "host", "cache-outbox", key), Mathlib: MathlibGlob(state, key)}
	}
	retired := strings.Repeat("f", 64)
	path := func(parts ...string) string { return filepath.Join(append([]string{state}, parts...)...) }
	gone := []string{path("native-lake-cache", retired), path("host", "cache-outbox", retired), path("artifact-cache", "mathlib", retired),
		path("artifact-cache", "mathlib-rh", retired), path("native-lake-cache", environment, "projects", "removed"),
		path("artifact-cache", "mathlib-removed", environment), path("artifact-cache", "mathlib", environment)}
	kept := []string{path("native-lake-cache", environment, "artifacts"), path("native-lake-cache", environment, "projects", "rh"),
		path("host", "cache-outbox", environment), path("artifact-cache", "mathlib-rh", environment), path("artifact-cache", "other", retired)}
	busy := path("host", "workspaces", "native-cache", retired)
	for _, dir := range append(append(gone, kept...), busy) {
		write(t, filepath.Join(dir, "file"), "data", 0600)
	}
	write(t, path("native-lake-cache", environment, "cuenca.lock"), "", 0600)
	write(t, filepath.Join(busy, "cuenca.lock"), "", 0600)

	profiles := t.TempDir()
	config := filepath.Join(profiles, "config.toml")
	write(t, config, "cache", 0600)
	sum := sha256.Sum256([]byte("cache"))
	profile, err := json.Marshal(buildcontext.CacheProfile{CacheKey: environment, Directory: path("native-lake-cache", environment), Config: config,
		ConfigSHA256: hex.EncodeToString(sum[:]), Service: "cache", Scope: "owner/rh", MathlibCacheDirectory: path("artifact-cache", "mathlib-rh", environment)})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(profiles, environment, "rh", "profile.json"), string(profile), 0600)
	s.CacheProfiles = profiles

	// A retained attempt of the retired key keeps all its stores.
	attempts, err := attempt.Open(filepath.Join(s.State, "attempts"))
	if err != nil {
		t.Fatal(err)
	}
	s.Attempts = attempts
	spec := attempt.Spec{Version: attempt.Version, Name: "old-a1", SourceFormat: "git-recipe-v2", SourceSHA256: strings.Repeat("a", 64), CacheKey: retired, DeadlineSeconds: 600, ToolchainSHA256: strings.Repeat("d", 64)}
	if _, err := attempts.Accept(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	// The stores of the projects of the live key go at once.
	if run := s.retireStores(); run.Skip != "attempt_retained" || run.Removed != 3 {
		t.Fatalf("%+v", run)
	}
	if _, err := os.Stat(path("native-lake-cache", retired)); err != nil {
		t.Fatal("a store of a retained attempt went", err)
	}
	// After the release of the attempt.
	if s.Attempts, err = attempt.Open(filepath.Join(t.TempDir(), "attempts")); err != nil {
		t.Fatal(err)
	}
	lock, err := buildcontext.Lock(filepath.Join(busy, "cuenca.lock"), false, false)
	if err != nil {
		t.Fatal(err)
	}
	if run := s.retireStores(); run.Err != nil || run.Skip != "store_busy" || run.Removed != int64(len(gone))-3 {
		t.Fatalf("%+v", run)
	}
	for _, dir := range gone {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatal("a retired store stayed", dir)
		}
	}
	for _, dir := range append(kept, busy) {
		if _, err := os.Stat(dir); err != nil {
			t.Fatal("a store in use went", dir)
		}
	}
	lock.Close()
	if run := s.retireStores(); run.Err != nil || run.Skip != "" || run.Removed != 1 {
		t.Fatalf("%+v", run)
	}
	if _, err := os.Stat(busy); !os.IsNotExist(err) {
		t.Fatal("a retired store stayed after its build", err)
	}
}
