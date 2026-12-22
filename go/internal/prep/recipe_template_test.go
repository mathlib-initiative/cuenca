package prep

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A template trusts only the sources of its head that nothing changed after
// publication: not a file edited in place, and not a file that arrived with a
// directory renamed into place, although its own change time is old.
func TestVerifiedSourcesExcludeChangesAfterPublication(t *testing.T) {
	dir := t.TempDir()
	write := func(path, content string) RecipeFile {
		t.Helper()
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(content))
		return RecipeFile{Path: path, Mode: 0644, Size: int64(len(content)), SHA256: hex.EncodeToString(sum[:])}
	}
	kept := write("workspace/Kept.lean", "def kept := 1\n")
	edited := write("workspace/Edited.lean", "def edited := 1\n")
	swapped := write("workspace/Sub/Dir/B.lean", "def b := 1\n")
	write("workspace/Sub/Evil/B.lean", "def b := 9\n")
	r := Recipe{Files: []RecipeFile{kept, edited, swapped}}

	time.Sleep(20 * time.Millisecond)
	published := time.Now()
	time.Sleep(20 * time.Millisecond)

	// The build edits a file in place, keeping its size, and swaps a
	// directory below the root. Neither changes the root directory.
	if err := os.WriteFile(filepath.Join(dir, "workspace/Edited.lean"), []byte("def edited := 2\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "workspace/Sub/Dir"), filepath.Join(dir, "workspace/Sub/Dir.old")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "workspace/Sub/Evil"), filepath.Join(dir, "workspace/Sub/Dir")); err != nil {
		t.Fatal(err)
	}

	verified, err := verifiedSources(t.Context(), dir, r, published)
	if err != nil {
		t.Fatal(err)
	}
	if len(verified) != 1 || verified[0] != kept {
		t.Fatalf("verified %v; want only %s", verified, kept.Path)
	}
}
