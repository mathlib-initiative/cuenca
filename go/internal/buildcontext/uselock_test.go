package buildcontext

import (
	"path/filepath"
	"testing"
	"time"
)

// A cache user waits for a short holder of the cache lock, such as a window
// of the free-space loop, instead of failing.
func TestLockCacheWaitsForAShortHolder(t *testing.T) {
	dir := t.TempDir()
	held, err := Lock(filepath.Join(dir, "cuenca.lock"), true, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LockCache(t.Context(), dir, 0); err == nil {
		t.Fatal("took a held lock without a wait")
	}
	go func() {
		time.Sleep(200 * time.Millisecond)
		held.Close()
	}()
	lock, err := LockCache(t.Context(), dir, StoreLockWait)
	if err != nil {
		t.Fatal(err)
	}
	lock.Close()
}
