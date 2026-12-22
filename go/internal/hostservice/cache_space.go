package hostservice

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/diskspace"
	"github.com/mathlib-initiative/cuenca/go/internal/lakemap"
	"golang.org/x/sys/unix"
)

// The cache directories of a host hold files that the host can get again:
// Mathlib archives (artifact-cache/mathlib[-<project>]/<cache key>) and
// native Lake artifacts (the head's shared store native-lake-cache/<cache
// key> and a worker's native cache). Each store, and the Mathlib
// directories of a cache key together, are one source of the free-space
// loop (package diskspace). The files of the builds that do not publish
// (buildcontext.UnpublishedDirectoryName) lie below the same directories,
// under the same locks. A cache source
//
//   - lists the files in windows of WindowNames names, and keeps its
//     listing position in memory, so a later pass continues from there;
//     Btrfs lists a directory in the order of creation;
//   - gives each file its modification time, and counts the allocated
//     bytes of each file that it removes;
//   - takes the directory's own cuenca.lock without waiting, as a build
//     does, and holds it from a window to the end of the removals of its
//     round, which takes less than a second for a window of files; it lists
//     nothing while a build holds the lock. A build holds the lock for its
//     whole run and waits up to buildcontext.StoreLockWait for it;
//   - keeps, and counts, a file with another owner, a mode that group or
//     others can write, or another kind;
//   - keeps every name that is not a cache file name.
//
// The head's store also holds outputs that are not yet published. Its
// source lists nothing while an attempt of its cache key runs, and keeps
// every file that the output map of a retained ended attempt names
// (headGuard). Every build that reads or writes a store holds its lock,
// also through an overlay, so no build reads, writes or names a file of
// the store between a window and its removals. The cache service reads the
// head's store without the lock, but only the outputs that headGuard
// protects.

// WindowNames is the number of names in one window of a cache source.
const WindowNames = 4096

var (
	mathlibArchive = regexp.MustCompile(`^[a-f0-9]{16}\.ltar$`)
	// nativeArtifact is a name of the native store (buildcontext.artifactName):
	// the content hash and an optional extension.
	nativeArtifact = regexp.MustCompile(`^[0-9a-f]{16}(\.[A-Za-z0-9_.-]{1,32})?$`)
	mathlibName    = regexp.MustCompile(`^mathlib(-[a-z0-9][a-z0-9-]{0,63})?$`)
)

// cacheSource is one cache directory as a source of the free-space loop.
type cacheSource struct {
	// dir holds cuenca.lock; entries is its subdirectory with the files
	// ("" for dir itself). pattern matches the names of cache files.
	dir, entries string
	pattern      *regexp.Regexp
	// guard, when set, gives the test of the names that stay, or the
	// reason why the whole directory stays now.
	guard func() (keep func(name string) bool, skip string)

	// lock and files are open descriptors of the lock and of the entries
	// directory, and listing reads the entries from the listing position.
	// They stay open from the first window of a listing to its end or to
	// a skip. A directory that another one replaces during a listing gives
	// no more names; the next listing opens the new one.
	lock, files int
	listing     *os.File
	window      []cacheFile
}

type cacheFile struct {
	name  string
	bytes int64
}

func newCacheSource(dir, entries string, pattern *regexp.Regexp, guard func() (func(string) bool, string)) *cacheSource {
	return &cacheSource{dir: dir, entries: entries, pattern: pattern, guard: guard, lock: -1, files: -1}
}

// close ends the listing.
func (c *cacheSource) close() {
	if c.listing != nil {
		c.listing.Close()
		c.listing = nil
	}
	for _, fd := range []*int{&c.lock, &c.files} {
		if *fd >= 0 {
			unix.Close(*fd)
			*fd = -1
		}
	}
}

// open starts a listing: it opens the directory without following a link,
// its lock and its entries. It returns "" when the directory is open,
// "absent" when it or its lock does not exist, or a skip reason.
func (c *cacheSource) open() string {
	root, err := openTree(c.dir)
	if errors.Is(err, unix.ENOENT) {
		return "absent"
	}
	if err != nil {
		return "cache_unavailable"
	}
	defer unix.Close(root)
	var st unix.Stat_t
	if unix.Fstat(root, &st) != nil || !ownedStat(&st, true) {
		return "unsafe_directory"
	}
	// The cache's own lock, as a build takes it. A missing lock is a cache
	// that nothing initialized yet; it is never created here.
	if c.lock, err = unix.Openat(root, "cuenca.lock", unix.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0); err != nil {
		c.lock = -1
		if errors.Is(err, unix.ENOENT) {
			return "absent"
		}
		return "cache_unavailable"
	}
	if c.files, err = openBelow(root, c.entries); err != nil {
		c.files = -1
		if errors.Is(err, unix.ENOENT) {
			return "absent"
		}
		return "cache_unavailable"
	}
	if unix.Fstat(c.files, &st) != nil || !ownedStat(&st, true) {
		return "unsafe_directory"
	}
	fd, err := unix.Openat(c.files, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return "cache_unavailable"
	}
	c.listing = os.NewFile(uintptr(fd), c.dir)
	return ""
}

// Window lists the next WindowNames names. It takes the lock, and its
// Release gives it back.
func (c *cacheSource) Window() diskspace.Window {
	c.window = c.window[:0]
	if c.listing == nil {
		switch reason := c.open(); reason {
		case "":
		case "absent":
			c.close()
			return diskspace.Window{}
		default:
			c.close()
			return diskspace.Window{Skip: reason}
		}
	}
	if unix.Flock(c.lock, unix.LOCK_EX|unix.LOCK_NB) != nil {
		c.close()
		return diskspace.Window{Skip: "store_busy"}
	}
	skip := func(reason string) diskspace.Window {
		c.close()
		c.window = c.window[:0]
		return diskspace.Window{Skip: reason}
	}
	keep := func(string) bool { return false }
	if c.guard != nil {
		var reason string
		if keep, reason = c.guard(); reason != "" {
			return skip(reason)
		}
	}
	// Fewer names than asked for are the end of the listing.
	names, err := c.listing.Readdirnames(WindowNames)
	if err != nil && !errors.Is(err, io.EOF) {
		return skip("cache_unavailable")
	}
	w := diskspace.Window{More: err == nil && len(names) == WindowNames}
	lock := c.lock
	w.Release = func() {
		unix.Flock(lock, unix.LOCK_UN)
		if !w.More {
			c.close()
		}
	}
	for _, name := range names {
		if !c.pattern.MatchString(name) {
			continue
		}
		var st unix.Stat_t
		if err := unix.Fstatat(c.files, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			continue
		}
		// A file with another owner, a mode that others can write, or another
		// kind stays, and so does a file that the guard protects.
		if !ownedStat(&st, false) || keep(name) {
			w.Kept++
			continue
		}
		w.Candidates = append(w.Candidates, diskspace.Candidate{Time: time.Unix(0, st.Mtim.Nano()), Ref: len(c.window)})
		c.window = append(c.window, cacheFile{name, st.Blocks * 512})
	}
	return w
}

// Remove removes one file of the last window. The window holds the lock,
// and every writer of a store holds it, so the file is the file of the
// window.
func (c *cacheSource) Remove(candidate diskspace.Candidate) (int64, string) {
	f := c.window[candidate.Ref]
	if err := unix.Unlinkat(c.files, f.name, 0); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return 0, ""
		}
		return 0, "unlink_failed"
	}
	return f.bytes, ""
}

// storeSources gives the sources of one store: the directory of the builds
// that do not publish, when there is one, and then the entries directory. No
// publication reads the files of the first, so they go first and guard covers
// only the second.
func storeSources(dir, entries string, pattern *regexp.Regexp, guard func() (func(string) bool, string)) []*cacheSource {
	var sources []*cacheSource
	unpublished := filepath.Join(buildcontext.UnpublishedDirectoryName, entries)
	if _, err := os.Lstat(filepath.Join(dir, unpublished)); err == nil {
		sources = append(sources, newCacheSource(dir, unpublished, pattern, nil))
	}
	return append(sources, newCacheSource(dir, entries, pattern, guard))
}

// sourceList is several cache directories as one source: the two directories
// of the head's store, which share one lock, or the Mathlib archive
// directories of one cache key, state/artifact-cache/mathlib[-<project>]/<key>.
// It finds the directories at the start of each listing, so the directory of a
// new project takes part without a restart, and lists them one after another.
// A skip of one directory skips the source for the rest of the pass; the
// next pass goes on with the next directory.
type sourceList struct {
	// find gives the sources of the directories that exist now. A source
	// that the last listing had stays, with its listing position.
	find          func() []*cacheSource
	known         map[string]*cacheSource
	queue         []*cacheSource
	current, last *cacheSource
}

func (m *sourceList) Window() diskspace.Window {
	if m.current == nil {
		if len(m.queue) == 0 {
			known := map[string]*cacheSource{}
			for _, c := range m.find() {
				path := filepath.Join(c.dir, c.entries)
				if m.known[path] != nil {
					c = m.known[path]
				}
				known[path] = c
				m.queue = append(m.queue, c)
			}
			m.known = known
			if len(m.queue) == 0 {
				return diskspace.Window{}
			}
		}
		m.current, m.queue = m.queue[0], m.queue[1:]
	}
	m.last = m.current
	w := m.current.Window()
	if !w.More || w.Skip != "" {
		m.current = nil
	}
	w.More = w.More || w.Skip == "" && len(m.queue) > 0
	return w
}

func (m *sourceList) Remove(c diskspace.Candidate) (int64, string) { return m.last.Remove(c) }

// mathlibSources finds the Mathlib archive directories that glob matches.
func mathlibSources(glob string) (sources []*cacheSource) {
	found, _ := filepath.Glob(glob)
	for _, dir := range found {
		if mathlibName.MatchString(filepath.Base(filepath.Dir(dir))) {
			sources = append(sources, storeSources(dir, "", mathlibArchive, nil)...)
		}
	}
	return sources
}

// headGuard protects the outputs of a head's store that a retained attempt
// of its cache key may still publish. While an attempt of the key runs, its
// outputs are not yet named, so the whole store stays. An ended attempt
// names its outputs in its output map; the controller keeps its record
// until the publication of these outputs, and the cache service reads them
// from the store. A file of the store can be older than the attempt (Lake
// restored it, or an earlier build added the same name), so the names, not
// the times, protect the files.
//
// The guard reads the records again only when the names of the records
// changed (an accept or a release) or an attempt that ran has its end mark.
// It keeps the names of each ended attempt in order.
type headGuard struct {
	attempts *attempt.Store
	key      string
	// read is true when records, running, skip and names hold the last
	// read.
	read    bool
	records []string
	running []string
	skip    string
	names   map[string][]string
}

func (g *headGuard) unchanged() bool {
	if !g.read {
		return false
	}
	records, err := g.attempts.Names()
	if err != nil || !slices.Equal(records, g.records) {
		return false
	}
	return !slices.ContainsFunc(g.running, g.attempts.EndMarked)
}

func (g *headGuard) keep() (func(string) bool, string) {
	if !g.unchanged() {
		g.load()
	}
	return g.protects, g.skip
}

func (g *headGuard) protects(name string) bool {
	for _, list := range g.names {
		if _, found := slices.BinarySearch(list, name); found {
			return true
		}
	}
	return false
}

// load reads the records of the key and the output maps of new ended
// attempts. A failed read keeps the store whole and reads again next time.
func (g *headGuard) load() {
	g.read, g.running, g.skip = false, nil, ""
	records, err := g.attempts.Names()
	if err != nil {
		g.skip = "attempt_records_unreadable"
		return
	}
	retained, err := g.attempts.Retained(g.key)
	if err != nil {
		g.skip = "attempt_records_unreadable"
		return
	}
	names := map[string][]string{}
	for _, r := range retained {
		if !r.Ended {
			g.running = append(g.running, r.Name)
			g.skip = "attempt_running"
			continue
		}
		list, ok := g.names[r.Name]
		if !ok {
			if list, err = g.outputs(r.Name); err != nil {
				g.skip = "attempt_outputs_unreadable"
				return
			}
		}
		names[r.Name] = list
	}
	g.read, g.records, g.names = true, records, names
}

// outputs reads the sorted artifact names of the output map of an ended
// attempt. An attempt without a map has nothing to publish.
func (g *headGuard) outputs(name string) ([]string, error) {
	f, _, err := g.attempts.OpenCacheFile(name, "outputs")
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, attempt.ErrUnknown) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	m, err := lakemap.Read(f, lakemap.MaxBytes)
	if err != nil {
		return nil, err
	}
	return m.ArtifactNames()
}

// Stores are the directories of the stores of one cache key on a host. The
// last part of each is the cache key.
type Stores struct {
	// Head is the head's shared native store; empty on a host that is not a
	// head.
	Head string
	// WorkerNative is the worker's native cache, Outbox the cache outbox and
	// InputCache the worker input cache.
	WorkerNative, Outbox, InputCache string
	// Mathlib is the glob pattern of the Mathlib archive directories,
	// state/artifact-cache/mathlib[-<project>]/<key> (MathlibGlob).
	Mathlib string
}

// MathlibGlob matches the Mathlib archive directories of a cache key below
// state, the parent of the host service's state.
func MathlibGlob(state, key string) string {
	return filepath.Join(state, "artifact-cache", "mathlib*", key)
}

// CacheTasks makes the tasks of the free-space loop for the cache stores of
// one cache key: the head's store when there is one, the worker's native
// cache, and the Mathlib directories.
func CacheTasks(key string, stores Stores, attempts *attempt.Store) []diskspace.Task {
	var tasks []diskspace.Task
	if stores.Head != "" {
		guard := (&headGuard{attempts: attempts, key: key}).keep
		tasks = append(tasks, diskspace.Task{Name: "head-native/" + key, Source: &sourceList{find: func() []*cacheSource {
			return storeSources(stores.Head, "artifacts", nativeArtifact, guard)
		}}})
	}
	return append(tasks,
		diskspace.Task{Name: "worker-native/" + key, Source: newCacheSource(stores.WorkerNative, "artifacts", nativeArtifact, nil)},
		diskspace.Task{Name: "mathlib/" + key, Source: &sourceList{find: func() []*cacheSource { return mathlibSources(stores.Mathlib) }}})
}

func cleanAbsolutePath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && path != "/"
}

// ownedStat requires this user, no group or other write, and the kind.
func ownedStat(st *unix.Stat_t, directory bool) bool {
	kind := uint32(unix.S_IFREG)
	if directory {
		kind = unix.S_IFDIR
	}
	return int(st.Uid) == os.Geteuid() && st.Mode&0o022 == 0 && uint32(st.Mode)&unix.S_IFMT == kind
}

// openTree opens an absolute clean directory path without following a link
// in any component.
func openTree(path string) (int, error) {
	if !cleanAbsolutePath(path) {
		return -1, fmt.Errorf("cache path must be absolute and clean")
	}
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	defer unix.Close(fd)
	return openBelow(fd, path[1:])
}

// openBelow opens the directory path below the open directory root without
// following a link in any component. The empty path is root itself.
func openBelow(root int, path string) (int, error) {
	fd, err := unix.Openat(root, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil || path == "" {
		return fd, err
	}
	for part := range strings.SplitSeq(path, "/") {
		next, err := unix.Openat(fd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		unix.Close(fd)
		if err != nil {
			return -1, err
		}
		fd = next
	}
	return fd, nil
}
