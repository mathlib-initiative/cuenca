package cacheservice

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// LockState takes the state directory's lock without waiting. The service
// holds it while it runs, so only one service process uses a state directory.
func LockState(state string) (func(), error) {
	if err := os.MkdirAll(state, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(state, "lock"), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another cache service process holds %s", state)
	}
	return func() { f.Close() }, nil
}
