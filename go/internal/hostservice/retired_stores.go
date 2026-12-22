package hostservice

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/cacheprofiles"
	"github.com/mathlib-initiative/cuenca/go/internal/diskspace"
	"golang.org/x/sys/unix"
)

// retireStores removes the stores that no rule keeps, each minute and
// whatever the free space:
//
//   - every store of a cache key that left the toolchain table, once no
//     attempt of that key is retained (a publication of the key waits for
//     nothing more on this host);
//   - on a head (CacheProfiles), the project index of the shared store of
//     a project without an installed profile, and every Mathlib directory
//     of a live key that no installed profile names, the default
//     mathlib/<key> included.
//
// It holds the store's own cuenca.lock without waiting, as the free-space
// loop does, and skips a store while a build holds it. This service gives
// no worker, attempt or publisher operation a key outside its table.
func (s *Service) retireStores() diskspace.Run {
	run := diskspace.Run{Start: s.now()}
	// remove removes dirs under the lock of the store store.
	remove := func(store string, dirs ...string) {
		lock, skip, err := lockStore(store)
		if skip != "" || err != nil {
			run.Skip, run.Err = skip, errors.Join(run.Err, err)
			return
		}
		if lock != nil {
			defer lock.Close()
		}
		for _, dir := range dirs {
			if err := os.RemoveAll(dir); err != nil {
				run.Err = errors.Join(run.Err, err)
				continue
			}
			run.Removed++
		}
	}
	// The parents of the stores of the live keys hold the stores of every
	// key; an empty table names no parent.
	live, patterns := map[string]bool{}, map[string]bool{}
	for _, entry := range s.Info.Toolchains {
		live[entry.CacheKey] = true
		for _, store := range s.StoresOf(entry.CacheKey).all() {
			patterns[filepath.Dir(store)] = true
		}
	}
	retired := map[string][]string{}
	for pattern := range patterns {
		parents, _ := filepath.Glob(pattern)
		for _, parent := range parents {
			entries, err := os.ReadDir(parent)
			if err != nil && !os.IsNotExist(err) {
				run.Err = errors.Join(run.Err, err)
			}
			for _, e := range entries {
				if e.IsDir() && buildcontext.CacheKeyValid(e.Name()) && !live[e.Name()] {
					retired[e.Name()] = append(retired[e.Name()], filepath.Join(parent, e.Name()))
				}
			}
		}
	}
	for key, dirs := range retired {
		if s.Attempts != nil {
			if attempts, err := s.Attempts.Retained(key); err != nil || len(attempts) > 0 {
				run.Skip, run.Err = "attempt_retained", errors.Join(run.Err, err)
				continue
			}
		}
		for _, dir := range dirs {
			remove(dir, dir)
		}
	}
	if s.CacheProfiles == "" {
		return run
	}
	for key := range live {
		profiles, err := cacheprofiles.Projects(filepath.Join(s.CacheProfiles, key))
		if err != nil {
			// A catalog that cannot be read keeps every project store.
			run.Err = errors.Join(run.Err, err)
			continue
		}
		named := map[string]bool{}
		for _, p := range profiles {
			named[p.MathlibCacheDirectory] = true
		}
		for _, store := range cacheprofiles.Stores(profiles) {
			entries, _ := os.ReadDir(filepath.Join(store, "projects"))
			var gone []string
			for _, e := range entries {
				if e.IsDir() && !strings.HasPrefix(e.Name(), ".") && profiles[e.Name()] == nil {
					gone = append(gone, filepath.Join(store, "projects", e.Name()))
				}
			}
			if len(gone) > 0 {
				remove(store, gone...)
			}
		}
		dirs, _ := filepath.Glob(s.StoresOf(key).Mathlib)
		for _, dir := range dirs {
			if mathlibName.MatchString(filepath.Base(filepath.Dir(dir))) && !named[dir] {
				remove(dir, dir)
			}
		}
	}
	return run
}

// all gives the store directories and patterns that are set.
func (st Stores) all() []string {
	return slices.DeleteFunc([]string{st.Head, st.WorkerNative, st.Outbox, st.InputCache, st.Mathlib}, func(s string) bool { return s == "" })
}

// lockStore takes the cuenca.lock of a store without waiting. A store
// without a lock file has no user and gives a nil lock; a lock that a build
// holds gives the skip store_busy.
func lockStore(dir string) (*os.File, string, error) {
	lock, err := buildcontext.Lock(filepath.Join(dir, "cuenca.lock"), true, false)
	switch {
	case errors.Is(err, unix.EWOULDBLOCK):
		return nil, "store_busy", nil
	case errors.Is(err, os.ErrNotExist):
		return nil, "", nil
	}
	return lock, "", err
}
