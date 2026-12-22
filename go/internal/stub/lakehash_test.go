package stub

import (
	"bytes"
	"fmt"
	"testing"
)

// The pinned vectors live in package lakehash. This checks that the pack
// hint uses that hash and keeps its exact-size check.
func TestLakeArchiveHashUsesLakeHash(t *testing.T) {
	data := make([]byte, 20)
	for i := range data {
		data[i] = byte(i)
	}
	// Lake.Hash.ofByteArray of the bytes 0..19, printed by the pinned Lean.
	got, err := lakeArchiveHash(bytes.NewReader(data), 20)
	if err != nil || fmt.Sprintf("%016x", got) != "d03356d3e7193790" {
		t.Fatalf("got %016x, %v", got, err)
	}
	if _, err := lakeArchiveHash(bytes.NewReader(data), 19); err == nil {
		t.Fatal("a longer archive was hashed")
	}
	if _, err := lakeArchiveHash(bytes.NewReader(data), 21); err == nil {
		t.Fatal("a shorter archive was hashed")
	}
}
