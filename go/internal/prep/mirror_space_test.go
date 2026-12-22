package prep

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/diskspace"
)

// The mirror source gives each mirror with the time of its last use. It
// removes no mirror that a reader holds, nor one that was used since the
// listing. It skips such a mirror without a skip reason, so the pass goes
// on with the next mirror.
func TestMirrorSourceRemovesUnusedMirrors(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(base, "origin")
	put(t, filepath.Join(src, "Main.lean"), "def main := 1\n")
	committedRepository(t, src)
	repository := Repository{URL: "file://" + filepath.ToSlash(src), Commit: gitOutput(t, src, "rev-parse", "HEAD")}
	mirrors := filepath.Join(base, "mirrors")
	mirror, release, err := ensureMirror(t.Context(), mirrors, repository)
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(mirrors, strings.Repeat("0", 64))
	put(t, filepath.Join(other, "HEAD"), "ref: refs/heads/main\n")
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(other, past, past); err != nil {
		t.Fatal(err)
	}

	source := MirrorSource(mirrors)
	w := source.Window()
	if len(w.Candidates) != 2 {
		t.Fatalf("%+v", w)
	}
	for _, c := range w.Candidates {
		freed, skip := source.Remove(c)
		if c.Time.Equal(past) && (skip != "" || freed == 0) || !c.Time.Equal(past) && (skip != "" || freed != 0) {
			t.Fatal(c, freed, skip)
		}
	}
	if _, err := os.Stat(other); !os.IsNotExist(err) {
		t.Fatal("an unused mirror stayed", err)
	}
	release()

	// A use after the listing keeps the mirror for this pass.
	w = source.Window()
	if err := useMirror(t.Context(), mirrors, repository); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Minute)
	if err := os.Chtimes(mirror, future, future); err != nil {
		t.Fatal(err)
	}
	if freed, skip := source.Remove(w.Candidates[0]); skip != "" || freed != 0 {
		t.Fatal(freed, skip)
	}
	if _, err := os.Stat(mirror); err != nil {
		t.Fatal("a mirror used since the listing went", err)
	}
	w = source.Window()
	if freed, skip := source.Remove(w.Candidates[0]); skip != "" || freed == 0 {
		t.Fatal(freed, skip)
	}
	if _, err := os.Stat(mirror); !os.IsNotExist(err) {
		t.Fatal("a released mirror stayed", err)
	}
}

// A pass below the target with a mirror in use and an unused mirror removes
// the unused mirror and ends without a new listing for the mirror in use.
func TestAPassSkipsAMirrorInUse(t *testing.T) {
	mirrors := t.TempDir()
	busy, unused := filepath.Join(mirrors, strings.Repeat("1", 64)), filepath.Join(mirrors, strings.Repeat("2", 64))
	for _, mirror := range []string{busy, unused} {
		put(t, filepath.Join(mirror, "HEAD"), "ref: refs/heads/main\n")
	}
	lease, err := buildcontext.Lock(busy+".lock", false, true)
	if err != nil {
		t.Fatal(err)
	}
	defer closeLease(lease)
	listings := 0
	source := MirrorSource(mirrors)
	loop := &diskspace.Loop{
		Path:    mirrors,
		Tasks:   []diskspace.Task{{Name: "mirrors", Source: countingSource{source, &listings}}},
		Measure: func(string) (uint64, uint64, error) { return 0, 100 << 30, nil },
	}
	start := time.Now()
	loop.Pass(t.Context())
	if elapsed := time.Since(start); elapsed > 5*time.Second || listings != 2 {
		t.Fatalf("the pass took %v and %d listings", elapsed, listings)
	}
	if _, err := os.Stat(busy); err != nil {
		t.Fatal("the mirror in use went", err)
	}
	if _, err := os.Stat(unused); !os.IsNotExist(err) {
		t.Fatal("the unused mirror stayed", err)
	}
	if s := loop.Status().Tasks[0]; s.Removed != 1 || s.RemovedBytes == 0 || s.Skip != "" {
		t.Fatalf("%+v", s)
	}
}

type countingSource struct {
	diskspace.Source
	listings *int
}

func (c countingSource) Window() diskspace.Window {
	*c.listings++
	return c.Source.Window()
}
