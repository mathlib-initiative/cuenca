// Package btrfs provides the subvolume operations used by cuenca.
package btrfs

import (
	"fmt"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Btrfs subvolumes give a build directory a private copy in constant time. A
// snapshot shares every file with its source and costs one call; a clone file
// by file costs one call for each file. All calls below work for the owner of
// the subvolume without a capability. Deletion by the owner needs the mount
// option user_subvol_rm_allowed.

const (
	btrfsSuperMagic   = 0x9123683e
	btrfsRootInode    = 256 // BTRFS_FIRST_FREE_OBJECTID: the root directory of every subvolume
	btrfsSubvolRdonly = 1 << 1

	// The first three are _IOW(0x94, n, 4096 bytes). GETFLAGS is
	// _IOR(0x94, n, __u64) and SETFLAGS is _IOW(0x94, n, __u64).
	btrfsIocSnapDestroy    = 0x5000940f
	btrfsIocSnapCreateV2   = 0x50009417
	btrfsIocSubvolCreateV2 = 0x50009418
	btrfsIocSubvolGetflags = 0x80089419
	btrfsIocSubvolSetflags = 0x4008941a
)

// struct btrfs_ioctl_vol_args_v2
type btrfsVolArgsV2 struct {
	fd      int64
	transid uint64
	flags   uint64
	unused  [4]uint64
	name    [4040]byte
}

// struct btrfs_ioctl_vol_args
type btrfsVolArgs struct {
	fd   int64
	name [4088]byte
}

func ioctlPointer(fd int, spec uintptr, arg unsafe.Pointer) error {
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), spec, uintptr(arg)); errno != 0 {
		return errno
	}
	return nil
}

// IsSubvolume reports whether path is the root directory of a Btrfs subvolume.
func IsSubvolume(path string) bool {
	var st unix.Stat_t
	if unix.Lstat(path, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Ino != btrfsRootInode {
		return false
	}
	var fs unix.Statfs_t
	return unix.Statfs(path, &fs) == nil && uint32(fs.Type) == btrfsSuperMagic
}

// inParent opens the directory that holds path and checks the last name.
func inParent(path string) (*os.File, string, error) {
	name := filepath.Base(path)
	if name == "." || name == ".." || name == string(filepath.Separator) {
		return nil, "", fmt.Errorf("invalid subvolume path: %s", path)
	}
	parent, err := os.Open(filepath.Dir(path))
	return parent, name, err
}

// Create makes path an empty subvolume. The path must not exist.
func Create(path string) error {
	parent, name, err := inParent(path)
	if err != nil {
		return err
	}
	defer parent.Close()
	var args btrfsVolArgsV2
	if len(name) >= len(args.name) {
		return unix.ENAMETOOLONG
	}
	copy(args.name[:], name)
	if err := ioctlPointer(int(parent.Fd()), btrfsIocSubvolCreateV2, unsafe.Pointer(&args)); err != nil {
		return fmt.Errorf("create subvolume %s: %w", path, err)
	}
	return nil
}

// Snapshot makes dst a writable snapshot of the subvolume src. The
// path dst must not exist. Directories and files keep their modes and times.
func Snapshot(src, dst string) error {
	source, err := os.Open(src)
	if err != nil {
		return err
	}
	defer source.Close()
	parent, name, err := inParent(dst)
	if err != nil {
		return err
	}
	defer parent.Close()
	args := btrfsVolArgsV2{fd: int64(source.Fd())}
	if len(name) >= len(args.name) {
		return unix.ENAMETOOLONG
	}
	copy(args.name[:], name)
	if err := ioctlPointer(int(parent.Fd()), btrfsIocSnapCreateV2, unsafe.Pointer(&args)); err != nil {
		return fmt.Errorf("snapshot %s: %w", src, err)
	}
	return nil
}

func getFlags(dir *os.File) (uint64, error) {
	var flags uint64
	if err := ioctlPointer(int(dir.Fd()), btrfsIocSubvolGetflags, unsafe.Pointer(&flags)); err != nil {
		return 0, fmt.Errorf("subvolume flags of %s: %w", dir.Name(), err)
	}
	return flags, nil
}

// ReadOnly reports whether the subvolume at path has its read-only flag set.
func ReadOnly(path string) (bool, error) {
	dir, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer dir.Close()
	flags, err := getFlags(dir)
	return flags&btrfsSubvolRdonly != 0, err
}

// SetReadOnly sets or clears the read-only flag of the subvolume.
func SetReadOnly(path string, readOnly bool) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	flags, err := getFlags(dir)
	if err != nil {
		return err
	}
	want := flags &^ btrfsSubvolRdonly
	if readOnly {
		want |= btrfsSubvolRdonly
	}
	if want == flags {
		return nil
	}
	if err := ioctlPointer(int(dir.Fd()), btrfsIocSubvolSetflags, unsafe.Pointer(&want)); err != nil {
		return fmt.Errorf("subvolume flags of %s: %w", path, err)
	}
	return nil
}

// Destroy deletes the subvolume and everything in it with one call.
// The filesystem frees the space later. A read-only subvolume is made
// writable first, because the owner cannot delete it otherwise.
func Destroy(path string) error {
	if err := SetReadOnly(path, false); err != nil {
		return err
	}
	parent, name, err := inParent(path)
	if err != nil {
		return err
	}
	defer parent.Close()
	var args btrfsVolArgs
	if len(name) >= len(args.name) {
		return unix.ENAMETOOLONG
	}
	copy(args.name[:], name)
	if err := ioctlPointer(int(parent.Fd()), btrfsIocSnapDestroy, unsafe.Pointer(&args)); err != nil {
		return fmt.Errorf("delete subvolume %s: %w", path, err)
	}
	return nil
}

// Supported reports whether path is on a filesystem that can hold
// subvolumes. A path that does not exist is on none.
func Supported(path string) bool {
	var fs unix.Statfs_t
	return unix.Statfs(path, &fs) == nil && uint32(fs.Type) == btrfsSuperMagic
}

const (
	// _IOR(0x94, 31, struct btrfs_ioctl_fs_info_args) and
	// _IOWR(0x94, 30, struct btrfs_ioctl_dev_info_args).
	btrfsIocFsInfo  = 0x8400941f
	btrfsIocDevInfo = 0xd000941e
)

// struct btrfs_ioctl_fs_info_args (1024 bytes)
type btrfsFsInfoArgs struct {
	maxID      uint64
	numDevices uint64
	rest       [1008]byte
}

// struct btrfs_ioctl_dev_info_args (4096 bytes)
type btrfsDevInfoArgs struct {
	devid      uint64
	uuid       [16]byte
	bytesUsed  uint64
	totalBytes uint64
	rest       [4056]byte
}

// Unallocated returns the bytes of the filesystem's devices that no chunk
// holds yet ("Device unallocated" of btrfs filesystem usage). Metadata can
// grow only into this space, so a filesystem with free data space and no
// unallocated space can still fail to create files. The calls need no
// capability.
func Unallocated(path string) (uint64, error) {
	dir, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer dir.Close()
	var info btrfsFsInfoArgs
	if err := ioctlPointer(int(dir.Fd()), btrfsIocFsInfo, unsafe.Pointer(&info)); err != nil {
		return 0, fmt.Errorf("filesystem information of %s: %w", path, err)
	}
	var unallocated, found uint64
	for id := uint64(1); id <= info.maxID && found < info.numDevices; id++ {
		device := btrfsDevInfoArgs{devid: id}
		err := ioctlPointer(int(dir.Fd()), btrfsIocDevInfo, unsafe.Pointer(&device))
		if err == unix.ENODEV {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("device %d of %s: %w", id, path, err)
		}
		found++
		if device.totalBytes > device.bytesUsed {
			unallocated += device.totalBytes - device.bytesUsed
		}
	}
	return unallocated, nil
}
