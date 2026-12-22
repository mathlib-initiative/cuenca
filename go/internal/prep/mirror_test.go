package prep

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// mirrorObjects returns the packed object count of a mirror and fails when the
// mirror holds loose objects: every fetch must store one pack.
func mirrorObjects(t *testing.T, mirror string) int {
	t.Helper()
	counts := map[string]int{}
	for line := range strings.SplitSeq(gitOutput(t, mirror, "count-objects", "-v"), "\n") {
		if name, value, ok := strings.Cut(line, ": "); ok {
			counts[name], _ = strconv.Atoi(value)
		}
	}
	if counts["count"] != 0 {
		t.Fatalf("mirror holds %d loose objects", counts["count"])
	}
	return counts["in-pack"]
}

func TestMirrorFetchesOnlyNewObjectsAndKeepsPinnedIdentity(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(base, "origin")
	for i := range 20 {
		put(t, filepath.Join(src, fmt.Sprintf("File%02d.lean", i)), strings.Repeat(fmt.Sprintf("def f%d := %d\n", i, i), 50))
	}
	committedRepository(t, src)
	url := "file://" + filepath.ToSlash(src)
	first := gitOutput(t, src, "rev-parse", "HEAD")
	mirrors := filepath.Join(base, "mirrors")
	mirror, release, err := ensureMirror(t.Context(), mirrors, Repository{URL: url, Commit: first})
	if err != nil {
		t.Fatal(err)
	}
	release()
	full := mirrorObjects(t, mirror)
	if got := gitOutput(t, mirror, "rev-parse", mirrorRef); got != first {
		t.Fatalf("%s is %s, want %s", mirrorRef, got, first)
	}

	// The next commit changes one file. The server sees the previous snapshot
	// through the ref and sends only the new commit, trees and blob. Fix-thin
	// may add a delta base, so the bound is loose.
	put(t, filepath.Join(src, "File03.lean"), "def changed := 1\n")
	runGit(t, src, "-c", "user.name=Recipe Test", "-c", "user.email=recipe@example.invalid", "commit", "-qam", "later")
	second := gitOutput(t, src, "rev-parse", "HEAD")
	if err := useMirror(t.Context(), mirrors, Repository{URL: url, Commit: second}); err != nil {
		t.Fatal(err)
	}
	if added := mirrorObjects(t, mirror) - full; added <= 0 || 2*added >= full {
		t.Fatalf("second fetch stored %d objects; the first stored %d", added, full)
	}
	if got := gitOutput(t, mirror, "rev-parse", mirrorRef); got != second {
		t.Fatalf("%s is %s after the second fetch, want %s", mirrorRef, got, second)
	}

	// An older commit stays a hit without the origin and does not move the ref.
	if err := os.Rename(src, src+"-offline"); err != nil {
		t.Fatal(err)
	}
	if err := useMirror(t.Context(), mirrors, Repository{URL: url, Commit: first}); err != nil {
		t.Fatal("old mirrored commit needed the origin: ", err)
	}
	if got := gitOutput(t, mirror, "rev-parse", mirrorRef); got != second {
		t.Fatalf("a hit moved %s to %s", mirrorRef, got)
	}

	// A pin that the origin lacks fails and leaves the ref and the objects.
	if err := os.Rename(src+"-offline", src); err != nil {
		t.Fatal(err)
	}
	if err := useMirror(t.Context(), mirrors, Repository{URL: url, Commit: strings.Repeat("1", 40)}); err == nil {
		t.Fatal("fetched a commit that the origin does not have")
	}
	if got := gitOutput(t, mirror, "rev-parse", mirrorRef); got != second {
		t.Fatalf("a failed fetch moved %s to %s", mirrorRef, got)
	}
	for _, commit := range []string{first, second} {
		if err := exec.Command("git", "-C", mirror, "cat-file", "-e", commit+"^{commit}").Run(); err != nil {
			t.Fatalf("mirror lost commit %s", commit)
		}
	}
}

// useMirror calls ensureMirror and releases the mirror at once.
func useMirror(ctx context.Context, directory string, r Repository) error {
	_, release, err := ensureMirror(ctx, directory, r)
	if err == nil {
		release()
	}
	return err
}
