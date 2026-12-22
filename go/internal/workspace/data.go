package workspace

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// createWorkspaceData makes the data directory of a workspace. On Btrfs it
// is a subvolume: the release deletes it with one call, and a head workspace
// can be sealed as a template and start from one with a snapshot
// (template.go). Other filesystems get an ordinary directory.
func createWorkspaceData(path string) error {
	if onSubvolumeFilesystem(filepath.Dir(path)) {
		err := createSubvolume(path)
		if err == nil {
			return os.Chmod(path, 0700)
		}
		if !errors.Is(err, unix.ENOTTY) && !errors.Is(err, unix.EOPNOTSUPP) {
			return err
		}
	}
	return os.Mkdir(path, 0700)
}
