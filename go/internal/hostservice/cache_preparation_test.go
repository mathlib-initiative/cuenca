package hostservice

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

func TestCachePreparationUsesPinnedSourceTransport(t *testing.T) {
	tc := filepath.Join(t.TempDir(), "tc", "default")
	for _, name := range []string{"lean", "lake"} {
		write(t, filepath.Join(tc, "bin", name), "#!/bin/sh\nif [ \"$1\" = --version ]; then echo test-runtime; exit; fi\nexit 99\n", 0700)
	}
	client, _, service := host(t, tc, environment)
	dir := t.TempDir()
	config := filepath.Join(dir, "config.toml")
	write(t, config, "cache configuration", 0600)
	sum := sha256.Sum256([]byte("cache configuration"))
	profile := &buildcontext.CacheProfile{CacheKey: environment, Directory: filepath.Join(dir, "persistent"), Config: config, ConfigSHA256: hex.EncodeToString(sum[:]), Service: "cache", Scope: "cuenca/test"}
	_, input, err := workspace.FreezeCachePreparation(profile, []string{"+Main"}, filepath.Join(dir, "frozen"))
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Upload(t.Context(), input.SHA256, input.Location); err != nil {
		t.Fatal(err)
	}
	spec := workspace.Spec{Version: workspace.Version, AttemptID: "cache", ParticipantID: "worker-1", CacheKey: environment, ToolchainRoot: tc, Source: workspace.Source{Format: "git-recipe-v2", Location: "sha256:" + strings.Repeat("c", 64), SHA256: strings.Repeat("c", 64)}, CachePreparation: &input, ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"}
	if _, err := client.Prepare(t.Context(), spec); err == nil {
		t.Fatal("worker accepted caller-local cache path")
	}
	input.Location = "sha256:" + input.SHA256
	// Source materialization and pin validation use the context-bounded
	// preparation transport.
	client.http.Timeout = time.Nanosecond
	prepared, err := client.Prepare(t.Context(), spec)
	if err != nil || prepared.Record.State != "ready" {
		t.Fatalf("cache preparation: %+v %v", prepared, err)
	}
	receipt := prepared.Record.CachePreparation
	if receipt == nil || !receipt.DependenciesOnly || receipt.MathlibCacheGet || receipt.CacheMiss || receipt.ExitCode != 0 || receipt.ConfigSHA256 != profile.ConfigSHA256 {
		t.Fatalf("worker preparation receipt: %+v", receipt)
	}
	if prepared.Record.Spec.CachePreparation.Location != filepath.Join(service.Sources, input.SHA256) {
		t.Fatal("cache blob did not use the host's source store")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(prepared.Record.DescriptionFile), "workspace/.lake/build")); !os.IsNotExist(err) {
		t.Fatalf("expected no build outputs before assignment, got %v", err)
	}
	if _, err := client.Prepare(t.Context(), spec); err != nil {
		t.Fatal("idempotent cache preparation failed", err)
	}
}
