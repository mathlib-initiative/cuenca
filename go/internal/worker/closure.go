package worker

import (
	"fmt"
	"os"
	"sync"

	"github.com/mathlib-initiative/cuenca/go/internal/closure"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

// closureCache holds the closure caches and the path caches of one Server,
// keyed by the head roots of a build.
type closureCache struct {
	mu         sync.Mutex
	caches     map[string]*closure.Cache // by head roots
	pathCaches map[string]*positiveCache // by head roots
}

// positiveCache remembers the worker paths that exist, so that Precheck does
// not stat them again. Run forgets the paths of its outputs.
type positiveCache struct {
	mu     sync.Mutex
	paths  map[string]bool        // worker paths known to exist
	statFn func(path string) bool // tests can replace it; default: os.Stat
}

// newPositiveCache returns an empty cache. A nil statFn means the default,
// which accepts a non-empty file.
func newPositiveCache(statFn func(string) bool) *positiveCache {
	if statFn == nil {
		// Default: use os.Stat to check existence.
		statFn = func(path string) bool {
			info, err := os.Stat(path)
			return err == nil && info.Size() > 0 && !info.IsDir()
		}
	}
	return &positiveCache{
		paths:  make(map[string]bool),
		statFn: statFn,
	}
}

// has reports whether the path is present. A path known to be present is not
// stat'ed again; an absent path is stat'ed on every call, because the stub or
// a peer fetch can create it at any time.
func (pc *positiveCache) has(path string) bool {
	pc.mu.Lock()
	if pc.paths[path] {
		pc.mu.Unlock()
		return true
	}
	pc.mu.Unlock()

	if !pc.statFn(path) {
		return false
	}
	pc.mu.Lock()
	pc.paths[path] = true
	pc.mu.Unlock()
	return true
}

// forget removes a path, so the next has call stats it again.
func (pc *positiveCache) forget(path string) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	delete(pc.paths, path)
}

// record marks a path as present.
func (pc *positiveCache) record(path string) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	pc.paths[path] = true
}

// forgetAll removes every path.
func (pc *positiveCache) forgetAll() {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	pc.paths = make(map[string]bool)
}

// newClosureCache returns an empty closure cache manager.
func newClosureCache() *closureCache {
	return &closureCache{
		caches:     make(map[string]*closure.Cache),
		pathCaches: make(map[string]*positiveCache),
	}
}

// getOrCreateCache returns the closure.Cache of a build, keyed by its head
// roots. A new cache loads nodes from the worker's filesystem.
func (cc *closureCache) getOrCreateCache(headRoots *pb.HeadRoots, s *Server) *closure.Cache {
	// Generate a key from head roots.
	key := fmt.Sprintf("%s|%s|%s|%s",
		headRoots.Workspace, headRoots.LakeHome,
		headRoots.Toolchain, headRoots.ToolchainRoot)

	cc.mu.Lock()
	defer cc.mu.Unlock()

	if c, ok := cc.caches[key]; ok {
		return c
	}

	// Create a new cache with a loader that reads from the worker filesystem.
	tr := s.translatorFor(headRoots)
	loader := func(workerPath string) ([]byte, error) {
		return s.readArtifact(workerPath)
	}
	c := closure.NewCache(tr, headRoots.LakeHome, loader)
	if s.cfg.Slots > closure.DefaultExpansionCapacity {
		c.SetExpansionCapacity(s.cfg.Slots)
	}
	cc.caches[key] = c

	return c
}

// getOrCreatePathCache returns the positive path cache of a build, keyed by
// its head roots.
func (cc *closureCache) getOrCreatePathCache(headRoots *pb.HeadRoots, statFn func(string) bool) *positiveCache {
	// Generate the same key as for the closure cache.
	key := fmt.Sprintf("%s|%s|%s|%s",
		headRoots.Workspace, headRoots.LakeHome,
		headRoots.Toolchain, headRoots.ToolchainRoot)

	cc.mu.Lock()
	defer cc.mu.Unlock()

	if pc, ok := cc.pathCaches[key]; ok {
		return pc
	}

	pc := newPositiveCache(statFn)
	cc.pathCaches[key] = pc

	return pc
}

// pathCache tests inputs in the host filesystem while retaining sandbox paths
// as cache keys and in setup content.
func (s *Server) pathCache(roots *pb.HeadRoots) *positiveCache {
	return s.closureCacheMgr.getOrCreatePathCache(roots, func(path string) bool {
		info, err := os.Stat(s.hostPath(path))
		return err == nil && info.Size() > 0 && !info.IsDir()
	})
}
