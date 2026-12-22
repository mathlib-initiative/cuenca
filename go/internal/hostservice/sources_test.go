package hostservice

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
)

func TestSourceObjectsExpireAfterTheirLastUse(t *testing.T) {
	tc := filepath.Join(t.TempDir(), "tc", "default")
	for _, name := range []string{"lean", "lake"} {
		write(t, filepath.Join(tc, "bin", name), "#!/bin/sh\necho test-runtime\n", 0700)
	}
	client, _, service := host(t, tc, environment)
	store, err := attempt.Open(filepath.Join(service.State, "attempts"))
	if err != nil {
		t.Fatal(err)
	}
	store.MaxRunningAttempts = 2
	now := time.Now()
	service.Attempts, service.Peers, service.SourceRetention = store, map[string]bool{}, time.Hour
	service.Now = func() time.Time { return now }
	ctx := t.Context()
	put := func(content string) string {
		t.Helper()
		file := filepath.Join(t.TempDir(), "source.tar")
		write(t, file, content, 0600)
		sum := sha256.Sum256([]byte(content))
		digest := hex.EncodeToString(sum[:])
		if err := client.Upload(ctx, digest, file); err != nil {
			t.Fatal(err)
		}
		return digest
	}
	here := func(digest string) bool {
		_, err := os.Stat(filepath.Join(service.Sources, digest))
		return err == nil
	}
	expire := func(want int) {
		t.Helper()
		if run := service.ExpireSources(); run.Err != nil || run.Removed != int64(want) {
			t.Fatalf("removed %d objects, want %d: %v", run.Removed, want, run.Err)
		}
	}
	unused, asked, running, uploaded := put("unused"), put("asked for"), put("of an attempt"), put("uploaded again")
	spec := attempt.Spec{Version: attempt.Version, Name: "r-a1", SourceFormat: "git-recipe-v2", SourceSHA256: running, CacheKey: environment,
		LakeArguments: []string{"Main"}, DeadlineSeconds: 24 * 3600, ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
	}
	if _, err := client.StartAttempt(ctx, spec); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(service.Sources, ".upload-1"), "half", 0600)
	if err := os.Chtimes(filepath.Join(service.Sources, ".upload-1"), now, now); err != nil {
		t.Fatal(err)
	}
	expire(0)
	// Forty minutes later a caller asks for one object and sends another again.
	now = now.Add(40 * time.Minute)
	if held, err := client.HasSource(ctx, asked); err != nil || !held {
		t.Fatal(held, err)
	}
	if put("uploaded again") != uploaded {
		t.Fatal("digest")
	}
	// An hour after the uploads, the object that nobody used is gone, and
	// so is the rest of the broken upload. The attempt has not ended: its
	// source stays, whatever its age.
	now = now.Add(30 * time.Minute)
	expire(1)
	if here(unused) || !here(asked) || !here(running) || !here(uploaded) || here(".upload-1") {
		t.Fatal(here(unused), here(asked), here(running), here(uploaded), here(".upload-1"))
	}
	// A second attempt for the object that is gone is refused; the caller
	// stores the object again, as for a machine that never had it.
	second := spec
	second.Name, second.SourceSHA256 = "s-a1", unused
	if _, err := client.StartAttempt(ctx, second); code(err) != 409 {
		t.Fatal(err)
	}
	if held, err := client.HasSource(ctx, unused); err != nil || held {
		t.Fatal(held, err)
	}
	// During maintenance nothing goes.
	now = now.Add(2 * time.Hour)
	lock, err := buildcontext.Lock(service.MaintenanceLock, true, true)
	if err != nil {
		t.Fatal(err)
	}
	expire(0)
	lock.Close()
	// The attempt is cancelled before its start and so has ended; its
	// source goes with the others.
	if _, err := client.CancelAttempt(ctx, "r-a1"); err != nil {
		t.Fatal(err)
	}
	expire(3)
	if here(asked) || here(running) || here(uploaded) {
		t.Fatal("objects stay after their retention")
	}
	// Without a retention the service keeps every object.
	service.SourceRetention = 0
	kept := put("kept")
	now = now.Add(1000 * time.Hour)
	expire(0)
	if !here(kept) {
		t.Fatal("an object went without a retention")
	}
}

func TestRetentionOfSourceObjectsHasALeastValue(t *testing.T) {
	s := Service{SourceRetention: time.Minute}
	if _, err := s.Handler(); err == nil {
		t.Fatal("a retention of one minute passed")
	}
}
