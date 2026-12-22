package buildcontext

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// Acquire holds the workspace's use lock until the caller closes it. Callers pass
// the file to child processes so a surviving command still prevents release.
func Acquire(filename string) (Description, *os.File, error) {
	var raw Description
	f, err := os.Open(filename)
	if err != nil {
		return raw, nil, err
	}
	err = DecodeVersion(io.LimitReader(f, 64<<10), "workspace description "+filename, FlexibleVersion, &raw)
	f.Close()
	if err != nil {
		return raw, nil, err
	}
	if !filepath.IsAbs(raw.UseLock) {
		return raw, nil, fmt.Errorf("absolute use lock file required")
	}
	useLock, err := Lock(raw.UseLock, false, false)
	if err != nil {
		return raw, nil, err
	}
	c, err := Load(filename)
	if err == nil && (c.UseLock != raw.UseLock || c.AttemptID != raw.AttemptID || c.ParticipantID != raw.ParticipantID) {
		err = fmt.Errorf("workspace description changed while acquiring the use lock")
	}
	if err != nil && useLock != nil {
		useLock.Close()
		useLock = nil
	}
	return c, useLock, err
}

// Lock uses an existing regular file unless create is true. Lock files must
// remain at the same path for their entire lifetime, including after release.
func Lock(path string, exclusive, create bool) (*os.File, error) {
	flags := unix.O_RDWR | unix.O_CLOEXEC | unix.O_NOFOLLOW
	if create {
		flags |= unix.O_CREAT
	}
	fd, err := unix.Open(path, flags, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("use lock is not a regular file")
	}
	op := unix.LOCK_SH
	if exclusive {
		op = unix.LOCK_EX
	}
	if err = unix.Flock(fd, op|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("workspace use lock %s is in use: %w", path, err)
	}
	return f, nil
}

// LockWithin is Lock that waits while another holder has the lock, up to
// limit or the end of ctx. A short holder, such as an evidence reclaim of
// the native store, then delays a build instead of failing it.
func LockWithin(ctx context.Context, path string, exclusive, create bool, limit time.Duration) (*os.File, error) {
	deadline := time.Now().Add(limit)
	for {
		f, err := Lock(path, exclusive, create)
		if err == nil || !errors.Is(err, unix.EWOULDBLOCK) || !time.Now().Before(deadline) {
			return f, err
		}
		select {
		case <-ctx.Done():
			return nil, errors.Join(err, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// StoreLockWait bounds the wait for the native store lock.
const StoreLockWait = 2 * time.Minute

// LockCache records use of a cache namespace even on a noatime filesystem.
// Maintenance takes the lock directly and does not refresh this timestamp.
func LockCache(ctx context.Context, directory string, limit time.Duration) (*os.File, error) {
	f, err := LockWithin(ctx, filepath.Join(directory, "cuenca.lock"), true, true, limit)
	if err != nil {
		return nil, err
	}
	if err := unix.Futimes(int(f.Fd()), nil); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
