package stub

import (
	"io"

	"github.com/mathlib-initiative/cuenca/go/internal/lakehash"
)

// lakeArchiveHash returns Lake's content hash of an archive,
// Lake.Hash.ofByteArray (see package lakehash for the provenance). The
// publisher uses it only as a lookup key: it accepts an archive only when
// Lake's own cache entry artifacts/<hash>.ltar exists with the recorded size.
// A wrong value finds no entry and publishes nothing.
func lakeArchiveHash(r io.Reader, size int64) (uint64, error) {
	return lakehash.Reader(r, size)
}
