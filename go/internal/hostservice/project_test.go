package hostservice

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/lakehash"
)

// projectHost is a head that keeps native caches by project, with one
// installed project "rh" whose store is returned.
func projectHost(t *testing.T) (*Client, *attempt.Store, attempt.Spec, string) {
	t.Helper()
	tc := filepath.Join(t.TempDir(), "tc", "default")
	for _, name := range []string{"lean", "lake"} {
		write(t, filepath.Join(tc, "bin", name), "#!/bin/sh\necho test-runtime\n", 0700)
	}
	client, _, service := host(t, tc, environment)
	store, err := attempt.Open(filepath.Join(service.State, "attempts"))
	if err != nil {
		t.Fatal(err)
	}
	service.Attempts, service.Peers = store, map[string]bool{}
	sum := sha256.Sum256([]byte("frozen sources"))
	source := filepath.Join(t.TempDir(), "source.tar")
	write(t, source, "frozen sources", 0600)
	if err := client.Upload(t.Context(), hex.EncodeToString(sum[:]), source); err != nil {
		t.Fatal(err)
	}
	profiles, cache := t.TempDir(), filepath.Join(t.TempDir(), "store")
	config := filepath.Join(profiles, "rh", "config.toml")
	write(t, config, "cache", 0600)
	configSum := sha256.Sum256([]byte("cache"))
	profile, err := json.Marshal(buildcontext.CacheProfile{CacheKey: environment, Directory: cache, Config: config, ConfigSHA256: hex.EncodeToString(configSum[:]), Service: "cache", Scope: "owner/rh"})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(profiles, environment, "rh", "profile.json"), string(profile), 0600)
	service.CacheProfiles = profiles
	return client, store, attempt.Spec{Version: attempt.Version, Name: "r-a1", SourceFormat: "git-recipe-v2", SourceSHA256: hex.EncodeToString(sum[:]), CacheKey: environment,
		LakeArguments: []string{"Main"}, DeadlineSeconds: 600, WorkerCache: true, ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
	}, cache
}

// A head with per-project profiles refuses an attempt that names no project
// or one without a profile, before it writes anything.
func TestProjectHostAdmitsOnlyInstalledProjects(t *testing.T) {
	client, store, spec, _ := projectHost(t)
	for _, project := range []string{"", "tauceti"} {
		v := spec
		v.Project = project
		if _, err := client.StartAttempt(t.Context(), v); code(err) != http.StatusConflict {
			t.Fatalf("project %q: %v", project, err)
		}
	}
	// The head's sandboxed Lake needs the worker-cache preparation.
	plain := spec
	plain.Project, plain.WorkerCache = "rh", false
	if _, err := client.StartAttempt(t.Context(), plain); code(err) != http.StatusConflict {
		t.Fatalf("attempt without worker_cache: %v", err)
	}
	if active, err := store.Active(); err != nil || len(active) != 0 {
		t.Fatal(active, err)
	}
	spec.Project = "rh"
	if _, err := client.StartAttempt(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
}

// The evidence of an attempt whose build died is served only after the
// artifacts of its private upper are in the shared store.
func TestEvidenceWaitsForTheIngestOfADeadBuild(t *testing.T) {
	client, store, spec, cache := projectHost(t)
	spec.Project = "rh"
	if _, err := client.StartAttempt(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	run, err := store.Begin(spec.Name)
	if err != nil {
		t.Fatal(err)
	}
	// The build's Lake wrote an artifact into its upper and the process died.
	data := []byte("module bytes")
	name := lakehash.Hex(lakehash.Bytes(data)) + ".olean"
	write(t, filepath.Join(buildcontext.BuildOverlayDirectory(cache, spec.Name), "upper", name), string(data), 0600)
	write(t, filepath.Join(store.ResultDirectory(spec.Name), "lake-outputs.jsonl"), "{}\n", 0600)
	if err := run.End(); err != nil {
		t.Fatal(err)
	}
	// Another build holds the store: the evidence waits.
	lock, err := buildcontext.Lock(filepath.Join(cache, "cuenca.lock"), true, true)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := client.AttemptCacheFile(t.Context(), spec.Name, "outputs", &out); code(err) != http.StatusServiceUnavailable {
		t.Fatalf("evidence before the ingest: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cache, "artifacts", name)); !os.IsNotExist(err) {
		t.Fatalf("ingested under another build's lock: %v", err)
	}
	lock.Close()
	if err := client.AttemptCacheFile(t.Context(), spec.Name, "outputs", &out); err != nil || out.String() != "{}\n" {
		t.Fatalf("evidence: %q %v", out.String(), err)
	}
	if got, err := os.ReadFile(filepath.Join(cache, "artifacts", name)); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("artifact not in the store: %q %v", got, err)
	}
	if _, err := os.Stat(buildcontext.BuildOverlayDirectory(cache, spec.Name)); !os.IsNotExist(err) {
		t.Fatalf("the build directory stays: %v", err)
	}
}
