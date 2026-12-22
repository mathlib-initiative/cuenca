package workspace

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/btrfs"
)

func TestRemoveTreeDeletesSubvolumesAndFiles(t *testing.T) {
	dir := subvolumeDir(t)
	root := filepath.Join(dir, "tree")
	for _, sub := range []string{"plain/x", "a/.lake"} {
		if err := os.MkdirAll(filepath.Join(root, sub), 0700); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(root, "plain", "x", "f"), []byte("f"), 0600)
	outer := filepath.Join(root, "a", ".lake", "build")
	if err := createSubvolume(outer); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(outer, "f"), []byte("f"), 0600)
	// A subvolume inside a subvolume: the outer one cannot go with one call.
	if err := createSubvolume(filepath.Join(outer, "inner")); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(outer, "inner", "f"), []byte("f"), 0600)
	sealed := filepath.Join(root, "sealed")
	if err := createSubvolume(sealed); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(sealed, "f"), []byte("f"), 0600)
	if err := btrfs.SetReadOnly(sealed, true); err != nil {
		t.Fatal(err)
	}
	if err := removeTree(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("the tree still exists: %v", err)
	}
	if err := removeTree(root); err != nil {
		t.Fatalf("removal of a missing tree: %v", err)
	}
}
