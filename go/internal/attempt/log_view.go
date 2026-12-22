package attempt

import (
	"fmt"
	"io"
	"os"
	"strings"
)

// BoundedLog returns a snapshot-sized view of an already opened regular log.
// Small logs are unchanged. Large logs retain their beginning and end, with an
// explicit omission marker. The complete view, including its marker, fits the
// controller's build-log budget. Seeking avoids reading the omitted middle.
func BoundedLog(f *os.File) (io.Reader, int64, error) {
	return boundedLog(f, MaxRuntimeLogBytes)
}

func boundedLog(f *os.File, limit int64) (io.Reader, int64, error) {
	if limit < 128 {
		return nil, 0, fmt.Errorf("build log view budget is too small")
	}
	info, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	if !info.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("build log is not a regular file")
	}
	size := info.Size()
	if size <= limit {
		return io.NewSectionReader(f, 0, size), size, nil
	}
	// Give most of the budget to final diagnostics. Account for the marker in
	// the budget itself, including changes in the omitted byte count's width.
	head := limit / 8
	marker := ""
	for {
		tail := limit - head - int64(len(marker))
		omitted := size - head - tail
		next := fmt.Sprintf("\n[cuenca: omitted %d bytes from the middle of the build log; showing beginning and end.]\n", omitted)
		if len(next) == len(marker) {
			return io.MultiReader(io.NewSectionReader(f, 0, head), strings.NewReader(next), io.NewSectionReader(f, size-tail, tail)), limit, nil
		}
		marker = next
	}
}
