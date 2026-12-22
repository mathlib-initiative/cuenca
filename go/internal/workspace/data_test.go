package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
)

func TestReleaseInterruptedSeedlessWorkerData(t *testing.T) {
	p, spec := fixture(t)
	profile := cacheProfileFixture(t, spec.CacheKey)
	_, input, err := FreezeCachePreparation(profile, nil, filepath.Join(t.TempDir(), "frozen"))
	if err != nil {
		t.Fatal(err)
	}
	spec.CachePreparation = &input
	p.materialize = func(_ context.Context, _ Spec, destination string) (buildcontext.Description, error) {
		put(t, filepath.Join(destination, "partial"), "source", 0600)
		return buildcontext.Description{}, context.Canceled
	}
	if _, err = p.Prepare(t.Context(), spec); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted preparation: %v", err)
	}
	dir := filepath.Join(p.StateDirectory(), spec.Handle())
	data := filepath.Join(dir, "data")
	if st, err := os.Stat(data); err != nil || st.Mode().Perm() != 0700 {
		t.Fatalf("workspace data directory: %v %v", st, err)
	}
	if got, want := isSubvolume(data), onSubvolumeFilesystem(dir); got != want {
		t.Fatalf("workspace data subvolume: got %t, want %t", got, want)
	}
	if found := subvolumesUnder(t, data); len(found) != 0 {
		t.Fatalf("workspace data contains nested subvolumes: %v", found)
	}
	held, err := buildcontext.Lock(filepath.Join(dir, "use.lock"), false, false)
	if err != nil {
		t.Fatal(err)
	}
	_, releaseErr := p.Release(t.Context(), spec.Handle())
	held.Close()
	if releaseErr == nil {
		t.Fatal("release accepted a locked workspace")
	}
	if released, err := p.Release(t.Context(), spec.Handle()); err != nil || released.State != "released" {
		t.Fatalf("release: %+v %v", released, err)
	}
	if _, err := os.Stat(data); !os.IsNotExist(err) {
		t.Fatalf("workspace data remains after release: %v", err)
	}
}

func TestReleaseLegacySeedlessWorkerDataDirectory(t *testing.T) {
	p, spec := fixture(t)
	spec.CachePreparation = &Source{Format: CachePreparationFormat, Location: "/cache-input", SHA256: strings.Repeat("c", 64)}
	dir := filepath.Join(p.StateDirectory(), spec.Handle())
	data := filepath.Join(dir, "data")
	put(t, filepath.Join(data, "work", "old-output"), "old workspace", 0600)
	put(t, filepath.Join(dir, "use.lock"), "", 0600)
	if err := save(dir, Record{Version: RecordVersion, Handle: spec.Handle(), State: "releasing", Spec: spec}); err != nil {
		t.Fatal(err)
	}
	if released, err := p.Release(t.Context(), spec.Handle()); err != nil || released.State != "released" {
		t.Fatalf("release: %+v %v", released, err)
	}
	if _, err := os.Stat(data); !os.IsNotExist(err) {
		t.Fatalf("legacy workspace data remains after release: %v", err)
	}
	if _, err := p.Prepare(t.Context(), spec); err == nil {
		t.Fatal("released legacy handle was recreated")
	}
}
