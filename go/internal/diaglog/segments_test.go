package diaglog

import (
	"bytes"
	"fmt"
	"io"
	"path/filepath"
	"testing"
)

// A follower that reads a log by stream position, in bounded ranges, while the
// log grows past several rotations and then from a stored copy of its final
// view, prints every byte at its own position: it skips only bytes that
// rotation overwrote before it asked for them, and it never prints a byte twice.
func TestFollowerKeepsItsStreamPositionThroughRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "build.log")
	w, err := Open(path, Limits{Prefix: 100, Tail: 160})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	var stream bytes.Buffer
	position, printed := int64(0), map[int64]byte{}
	follow := func(read func(from int64) (io.Reader, int64, int64)) {
		for range 100 {
			r, start, n := read(position)
			if n == 0 {
				return
			}
			b, err := io.ReadAll(r)
			if err != nil || int64(len(b)) != n || start < position {
				t.Fatalf("range at %d: start %d, %d of %d bytes: %v", position, start, len(b), n, err)
			}
			for i, c := range b {
				if _, twice := printed[start+int64(i)]; twice {
					t.Fatalf("byte %d printed twice", start+int64(i))
				}
				printed[start+int64(i)] = c
			}
			position = start + n
		}
		t.Fatal("the follower does not reach the end")
	}
	live := func(from int64) (io.Reader, int64, int64) {
		v, err := OpenView(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { v.Close() })
		offset, start, n := v.Segments().Locate(from, 37)
		return v.Section(offset, n), start, n
	}
	for i := range 60 {
		line := fmt.Sprintf("line %02d of the build\n", i)
		stream.WriteString(line)
		if _, err := io.WriteString(w, line); err != nil {
			t.Fatal(err)
		}
		// The follower falls behind now and then.
		if i%20 == 0 {
			follow(live)
		}
	}
	follow(live)
	check := func() {
		t.Helper()
		for p, c := range printed {
			if stream.Bytes()[p] != c {
				t.Fatalf("byte %d is %q, not %q", p, c, stream.Bytes()[p])
			}
		}
	}
	if position != int64(stream.Len()) || len(printed) == stream.Len() {
		t.Fatalf("live position %d of %d, %d bytes printed: the follower must miss some", position, stream.Len(), len(printed))
	}
	check()

	// The stored copy of the final view continues at the same positions.
	v, err := OpenView(path)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := io.ReadAll(v)
	v.Close()
	if err != nil {
		t.Fatal(err)
	}
	segs, err := ParseSegments(v.Segments().String())
	if err != nil {
		t.Fatal(err)
	}
	position, printed = 0, map[int64]byte{}
	follow(func(from int64) (io.Reader, int64, int64) {
		offset, start, n := segs.Locate(from, 37)
		return bytes.NewReader(stored[offset : offset+n]), start, n
	})
	if position != int64(stream.Len()) || int64(len(printed)) != int64(len(stored))-markerBytes(t, stored) {
		t.Fatalf("stored position %d of %d, %d bytes printed", position, stream.Len(), len(printed))
	}
	check()
}

// markerBytes is the length of the omission marker in a view.
func markerBytes(t *testing.T, view []byte) int64 {
	t.Helper()
	start := bytes.Index(view, []byte("\n[cuenca: omitted"))
	if start < 0 {
		t.Fatal("the log did not rotate")
	}
	return int64(bytes.Index(view[start+1:], []byte("\n")) + 2)
}
