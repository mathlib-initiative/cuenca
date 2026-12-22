package artifactio

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// TestWriteFileAtomic_ConcurrentWritersStableReader checks that a reader sees
// the whole file while concurrent writers replace it with the same contents.
// WriteFile guarantees this because it renames a complete sibling. A writer
// that opens the file with os.Create fails this test, because os.Create
// truncates the file before the new bytes arrive.
func TestWriteFileAtomic_ConcurrentWritersStableReader(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "blob.bin")
	want := bytes.Repeat([]byte{0xab}, 1<<20) // 1 MiB

	if _, err := WriteFile(dst, bytes.NewReader(want)); err != nil {
		t.Fatalf("seed: %v", err)
	}

	const writers = 8
	const reads = 200
	stop := make(chan struct{})

	var wg sync.WaitGroup
	for range writers {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := WriteFile(dst, bytes.NewReader(want)); err != nil {
					t.Errorf("write: %v", err)
					return
				}
			}
		})
	}

	for i := range reads {
		got, err := os.ReadFile(dst)
		if err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("read %d: short/partial file (got %d bytes, want %d)", i, len(got), len(want))
		}
	}
	close(stop)
	wg.Wait()
}

// TestWriteFileAtomic_NoTempLeftovers verifies that a successful write
// leaves no temporary sibling.
func TestWriteFileAtomic_NoTempLeftovers(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "x.bin")
	if _, err := WriteFile(dst, bytes.NewReader([]byte("hello"))); err != nil {
		t.Fatalf("write: %v", err)
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	for _, e := range ents {
		if e.Name() != "x.bin" {
			t.Errorf("unexpected file left behind: %q", e.Name())
		}
	}
}
