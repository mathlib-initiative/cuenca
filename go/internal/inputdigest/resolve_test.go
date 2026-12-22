package inputdigest

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"

	"sync"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/artifactio"
)

func putFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func digestString(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func TestResolveReturnsRelativeDescriptorsInOrder(t *testing.T) {
	root := t.TempDir()
	first, second := "First.olean.private", "Second.ir.sig"
	putFile(t, filepath.Join(root, first), "first raw input")
	putFile(t, filepath.Join(root, second), "second raw input")

	paths := []string{filepath.Join(root, second), first}
	want := []string{"second raw input", "first raw input"}
	for range 2 {
		result, err := Resolve(t.Context(), root, paths)
		if err != nil {
			t.Fatal(err)
		}
		for i, descriptor := range result {
			if descriptor.Path != filepath.Base(paths[i]) ||
				descriptor.SHA256 != digestString(want[i]) || descriptor.Size != int64(len(want[i])) {
				t.Fatalf("input %d: %+v", i, descriptor)
			}
		}
	}
}

func TestResolveInvalidatesChangesAtSamePath(t *testing.T) {
	root := t.TempDir()
	relative := "Main.olean"
	path := filepath.Join(root, relative)
	timestamp := time.Unix(1700000000, 0)

	check := func(content string) {
		t.Helper()
		result, err := Resolve(t.Context(), root, []string{path})
		if err != nil {
			t.Fatal(err)
		}
		if result[0].SHA256 != digestString(content) {
			t.Fatalf("digest for %q: %+v", content, result)
		}
	}
	resetTimestamp := func(path string) {
		t.Helper()
		if err := os.Chtimes(path, timestamp, timestamp); err != nil {
			t.Fatal(err)
		}
	}
	putFile(t, path, "aaa")
	resetTimestamp(path)
	check("aaa")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	putFile(t, path, "bbb") // Change bytes while preserving inode, size and mtime.
	resetTimestamp(path)
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(info, after) || !info.ModTime().Equal(after.ModTime()) {
		t.Fatal("in-place update did not preserve inode and modification time")
	}
	check("bbb")

	replacement := filepath.Join(root, "replacement")
	putFile(t, replacement, "ccc")
	resetTimestamp(replacement)
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	check("ccc")
}

func TestResolveConcurrentReads(t *testing.T) {
	root := t.TempDir()
	relative := "Main.olean"
	putFile(t, filepath.Join(root, relative), "exact bytes")
	var group sync.WaitGroup
	for range 16 {
		group.Go(func() {
			result, err := Resolve(t.Context(), root, []string{relative})
			if err != nil {
				t.Error(err)
				return
			}
			if result[0].SHA256 != digestString("exact bytes") {
				t.Errorf("unexpected digest: %+v", result)
			}
		})
	}
	group.Wait()

}

func TestResolveRejectsEscapesAndOversizedInputs(t *testing.T) {
	root, outer := t.TempDir(), t.TempDir()
	outside := filepath.Join(outer, "Outside.olean")
	putFile(t, outside, "outside")
	if err := os.Symlink(outside, filepath.Join(root, "Escape.olean")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "Directory.olean"), 0700); err != nil {
		t.Fatal(err)
	}
	oversized := filepath.Join(root, "Oversized.olean")
	putFile(t, oversized, "")
	if err := os.Truncate(oversized, artifactio.MaxSize+1); err != nil {
		t.Fatal(err)
	}
	paths := []string{outside, "../Outside.olean", "a/../x.olean", "Escape.olean", "Directory.olean", "Oversized.olean", "setup.json"}
	for _, path := range paths {
		if result, err := Resolve(t.Context(), root, []string{path}); err == nil {
			t.Errorf("accepted invalid path %q: %+v", path, result)
		}
	}
}
