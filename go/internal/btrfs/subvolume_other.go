//go:build !linux

// Package btrfs provides the subvolume operations used by cuenca.
package btrfs

import "errors"

// Subvolumes exist only on Linux with Btrfs.
var errNotSubvolume = errors.New("not a subvolume")

func IsSubvolume(string) bool        { return false }
func Create(string) error            { return errNotSubvolume }
func Snapshot(string, string) error  { return errNotSubvolume }
func ReadOnly(string) (bool, error)  { return false, errNotSubvolume }
func SetReadOnly(string, bool) error { return errNotSubvolume }
func Destroy(string) error           { return errNotSubvolume }
func Supported(string) bool          { return false }

func Unallocated(string) (uint64, error) { return 0, errNotSubvolume }
