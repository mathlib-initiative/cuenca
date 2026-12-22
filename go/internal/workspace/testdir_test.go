package workspace

import (
	"os"
	"path/filepath"
	"testing"
)

// tempDir is t.TempDir with a cleanup that also deletes subvolumes, which
// seedless worker data uses when the tests run on Btrfs.
func tempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(func() {
		if err := removeTree(dir); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})
	return dir
}

// subvolumeDir returns a test directory on a filesystem with subvolumes, or
// skips the test. container/btrfs-tests.sh runs the tests on such a filesystem.
func subvolumeDir(t *testing.T) string {
	t.Helper()
	dir := tempDir(t)
	if !onSubvolumeFilesystem(dir) {
		t.Skip("the test directory is not on a filesystem with subvolumes; see container/btrfs-tests.sh")
	}
	return dir
}

// subvolumesUnder lists the subvolume roots below root.
func subvolumesUnder(t *testing.T, root string) []string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() && path != root && isSubvolume(path) {
			rel, _ := filepath.Rel(root, path)
			found = append(found, rel)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}
