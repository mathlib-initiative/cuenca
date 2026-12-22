package preparation

import (
	"errors"
	"os"
	"path/filepath"
)

var errDiverged = errors.New("offline preparation produced different sources for the same inputs")

// Keep the first digest independently of the evictable source and reuse
// entry. A hard link installs the complete record once, even if two cold
// preparations of the same input finish together. Staging is host-owned.
func (s *Store) checkDerived(record Record, staging, digest string) error {
	_, index := s.identity(record)
	dir := filepath.Join(s.root, "digests")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	path := filepath.Join(dir, filepath.Base(index)+".sha256")
	tmp := filepath.Join(staging, "derived.sha256")
	if err := writeFile(tmp, []byte(digest)); err != nil {
		return err
	}
	if err := os.Link(tmp, path); err == nil {
		return syncDir(dir)
	} else if !errors.Is(err, os.ErrExist) {
		return err
	}
	old, err := readRegular(path, 64)
	if err != nil {
		return err
	}
	if string(old) != digest {
		if err := mark(path + ".failed"); err != nil {
			return err
		}
		return errDiverged
	}
	if exists(path + ".failed") {
		return errDiverged
	}
	return nil
}

func (s *Store) diverged(index string) bool {
	return exists(filepath.Join(s.root, "digests", filepath.Base(index)+".sha256.failed"))
}
