package diaglog

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// View presents one ordinary text stream. A plain file without diaglog state
// (an unmanaged log) is presented unchanged.
// Fixed tail files are never unlinked during rotation, so slow readers cannot
// retain deleted generations and defeat the disk bound.
type View struct {
	io.Reader
	Size int64
	// Total is the length of the stream that the writers wrote. It is
	// larger than Size when rotation overwrote some of it.
	Total   int64
	ModTime time.Time
	Managed bool
	base    *os.File
	files   []*os.File
	// pieces are the ordered parts of the view. Tail starts in them by offset.
	pieces []piece
}

// piece is one part of a view. from returns its bytes from an offset to its end.
// An atomic piece (the omission marker) appears whole or not at all in a tail.
type piece struct {
	// position is where the piece starts in the written stream, or -1 for
	// the omission marker, which the writers did not write.
	position int64
	size     int64
	atomic   bool
	from     func(offset int64) io.Reader
}

func (v *View) add(p piece) {
	v.pieces = append(v.pieces, p)
	v.Size += p.size
}

// Tail returns at most limit bytes from the end of the view, the byte count,
// and whether bytes before them were left out. It seeks to the retained pieces
// and reads none of the bytes it leaves out. Live tail pieces keep their
// generation checks, so a rotation during the read gives an error.
func (v *View) Tail(limit int64) (io.Reader, int64, bool) {
	limit = max(limit, 0)
	var readers []io.Reader
	n := int64(0)
	for i := len(v.pieces) - 1; i >= 0 && n < limit; i-- {
		p := v.pieces[i]
		take := min(p.size, limit-n)
		if p.atomic && take < p.size {
			break
		}
		if take > 0 {
			readers = append(readers, p.from(p.size-take))
			n += take
		}
	}
	slices.Reverse(readers)
	return io.MultiReader(readers...), n, n < v.Size
}

func section(f *os.File, size int64) func(int64) io.Reader {
	return func(offset int64) io.Reader { return io.NewSectionReader(f, offset, size-offset) }
}

func (v *View) Close() error {
	var errs []error
	for _, f := range v.files {
		errs = append(errs, f.Close())
	}
	return errors.Join(errs...)
}

// OpenView snapshots committed byte ranges. A live tail overwritten before it
// is read returns an error; it never silently mixes generations. Locks cover
// only bounded local reads, never a client's network writes.
func OpenView(path string) (_ *View, err error) {
	base, err := regular(path, unix.O_RDONLY)
	if err != nil {
		return nil, err
	}
	v := &View{base: base, files: []*os.File{base}}
	defer func() {
		if err != nil {
			v.Close()
		}
	}()
	st, err := base.Stat()
	if err != nil {
		return nil, err
	}
	v.ModTime = st.ModTime()
	if _, e := os.Lstat(path + ".state"); errors.Is(e, os.ErrNotExist) {
		v.add(piece{size: st.Size(), from: section(base, st.Size())})
		v.Total = st.Size()
		v.Reader = v.pieces[0].from(0)
		return v, nil
	} else if e != nil {
		return nil, e
	}
	lock, err := regular(path+".lock", unix.O_RDONLY)
	if err != nil {
		return nil, err
	}
	v.files = append(v.files, lock)
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_SH); err != nil {
		return nil, err
	}
	defer unix.Flock(int(lock.Fd()), unix.LOCK_UN)
	s, err := readState(path)
	if err != nil {
		return nil, err
	}
	st, err = base.Stat()
	if err != nil {
		return nil, err
	}
	if st.Size() < s.Prefix {
		return nil, fmt.Errorf("diagnostic prefix is incomplete")
	}
	v.Managed = true
	v.Total = s.Total
	v.add(piece{size: s.Prefix, from: section(base, s.Prefix)})
	omitted := s.Total - s.Prefix - s.Sizes[0] - s.Sizes[1]
	if omitted > 0 {
		marker := fmt.Sprintf("\n[cuenca: omitted %d diagnostic bytes; showing beginning and recent output.]\n", omitted)
		v.add(piece{position: -1, size: int64(len(marker)), atomic: true, from: func(offset int64) io.Reader { return strings.NewReader(marker[offset:]) }})
	}
	position := s.Total - s.Sizes[0] - s.Sizes[1]
	for _, index := range []int{1 - s.Active, s.Active} {
		if s.Sizes[index] == 0 {
			continue
		}
		f, e := regular(path+".tail"+strconv.Itoa(index), unix.O_RDONLY)
		if e != nil {
			return nil, e
		}
		v.files = append(v.files, f)
		st, e := f.Stat()
		if e != nil {
			return nil, e
		}
		if st.Size() < s.Sizes[index] {
			return nil, fmt.Errorf("diagnostic tail is incomplete")
		}
		generation, size := s.Generations[index], s.Sizes[index]
		v.add(piece{position: position, size: size, from: func(offset int64) io.Reader {
			return &tailReader{path: path, lock: lock, file: f, index: index, generation: generation, size: size, offset: offset}
		}})
		position += size
	}
	parts := make([]io.Reader, len(v.pieces))
	for i, p := range v.pieces {
		parts[i] = p.from(0)
	}
	v.Reader = io.MultiReader(parts...)
	return v, nil
}

type tailReader struct {
	path         string
	lock, file   *os.File
	index        int
	generation   uint64
	size, offset int64
}

func (r *tailReader) Read(p []byte) (int, error) {
	if r.offset >= r.size {
		return 0, io.EOF
	}
	if err := unix.Flock(int(r.lock.Fd()), unix.LOCK_SH); err != nil {
		return 0, err
	}
	defer unix.Flock(int(r.lock.Fd()), unix.LOCK_UN)
	s, err := readState(r.path)
	if err != nil {
		return 0, err
	}
	if s.Generations[r.index] != r.generation {
		return 0, fmt.Errorf("diagnostic tail changed during reading; request a new view")
	}
	p = p[:min(int64(len(p)), r.size-r.offset, 64<<10)]
	n, err := r.file.ReadAt(p, r.offset)
	r.offset += int64(n)
	return n, err
}

// Bounded returns at most limit bytes of an unmanaged log: its beginning and
// its end. Managed logs have a smaller storage bound and return unchanged.
func (v *View) Bounded(limit int64) (io.Reader, int64, error) {
	if v.Managed || v.Size <= limit {
		return v, v.Size, nil
	}
	if limit < 128 {
		return nil, 0, fmt.Errorf("diagnostic view budget is too small")
	}
	head, marker := limit/8, ""
	for {
		tail := limit - head - int64(len(marker))
		next := fmt.Sprintf("\n[cuenca: omitted %d bytes from the middle of the build log; showing beginning and end.]\n", v.Size-head-tail)
		if len(next) == len(marker) {
			return io.MultiReader(io.NewSectionReader(v.base, 0, head), strings.NewReader(next), io.NewSectionReader(v.base, v.Size-tail, tail)), limit, nil
		}
		marker = next
	}
}
