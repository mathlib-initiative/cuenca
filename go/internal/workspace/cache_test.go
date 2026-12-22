package workspace

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
)

func cacheProfileFixture(t *testing.T, environment string) *buildcontext.CacheProfile {
	t.Helper()
	dir := t.TempDir()
	config, mapping := "cache configuration", "accepted native mapping"
	put(t, filepath.Join(dir, "config.toml"), config, 0600)
	put(t, filepath.Join(dir, "map.jsonl"), mapping, 0600)
	return &buildcontext.CacheProfile{CacheKey: environment, Directory: filepath.Join(dir, "artifacts"), Config: filepath.Join(dir, "config.toml"), ConfigSHA256: cacheDigest([]byte(config)), Service: "private", Scope: "cuenca/test",
		Mappings: []buildcontext.CacheMapping{{Path: filepath.Join(dir, "map.jsonl"), SHA256: cacheDigest([]byte(mapping)), Service: "public", Scope: "upstream/test"}}}
}

func TestCachePreparationFreezesInputsWithoutArtifactPayloads(t *testing.T) {
	p := cacheProfileFixture(t, strings.Repeat("a", 64))
	put(t, filepath.Join(p.Directory, "artifacts", "unused.art"), strings.Repeat("not part of bundle", 10000), 0600)
	frozen, input, err := FreezeCachePreparation(p, []string{"+Main"}, filepath.Join(t.TempDir(), "frozen"))
	if err != nil {
		t.Fatal(err)
	}
	if frozen.Directory != p.Directory || !frozen.IsolateMappings || frozen.Config == p.Config || frozen.Mappings[0].Path == p.Mappings[0].Path || frozen.Mappings[0].Service != "public" || frozen.Mappings[0].Scope != "upstream/test" {
		t.Fatalf("incorrect frozen profile: %+v", frozen)
	}
	data, err := os.ReadFile(input.Location)
	if err != nil || len(data) > 4096 || cacheDigest(data) != input.SHA256 {
		t.Fatal("bundle included artifacts or changed its digest", err)
	}
	put(t, p.Config, "later configuration", 0600)
	put(t, p.Mappings[0].Path, "later accepted map", 0600)
	var b cacheBundle
	if err := json.Unmarshal(data, &b); err != nil || b.validate() != nil || string(b.Config.Data) != "cache configuration" || string(b.Mappings[0].Data) != "accepted native mapping" {
		t.Fatal("frozen inputs changed", err)
	}
	if _, _, err := FreezeCachePreparation(p, nil, filepath.Join(t.TempDir(), "bad")); err == nil {
		t.Fatal("changed pinned input accepted")
	}
}

func TestNativeWorkerJoinsWithoutCacheExecutionAndPinsRetry(t *testing.T) {
	p, spec := fixture(t)
	profile := cacheProfileFixture(t, spec.CacheKey)
	profile.MathlibCacheDirectory = t.TempDir()
	_, input, err := FreezeCachePreparation(profile, []string{"+Main"}, filepath.Join(t.TempDir(), "frozen"))
	if err != nil {
		t.Fatal(err)
	}
	spec.CachePreparation = &input
	put(t, filepath.Join(spec.ToolchainRoot, "bin/lake"), `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo test-runtime; exit; fi
# Worker admission must not run even the configured Mathlib cache helper.
exit 99
`, 0700)
	shared := filepath.Join(p.StateDirectory(), "native-cache", spec.CacheKey)
	put(t, filepath.Join(shared, "artifacts", "held.art"), "local native object", 0600)
	put(t, filepath.Join(shared, "outputs", "stale"), "must not select this map", 0600)
	r, err := p.Prepare(t.Context(), spec)
	if err != nil || r.State != "ready" || r.CachePreparation == nil || !r.CachePreparation.DependenciesOnly || r.CachePreparation.MathlibCacheGet || r.CachePreparation.CacheMiss || r.CachePreparation.ExitCode != 0 {
		t.Fatalf("worker input preparation: %+v %v", r, err)
	}
	c, err := buildcontext.Load(r.DescriptionFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(c.LakeDir, "build/lib/lean/Cached.olean")); !os.IsNotExist(err) {
		t.Fatal("worker restored project inputs before assignment", err)
	}
	if _, err := p.Prepare(t.Context(), spec); err != nil {
		t.Fatal("idempotent preparation failed", err)
	}
	other := spec
	changed := input
	changed.SHA256 = strings.Repeat("b", 64)
	other.CachePreparation = &changed
	if _, err := p.Prepare(t.Context(), other); err == nil {
		t.Fatal("handle accepted different cache inputs")
	}
	if _, err := p.Release(t.Context(), r.Handle); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(shared, "artifacts", "held.art")); err != nil {
		t.Fatal("release removed the persistent artifact cache", err)
	}
}

func TestCachePreparationRejectsBadBundleAndHeadParticipant(t *testing.T) {
	p, spec := fixture(t)
	profile := cacheProfileFixture(t, spec.CacheKey)
	_, input, err := FreezeCachePreparation(profile, nil, filepath.Join(t.TempDir(), "frozen"))
	if err != nil {
		t.Fatal(err)
	}
	spec.CachePreparation = &input
	for _, mutate := range []func(*Spec){
		func(s *Spec) { s.ParticipantID = HeadParticipant },
		func(s *Spec) {
			s.CachePreparation = &Source{Format: "unknown", Location: input.Location, SHA256: input.SHA256}
		},
	} {
		s := spec
		mutate(&s)
		if err := s.Validate(); err == nil {
			t.Fatal("invalid native preparation spec accepted")
		}
	}
	put(t, input.Location, `{"version":1}`, 0600)
	if _, err := p.Prepare(t.Context(), spec); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatal("changed bundle accepted", err)
	}
}

func TestCachePreparationPinsDependencyPackage(t *testing.T) {
	p := cacheProfileFixture(t, strings.Repeat("a", 64))
	p.Mappings[0].Package = "mathlib"
	frozen, input, err := FreezeCachePreparation(p, nil, filepath.Join(t.TempDir(), "frozen"))
	if err != nil {
		t.Fatal(err)
	}
	if frozen.Mappings[0].Package != "mathlib" {
		t.Fatal("head profile lost dependency package")
	}
	data, err := os.ReadFile(input.Location)
	if err != nil {
		t.Fatal(err)
	}
	var b cacheBundle
	if err := json.Unmarshal(data, &b); err != nil {
		t.Fatal(err)
	}
	if b.Mappings[0].Package != "mathlib" {
		t.Fatal("bundle lost dependency package")
	}
	worker, err := b.writeInputs(filepath.Join(t.TempDir(), "worker"), filepath.Join(t.TempDir(), "cache"))
	if err != nil || worker.Mappings[0].Package != "mathlib" {
		t.Fatalf("worker profile lost dependency package: %+v %v", worker, err)
	}
	p.Mappings[0].Package = "batteries"
	_, changed, err := FreezeCachePreparation(p, nil, filepath.Join(t.TempDir(), "changed"))
	if err != nil {
		t.Fatal(err)
	}
	if changed.SHA256 == input.SHA256 {
		t.Fatal("bundle digest does not pin the package")
	}
	b.Mappings[0].Package = "../escape"
	if b.validate() == nil {
		t.Fatal("invalid bundle package accepted")
	}
	b.Mappings[0].Package = "mathlib"
	b.Config.Package = "mathlib"
	if b.validate() == nil {
		t.Fatal("package selector accepted on configuration file")
	}
}

func TestCachePreparationPinsMathlibDirectory(t *testing.T) {
	p := cacheProfileFixture(t, strings.Repeat("a", 64))
	p.MathlibCacheDirectory = "/state/artifact-cache/mathlib"
	frozen, input, err := FreezeCachePreparation(p, nil, filepath.Join(t.TempDir(), "frozen"))
	if err != nil {
		t.Fatal(err)
	}
	if frozen.MathlibCacheDirectory != p.MathlibCacheDirectory {
		t.Fatal("head profile lost Mathlib path")
	}
	data, err := os.ReadFile(input.Location)
	if err != nil {
		t.Fatal(err)
	}
	var b cacheBundle
	if err := json.Unmarshal(data, &b); err != nil {
		t.Fatal(err)
	}
	worker, err := b.writeInputs(filepath.Join(t.TempDir(), "worker"), filepath.Join(t.TempDir(), "native-cache"))
	if err != nil || worker.MathlibCacheDirectory != p.MathlibCacheDirectory {
		t.Fatal("worker lost pinned Mathlib path", err)
	}
	p.MathlibCacheDirectory = "/state/artifact-cache/other"
	_, changed, err := FreezeCachePreparation(p, nil, filepath.Join(t.TempDir(), "changed"))
	if err != nil {
		t.Fatal(err)
	}
	if changed.SHA256 == input.SHA256 {
		t.Fatal("bundle does not pin Mathlib path")
	}
	b.MathlibCacheDirectory = "../escape"
	if b.validate() == nil {
		t.Fatal("invalid bundled Mathlib path accepted")
	}
}
