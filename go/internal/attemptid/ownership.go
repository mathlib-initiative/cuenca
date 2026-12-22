package attemptid

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"
)

type Ownership struct {
	files []*os.File
	once  sync.Once
}

// ClaimRoots excludes another head or worker from these writable roots.
func ClaimRoots(id string, roots ...string) (_ *Ownership, err error) {
	if err := Validate(id); err != nil {
		return nil, err
	}
	ownership := &Ownership{}
	defer func() {
		if err != nil {
			ownership.Close()
		}
	}()
	if id == "" {
		return ownership, nil
	}
	seen := map[string]bool{}
	for _, root := range roots {
		if !filepath.IsAbs(root) {
			return nil, fmt.Errorf("build roots must be absolute")
		}
		if err := os.MkdirAll(root, 0755); err != nil {
			return nil, err
		}
		canonical, err := filepath.EvalSymlinks(root)
		if err != nil {
			return nil, err
		}
		if seen[canonical] {
			continue
		}
		seen[canonical] = true
		fd, err := unix.Open(filepath.Join(canonical, ".lake-cuenca-attempt"), unix.O_CREAT|unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0600)
		if err != nil {
			return nil, err
		}
		f := os.NewFile(uintptr(fd), canonical)
		ownership.files = append(ownership.files, f)
		if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
			return nil, fmt.Errorf("build root already in use: %s", root)
		}
		data, err := io.ReadAll(io.LimitReader(f, 256))
		if err != nil {
			return nil, err
		}
		if len(data) != 0 && string(data) != id+"\n" {
			return nil, fmt.Errorf("root belongs to another build: %s", root)
		}
		if len(data) == 0 {
			if _, err := f.WriteString(id + "\n"); err != nil {
				return nil, err
			}
			if err := f.Sync(); err != nil {
				return nil, err
			}
		}
	}
	return ownership, nil
}

func (o *Ownership) Files() []*os.File { return append([]*os.File{}, o.files...) }
func (o *Ownership) Close() {
	if o != nil {
		o.once.Do(func() {
			for _, f := range o.files {
				f.Close()
			}
		})
	}
}
