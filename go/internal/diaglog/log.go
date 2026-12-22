// Package diaglog bounds diagnostic files while retaining their beginning and
// recent output, and collects diagnostic step durations (PhaseTimes). It must
// not be used for correctness journals or build metadata.
package diaglog

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"sync"

	"golang.org/x/sys/unix"
)

// Limits bounds the prefix and each of two fixed tail files. State and lock
// files add at most 4096 bytes of content. Filesystem allocation adds overhead.
type Limits struct{ Prefix, Tail int64 }

var (
	Default = Limits{1 << 20, 3 << 20}
	Build   = Limits{4 << 20, 14 << 20}
	Stub    = Limits{2 << 20, 7 << 20}
)

type state struct {
	Version     int
	Limits      Limits
	Prefix      int64
	Sizes       [2]int64
	Generations [2]uint64
	Active      int
	Total       int64
}

func (s state) valid() bool {
	return s.Version == 1 && s.Limits.Prefix > 0 && s.Limits.Tail > 0 &&
		s.Limits.Prefix <= 64<<20 && s.Limits.Tail <= 64<<20 &&
		s.Limits.Prefix+2*s.Limits.Tail <= 63<<20 &&
		s.Prefix >= 0 && s.Prefix <= s.Limits.Prefix && s.Active >= 0 && s.Active < 2 &&
		s.Sizes[0] >= 0 && s.Sizes[0] <= s.Limits.Tail && s.Sizes[1] >= 0 && s.Sizes[1] <= s.Limits.Tail &&
		s.Total >= s.Prefix+s.Sizes[0]+s.Sizes[1]
}

func regular(path string, flags int) (*os.File, error) {
	fd, err := unix.Open(path, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("diagnostic file is not regular: %s", path)
	}
	return f, nil
}

func readState(path string) (state, error) {
	f, err := regular(path+".state", unix.O_RDONLY)
	if err != nil {
		return state{}, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 2049))
	var s state
	if err != nil {
		return s, err
	}
	if len(b) > 2048 || json.Unmarshal(b, &s) != nil || !s.valid() {
		return s, fmt.Errorf("invalid diagnostic state: %s", path)
	}
	return s, nil
}

func saveState(path string, s state) error {
	b, err := json.Marshal(s)
	if err != nil || len(b) > 2048 {
		return fmt.Errorf("diagnostic state exceeds its bound")
	}
	f, err := regular(path+".state.tmp", unix.O_CREAT|unix.O_WRONLY|unix.O_TRUNC)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	// Diagnostic state is atomic but not fsynced on every output chunk. It is
	// not publication authority and never changes the compiler outcome.
	return os.Rename(path+".state.tmp", path+".state")
}

// Writer serializes each write across processes. Its lock is separate from
// the files being reused, including when hundreds of stubs share one log.
type Writer struct {
	mu     sync.Mutex
	path   string
	lock   *os.File
	limits Limits
}

func Open(path string, limits Limits) (*Writer, error) {
	s := state{Version: 1, Limits: limits}
	if !s.valid() {
		return nil, fmt.Errorf("invalid diagnostic limits")
	}
	lock, err := regular(path+".lock", unix.O_CREAT|unix.O_RDWR)
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		lock.Close()
		return nil, err
	}
	keep := false
	defer func() {
		unix.Flock(int(lock.Fd()), unix.LOCK_UN)
		if !keep {
			lock.Close()
		}
	}()
	if previous, e := readState(path); e == nil {
		if previous.Limits != limits {
			return nil, fmt.Errorf("diagnostic limits differ")
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return nil, e
	} else {
		f, e := regular(path, unix.O_CREAT|unix.O_RDWR)
		if e != nil {
			return nil, e
		}
		st, e := f.Stat()
		f.Close()
		if e != nil || st.Size() > limits.Prefix {
			return nil, fmt.Errorf("existing diagnostic exceeds prefix bound")
		}
		s.Prefix, s.Total = st.Size(), st.Size()
		if e = saveState(path, s); e != nil {
			return nil, e
		}
	}
	keep = true
	return &Writer{path: path, lock: lock, limits: limits}, nil
}

func (w *Writer) Name() string { return w.path }
func (w *Writer) Close() error { w.mu.Lock(); defer w.mu.Unlock(); return w.lock.Close() }

func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := unix.Flock(int(w.lock.Fd()), unix.LOCK_EX); err != nil {
		return 0, err
	}
	defer unix.Flock(int(w.lock.Fd()), unix.LOCK_UN)
	s, err := readState(w.path)
	if err != nil {
		return 0, err
	}
	if s.Limits != w.limits || int64(len(p)) > math.MaxInt64-s.Total {
		return 0, fmt.Errorf("diagnostic bounds differ or byte counter overflow")
	}
	written := 0
	for len(p) > 0 {
		path, size, limit := w.path, s.Prefix, s.Limits.Prefix
		prefix := size < limit
		if !prefix {
			if s.Sizes[s.Active] == s.Limits.Tail {
				s.Active = 1 - s.Active
				if s.Generations[s.Active] == math.MaxUint64 {
					return written, fmt.Errorf("diagnostic generation overflow")
				}
				s.Generations[s.Active]++
				s.Sizes[s.Active] = 0
				// Publish the empty replacement before truncating. Readers never
				// mistake the old contents for the new generation after a crash.
				if err = saveState(w.path, s); err != nil {
					return written, err
				}
			}
			path = w.path + ".tail" + strconv.Itoa(s.Active)
			size, limit = s.Sizes[s.Active], s.Limits.Tail
		}
		f, e := regular(path, unix.O_CREAT|unix.O_RDWR)
		if e != nil {
			return written, e
		}
		// Remove any uncommitted suffix left by an interrupted writer.
		if e = f.Truncate(size); e != nil {
			f.Close()
			return written, e
		}
		n, e := f.WriteAt(p[:min(int64(len(p)), limit-size)], size)
		e = errors.Join(e, f.Close())
		if prefix {
			s.Prefix += int64(n)
		} else {
			s.Sizes[s.Active] += int64(n)
		}
		s.Total += int64(n)
		written += n
		if saveErr := saveState(w.path, s); saveErr != nil {
			return written, errors.Join(e, saveErr)
		}
		if e != nil {
			return written, e
		}
		if n == 0 {
			return written, io.ErrShortWrite
		}
		p = p[n:]
	}
	return written, nil
}

// Remove deletes all diagnostic pieces. The owner must have stopped writers.
func Remove(path string) error {
	var errs []error
	for _, suffix := range []string{"", ".tail0", ".tail1", ".state", ".state.tmp", ".lock"} {
		if e := os.Remove(path + suffix); e != nil && !errors.Is(e, os.ErrNotExist) {
			errs = append(errs, e)
		}
	}
	return errors.Join(errs...)
}
