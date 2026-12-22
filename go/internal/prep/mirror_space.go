package prep

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/diskspace"
	"golang.org/x/sys/unix"
)

var mirrorName = regexp.MustCompile(`^[0-9a-f]{64}$`)

// MirrorSource gives the Git mirrors of directory to the free-space loop
// (package diskspace) as whole directories. The time of a mirror is its
// last use (ensureMirror). Remove takes the mirror's lease exclusively
// without waiting, and removes the mirror only when it was not used since
// the listing, so it removes no mirror that a fetch or a reader uses or
// has just fetched. It skips such a mirror and goes on with the next
// mirror. The lease files stay: a waiter can hold one open.
func MirrorSource(directory string) diskspace.Source {
	return &mirrorSource{directory: directory}
}

type mirrorSource struct {
	directory string
	window    []string
}

func (m *mirrorSource) Window() diskspace.Window {
	m.window = m.window[:0]
	entries, err := os.ReadDir(m.directory)
	if os.IsNotExist(err) {
		return diskspace.Window{}
	}
	if err != nil {
		return diskspace.Window{Skip: "mirrors_unavailable"}
	}
	var w diskspace.Window
	for _, entry := range entries {
		if !entry.IsDir() || !mirrorName.MatchString(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		w.Candidates = append(w.Candidates, diskspace.Candidate{Time: info.ModTime(), Ref: len(m.window)})
		m.window = append(m.window, entry.Name())
	}
	return w
}

func (m *mirrorSource) Remove(c diskspace.Candidate) (int64, string) {
	name := filepath.Join(m.directory, m.window[c.Ref])
	lease, err := buildcontext.Lock(name+".lock", true, true)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return 0, ""
	}
	if err != nil {
		return 0, "mirror_unavailable"
	}
	defer closeLease(lease)
	if info, err := os.Lstat(name); err != nil || info.ModTime().After(c.Time) {
		return 0, ""
	}
	bytes := diskspace.Allocated(name)
	if err := os.RemoveAll(name); err != nil {
		return 0, "remove_failed"
	}
	return bytes, ""
}
