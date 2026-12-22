//go:build !linux

package workspace

import "github.com/mathlib-initiative/cuenca/go/internal/btrfs"

func isSubvolume(path string) bool           { return btrfs.IsSubvolume(path) }
func createSubvolume(path string) error      { return btrfs.Create(path) }
func destroySubvolume(path string) error     { return btrfs.Destroy(path) }
func onSubvolumeFilesystem(path string) bool { return btrfs.Supported(path) }
