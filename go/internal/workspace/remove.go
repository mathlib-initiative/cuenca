package workspace

import (
	"io/fs"
	"os"
	"path/filepath"
)

// removeTree removes path and everything below it. Each subvolume below path
// is deleted with one call, however many files it holds; the rest is deleted
// file by file. A subvolume that this call cannot delete (the filesystem is
// mounted without user_subvol_rm_allowed, or the subvolume holds another one)
// is emptied file by file like a directory.
func removeTree(path string) error {
	if !onSubvolumeFilesystem(path) {
		return os.RemoveAll(path)
	}
	// Errors of the walk are left to RemoveAll, which reports what remains.
	filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() || !isSubvolume(p) {
			return nil
		}
		if destroySubvolume(p) == nil {
			return filepath.SkipDir
		}
		return nil
	})
	return os.RemoveAll(path)
}
