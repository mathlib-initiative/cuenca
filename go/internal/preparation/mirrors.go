package preparation

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/mathlib-initiative/cuenca/go/internal/diskspace"
)

// CaptureMirrors gives the capture mirror directory dir to the free-space
// loop (package diskspace) as one candidate: the sandbox of a preparation
// writes it, so every entry counts, whatever its name. Its time is the
// newest modification of the directory and its entries. Remove replaces the
// whole directory with an empty one while no preparation is active (Idle):
// a capture reads its mirror until it ends.
//
// The capture mirrors are separate from the workspace mirrors: the sandbox
// writes these, and nothing trusts their content (see prep.VerifyPinned).
func (s *Store) CaptureMirrors(dir string) diskspace.Source {
	return &captureMirrors{store: s, dir: dir}
}

type captureMirrors struct {
	store *Store
	dir   string
}

func (c *captureMirrors) Window() diskspace.Window {
	// An interrupted Remove can leave the old tree (dir.old). It makes a
	// candidate also when the directory is empty; Remove deletes it and
	// counts its bytes.
	_, err := os.Lstat(c.dir + ".old")
	leftover := err == nil
	info, err := os.Lstat(c.dir)
	if err != nil {
		if leftover {
			return diskspace.Window{Candidates: []diskspace.Candidate{{}}}
		}
		return diskspace.Window{}
	}
	newest := info.ModTime()
	entries, _ := os.ReadDir(c.dir)
	if len(entries) == 0 && !leftover {
		return diskspace.Window{}
	}
	for _, e := range entries {
		if info, err := e.Info(); err == nil && info.ModTime().After(newest) {
			newest = info.ModTime()
		}
	}
	return diskspace.Window{Candidates: []diskspace.Candidate{{Time: newest}}}
}

func (c *captureMirrors) Remove(diskspace.Candidate) (int64, string) {
	release, skip := c.store.Idle()
	if skip != "" {
		return 0, skip
	}
	defer release()
	// A rename detaches the old tree at once; the new empty directory comes
	// before the deletion, which can fail. The old tree of an interrupted
	// Remove goes first, and its bytes count.
	old := c.dir + ".old"
	bytes := diskspace.Allocated(old)
	if err := os.RemoveAll(old); err != nil {
		return 0, "remove_failed"
	}
	if _, err := os.Lstat(c.dir); os.IsNotExist(err) {
		return bytes, ""
	}
	bytes += diskspace.Allocated(c.dir)
	if err := os.Rename(c.dir, old); err != nil {
		return 0, "remove_failed"
	}
	if err := os.Mkdir(c.dir, 0700); err != nil {
		return 0, "remove_failed"
	}
	if err := os.RemoveAll(old); err != nil {
		return 0, "remove_failed"
	}
	return bytes, ""
}

// Idle holds the store lock while no preparation is active, so no capture
// starts until the release. It returns the release, or the reason why the
// store is not idle.
func (s *Store) Idle() (release func(), skip string) {
	held, err := s.lockStore()
	if err != nil {
		return nil, "preparations_unavailable"
	}
	active, err := s.Active()
	if err != nil || len(active) > 0 {
		held.Close()
		if err != nil {
			return nil, "preparations_unavailable"
		}
		return nil, "preparation_running"
	}
	return func() { held.Close() }, ""
}

// PruneReuse drops the reuse entries whose source object is gone, under the
// store lock. A lookup checks the object too; this keeps the directory
// small after source expiry.
func (s *Store) PruneReuse() error {
	held, err := s.lockStore()
	if err != nil {
		return err
	}
	defer held.Close()
	dir := filepath.Join(s.root, "reuse")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		var entry reuseEntry
		b, err := readRegular(path, MaxResultBytes)
		if err != nil || json.Unmarshal(b, &entry) != nil {
			_ = os.Remove(path)
			continue
		}
		info, err := os.Lstat(filepath.Join(s.config.Sources, entry.Result.SourceSHA256))
		if errors.Is(err, fs.ErrNotExist) || (err == nil && (!info.Mode().IsRegular() || info.Size() != entry.Result.SourceBytes)) {
			_ = os.Remove(path)
		}
	}
	return nil
}
