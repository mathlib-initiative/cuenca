package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/diskspace"
)

// StaleAge is the age of a record after which a workspace that is neither
// ready nor released counts as stale: a crash stopped its preparation or
// its release.
const StaleAge = 24 * time.Hour

// errReleased: a preparation names a handle that a release retired.
var errReleased = errors.New("workspace handle has been released; use a new build")

// lockUse takes the use lock of the workspace dir exclusively, without
// waiting, and creates it with create. The lock file must still be the one
// of dir: a lock on a file that a removal or a retirement moved away owns
// nothing.
func lockUse(dir string, create bool) (*os.File, error) {
	lock, err := buildcontext.Lock(filepath.Join(dir, "use.lock"), true, create)
	if err != nil {
		return nil, err
	}
	held, err := lock.Stat()
	if err == nil {
		var now os.FileInfo
		if now, err = os.Lstat(filepath.Join(dir, "use.lock")); err == nil && !os.SameFile(held, now) {
			err = fmt.Errorf("the use lock of %s was replaced", dir)
		}
	}
	if err != nil {
		finishMutation(lock)
		return nil, err
	}
	return lock, nil
}

// retire moves a released workspace from the active inventory to
// released/<handle>. The caller holds its use lock exclusively. The record
// there keeps the handle from a new preparation until ExpireReleased
// removes it.
func (p *Local) retire(dir string) error {
	if filepath.Dir(dir) != p.root {
		return nil
	}
	released := filepath.Join(p.root, "released")
	if err := os.Mkdir(released, 0700); err != nil && !os.IsExist(err) {
		return err
	}
	if err := os.Rename(dir, filepath.Join(released, filepath.Base(dir))); err != nil {
		return err
	}
	for _, path := range []string{released, p.root} {
		if err := syncDirectory(path); err != nil {
			return err
		}
	}
	return nil
}

// Expiry is the result of ExpireReleased.
type Expiry struct {
	// Removed counts the released records that went.
	Removed int64
	// Stale counts the stale workspaces (StaleAge). Unreadable counts the
	// entries whose record could not be read, or that could not be removed;
	// they stay, except a directory without a record after StaleAge, which
	// a crash of a preparation left and which goes.
	Stale, Unreadable int64
}

// ExpireReleased removes the released records that are older than
// diskspace.RecordLifetime, in released/ and in the active inventory, and
// counts the stale workspaces. It skips an entry that it cannot read or
// remove, and counts it. An entry of the active inventory goes only under
// its use lock, taken without waiting.
func (p *Local) ExpireReleased(ctx context.Context) (Expiry, error) {
	var result Expiry
	// remove removes dir, under its use lock when locked. A busy workspace
	// stays; one that cannot be removed counts as unreadable.
	remove := func(dir string, locked bool) bool {
		if locked {
			use, err := lockUse(dir, false)
			if err != nil {
				return false
			}
			defer finishMutation(use)
		}
		if os.RemoveAll(dir) != nil {
			result.Unreadable++
			return false
		}
		return true
	}
	retired := filepath.Join(p.root, "released")
	entries, err := os.ReadDir(retired)
	if err != nil && !os.IsNotExist(err) {
		return result, err
	}
	for _, entry := range entries {
		dir := filepath.Join(retired, entry.Name())
		if !buildcontext.DigestValid(entry.Name()) || !entry.IsDir() {
			continue
		}
		// A directory without its record ages by its own time.
		if (old(filepath.Join(dir, "record.json"), diskspace.RecordLifetime) || !exists(filepath.Join(dir, "record.json")) && old(dir, diskspace.RecordLifetime)) &&
			remove(dir, false) {
			result.Removed++
		}
	}
	if entries, err = os.ReadDir(p.root); err != nil {
		return result, err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if !buildcontext.DigestValid(entry.Name()) {
			continue
		}
		dir := filepath.Join(p.root, entry.Name())
		r, err := read(dir)
		switch {
		case errors.Is(err, os.ErrNotExist):
			// A crash between the directory and its first record.
			if old(dir, StaleAge) && remove(dir, true) {
				result.Unreadable++
			}
		case err != nil:
			result.Unreadable++
		case r.State == "released":
			if old(filepath.Join(dir, "record.json"), diskspace.RecordLifetime) && remove(dir, true) {
				result.Removed++
			}
		case r.State != "ready" && old(filepath.Join(dir, "record.json"), StaleAge):
			result.Stale++
		}
	}
	return result, nil
}

// exists reports an entry at path.
func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// old reports a file whose modification is older than age.
func old(path string, age time.Duration) bool {
	info, err := os.Lstat(path)
	return err == nil && time.Since(info.ModTime()) > age
}
