package buildcontext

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

	"github.com/mathlib-initiative/cuenca/go/internal/artifactio"
	"github.com/mathlib-initiative/cuenca/go/internal/lakehash"
	"golang.org/x/sys/unix"
)

// The shared content store is <store>/artifacts: Lake's own artifact
// directory, named by Lake's content hash. Only trusted build code writes
// it. A sandboxed head phase sees it as the lower layer of an overlay; Lake's
// writes land in <store>/builds/<attempt>/upper. After the phase, ingest adds
// to the store a private copy of each upper file whose bytes have the hash in
// its name, without replacing an existing name. Existing store bytes stay in
// place; the store is never copied or scanned.
//
// Lake's hash has 64 bits and is not cryptographic. The check stops accidental
// and naive poisoning; it cannot stop a deliberately constructed collision.
// So a build that does not publish (a patch or a session build) never adds to
// <store>/artifacts. Its artifacts go to a second layer with the same layout,
// <store>/unpublished, under the same store lock. Only such builds see that
// layer, below the published one. The published layer serves one trust domain
// of admitted repositories.

// BuildsDirectoryName is the store directory that holds each sandboxed head
// phase's overlay directories until ingest.
const BuildsDirectoryName = "builds"

// UnpublishedDirectoryName is the subdirectory of a store that holds what the
// builds that do not publish wrote.
const UnpublishedDirectoryName = "unpublished"

// artifactName is Lake's artifact file name (Lake.Config.Artifact): 16
// lowercase hex digits of the content hash and an optional extension. Lake
// writes lowercase hashes; refusing uppercase prevents alias names.
var artifactName = regexp.MustCompile(`^[0-9a-f]{16}(\.[A-Za-z0-9_.-]{1,32})?$`)

// temporaryName matches Lake's interrupted download and atomic-write names
// (.tmp, .part.tmp). Ingest skips them.
func temporaryName(name string) bool {
	return strings.HasSuffix(name, ".tmp")
}

// BuildOverlayDirectory returns <store>/builds/<attemptID>. Its upper
// directory holds the build's new artifacts until ingest moves them.
func BuildOverlayDirectory(store, attemptID string) string {
	return filepath.Join(store, BuildsDirectoryName, attemptID)
}

// IngestStats counts the entries of one upper directory.
type IngestStats struct {
	// Ingested files entered the store, with their total size.
	Ingested int
	Bytes    int64
	// Existing names were in the store already; the first writer wins.
	Existing int
	// Rejected files had another name, could not be read, were too large,
	// or had bytes without the hash in their name.
	Rejected int
	// Ignored entries were not regular files, such as overlay whiteouts, or
	// had a temporary name.
	Ignored int
}

// IngestArtifacts adds to <store>/artifacts, read-only and without replacing
// an existing name, a copy of each regular file directly in upper whose name
// is <hash>[.<ext>] and whose copied bytes have that Lake hash. The caller
// holds the store lock exclusively. The copy makes the result independent of
// any process that may still hold an upper file open: only bytes that were
// hashed in a file that no other process can reach enter the store. An error
// is an I/O failure; the caller then keeps upper for a later attempt. The
// private copies live beside upper, so upper must be in the store's
// filesystem, as BuildOverlayDirectory places it.
//
// Lake stores a text artifact as its normalized bytes, so the byte hash is
// the exact check for text and binary artifacts alike (package lakehash).
func IngestArtifacts(store, upper string) (stats IngestStats, err error) {
	artifacts := filepath.Join(store, "artifacts")
	if err := os.MkdirAll(artifacts, 0700); err != nil {
		return stats, err
	}
	target, err := openDirectory(artifacts)
	if err != nil {
		return stats, err
	}
	defer target.Close()
	// The sandbox can change the mode of its overlay root, which is upper.
	if info, err := os.Lstat(upper); err == nil && info.IsDir() && info.Mode().Perm()&0700 != 0700 {
		if err := os.Chmod(upper, 0700); err != nil {
			return stats, err
		}
	}
	source, err := openDirectory(upper)
	if err != nil {
		return stats, err
	}
	defer source.Close()
	// The private copies wait beside upper, on the store's filesystem and out
	// of the sandbox's view (the overlay shows only upper itself).
	staging, err := os.MkdirTemp(filepath.Dir(upper), "ingest-")
	if err != nil {
		return stats, err
	}
	defer os.RemoveAll(staging)
	stage, err := openDirectory(staging)
	if err != nil {
		return stats, err
	}
	defer stage.Close()
	entries, err := source.ReadDir(-1)
	if err != nil {
		return stats, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || temporaryName(name) {
			stats.Ignored++
			continue
		}
		if !artifactName.MatchString(name) {
			stats.Rejected++
			continue
		}
		// A name in the store needs no hash: it is kept, and the upper copy
		// (for example a copy-up by Lake's chmod) goes with the build directory.
		var st unix.Stat_t
		err := unix.Fstatat(int(target.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW)
		if err == nil {
			stats.Existing++
			continue
		}
		if !errors.Is(err, unix.ENOENT) {
			return stats, err
		}
		outcome, size, err := ingestArtifact(source, stage, target, name)
		switch outcome {
		case ingestDone:
			stats.Ingested++
			stats.Bytes += size
		case ingestExisting:
			stats.Existing++
		default:
			if err == nil {
				stats.Rejected++
			}
		}
		if err != nil {
			return stats, err
		}
	}
	if stats.Ingested > 0 {
		// The new names are durable before the caller removes upper.
		if err := unix.Fsync(int(target.Fd())); err != nil {
			return stats, err
		}
	}
	return stats, nil
}

type ingestOutcome uint8

const (
	ingestRejected ingestOutcome = iota
	ingestExisting
	ingestDone
)

// ingestArtifact copies one upper file into a new file in the private stage,
// hashes the copy and moves the copy into the store without replacing a name.
// The upper inode never enters the store, so no link, extended attribute or
// open descriptor of the sandbox reaches a stored file, and a late write to
// the upper file cannot change bytes that were already hashed. On Btrfs the
// copy is a reflink and moves no data.
func ingestArtifact(source, stage, target *os.File, name string) (ingestOutcome, int64, error) {
	fd, err := unix.Openat(int(source.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	// The sandbox controls names and modes in upper. A link, a vanished name
	// or an unreadable file is its doing, not an I/O failure of the store,
	// and must not keep the build directory forever.
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOENT) || errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) {
		return ingestRejected, 0, nil
	}
	if err != nil {
		return ingestRejected, 0, err
	}
	in := os.NewFile(uintptr(fd), name)
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return ingestRejected, 0, err
	}
	// The size bound is the one for every transferred artifact.
	if !info.Mode().IsRegular() || info.Size() > artifactio.MaxSize {
		return ingestRejected, 0, nil
	}
	fd, err = unix.Openat(int(stage.Fd()), name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return ingestRejected, 0, err
	}
	out := os.NewFile(uintptr(fd), name)
	defer out.Close()
	if err := copyArtifact(out, in); err != nil {
		return ingestRejected, 0, fmt.Errorf("copy %s: %w", name, err)
	}
	copied, err := out.Stat()
	if err != nil {
		return ingestRejected, 0, err
	}
	if copied.Size() > artifactio.MaxSize {
		return ingestRejected, 0, nil
	}
	if _, err := out.Seek(0, io.SeekStart); err != nil {
		return ingestRejected, 0, err
	}
	hash, err := lakehash.Reader(out, copied.Size())
	if err != nil {
		return ingestRejected, 0, fmt.Errorf("hash %s: %w", name, err)
	}
	if lakehash.Hex(hash) != name[:16] {
		return ingestRejected, 0, nil
	}
	if err := out.Chmod(0444); err != nil {
		return ingestRejected, 0, err
	}
	err = renameNoReplace(stage, name, target, name)
	if errors.Is(err, unix.EEXIST) {
		return ingestExisting, 0, nil
	}
	if err != nil {
		return ingestRejected, 0, err
	}
	// The store name must now be the verified copy itself.
	stored, err := os.Lstat(filepath.Join(target.Name(), name))
	if err != nil {
		return ingestRejected, 0, err
	}
	if !stored.Mode().IsRegular() || !os.SameFile(stored, copied) {
		return ingestRejected, 0, fmt.Errorf("stored artifact %s is not the verified copy", name)
	}
	return ingestDone, copied.Size(), nil
}

// copyArtifact fills the empty file out with the bytes of in: a reflink where
// the filesystem has one, otherwise an ordinary copy of at most one byte more
// than the size bound (the caller refuses a larger result).
func copyArtifact(out, in *os.File) error {
	if cloneFile(out, in) == nil {
		return nil
	}
	if err := out.Truncate(0); err != nil {
		return err
	}
	if _, err := out.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if _, err := in.Seek(0, io.SeekStart); err != nil {
		return err
	}
	_, err := io.Copy(out, io.LimitReader(in, artifactio.MaxSize+1))
	return err
}

// linkNoReplace gives the ingest's own private file the target name, which
// fails with EEXIST when the name exists, then drops the private name. The
// source is never a path that the sandbox controls, so link cannot copy a
// symbolic link or an inode of the sandbox into the store.
func linkNoReplace(fromDir *os.File, from string, toDir *os.File, to string) error {
	if err := unix.Linkat(int(fromDir.Fd()), from, int(toDir.Fd()), to, 0); err != nil {
		return err
	}
	return unix.Unlinkat(int(fromDir.Fd()), from, 0)
}

func openDirectory(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

// ErrStoreBusy means that a build holds the store lock. That build
// reclaims ended phases itself before it builds.
var ErrStoreBusy = errors.New("native Lake cache store is in use")

// ReclaimBuilds takes <store>/cuenca.lock without waiting, ingests every
// builds/*/upper of both layers and removes the build directories. The host
// calls it at start-up for each store directory.
func ReclaimBuilds(store string, log io.Writer) error {
	if !cleanAbsolute(store) {
		return fmt.Errorf("native Lake cache store path must be absolute and clean")
	}
	if !slices.ContainsFunc(storeLayers(store), func(layer string) bool {
		_, err := os.Lstat(filepath.Join(layer, BuildsDirectoryName))
		return !errors.Is(err, os.ErrNotExist)
	}) {
		return nil
	}
	lock, err := Lock(filepath.Join(store, "cuenca.lock"), true, true)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return ErrStoreBusy
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	return reclaimBuilds(store, log)
}

// storeLayers returns the published and the unpublished layer of a store.
func storeLayers(store string) []string {
	return []string{store, filepath.Join(store, UnpublishedDirectoryName)}
}

// reclaimBuilds reclaims both layers of a store, each into itself.
func reclaimBuilds(store string, log io.Writer) error {
	var failures []error
	for _, layer := range storeLayers(store) {
		failures = append(failures, reclaimLayer(layer, log))
	}
	return errors.Join(failures...)
}

// reclaimLayer runs with the store lock held exclusively. The lock is held by
// trusted processes for the whole life of a sandboxed phase: the build, and
// through --sync-fd the bwrap launcher and bwrap's namespace init, which closes
// it only when it exits, after Lake or killed together with it. So each
// directory here belongs to an ended phase: a crash, a cancellation, or a
// failed ingest. The kernel kills what remains of that namespace when its init
// exits, but the lock does not prove that this has finished. Ingest does not
// rely on it: it hashes and stores only its own private copy, which no sandbox
// process can reach, so a late write changes at most an upper file. Verified
// artifacts enter the store before the directory is removed. A directory whose
// ingest fails stays, so that no artifact that a pending publication needs is
// lost.
func reclaimLayer(store string, log io.Writer) error {
	builds := filepath.Join(store, BuildsDirectoryName)
	entries, err := os.ReadDir(builds)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var failures []error
	for _, entry := range entries {
		dir := filepath.Join(builds, entry.Name())
		if entry.IsDir() {
			upper := filepath.Join(dir, "upper")
			if info, err := os.Lstat(upper); err == nil && info.IsDir() {
				stats, err := IngestArtifacts(store, upper)
				if err != nil {
					failures = append(failures, fmt.Errorf("reclaim %s: %w", entry.Name(), err))
					continue
				}
				cacheIndexLog(log, "Lake artifact reclaim build=%s ingested=%d existing=%d rejected=%d ignored=%d bytes=%d",
					entry.Name(), stats.Ingested, stats.Existing, stats.Rejected, stats.Ignored, stats.Bytes)
			}
		}
		if err := removeOverlayTree(dir); err != nil {
			failures = append(failures, fmt.Errorf("remove %s: %w", entry.Name(), err))
		}
	}
	return errors.Join(failures...)
}

// removeOverlayTree removes a build directory without following links.
// Overlayfs leaves work/work without permissions, so each directory is made
// accessible to its owner first.
func removeOverlayTree(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		if info.Mode().Perm()&0700 != 0700 {
			if err := os.Chmod(path, 0700); err != nil {
				return err
			}
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := removeOverlayTree(filepath.Join(path, entry.Name())); err != nil {
				return err
			}
		}
	}
	return os.Remove(path)
}

// buildOverlay holds one sandboxed head phase's overlay directories. store is
// the layer that receives the phase's artifacts, and lowers are the artifact
// directories that Lake sees, the upper one last.
type buildOverlay struct {
	store, dir, upper, work string
	lowers                  []string
}

// openBuildOverlay runs with the store lock held. It reclaims what ended
// phases left, then makes this phase's empty upper and work directories.
func openBuildOverlay(cache *CacheProfile, attemptID string, log io.Writer) (*buildOverlay, error) {
	if err := reclaimBuilds(cache.Directory, log); err != nil {
		// A kept directory is retried later; it does not block this build.
		cacheIndexLog(log, "reclaim Lake build directories: %v", err)
	}
	store, lowers := cache.Directory, []string{filepath.Join(cache.Directory, "artifacts")}
	if !cache.sharesWrites() {
		store = filepath.Join(cache.Directory, UnpublishedDirectoryName)
		// A name in both layers has the published bytes.
		lowers = []string{filepath.Join(store, "artifacts"), lowers[0]}
	}
	for _, lower := range lowers {
		if err := os.MkdirAll(lower, 0700); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(filepath.Join(store, BuildsDirectoryName), 0700); err != nil {
		return nil, err
	}
	dir := BuildOverlayDirectory(store, attemptID)
	o := &buildOverlay{store: store, dir: dir, upper: filepath.Join(dir, "upper"), work: filepath.Join(dir, "work"), lowers: lowers}
	if err := os.Mkdir(dir, 0700); err != nil {
		return nil, err
	}
	for _, path := range []string{o.upper, o.work} {
		if err := os.Mkdir(path, 0700); err != nil {
			return nil, errors.Join(err, removeOverlayTree(dir))
		}
	}
	return o, nil
}

// finish runs after the phase's last Lake command, with the store lock still
// held, whatever Lake's result. A settled phase ingests its upper directory
// and removes its build directory. An unsettled phase (a killed launcher or a
// cancellation) leaves the directory: bwrap's namespace init still holds the
// store lock through --sync-fd until the sandbox ends, and the next lock
// holder (another build, host start-up or the evidence route) then
// reclaims it. An ingest failure keeps the
// directory and is joined to Lake's own result, which errors.As still finds.
// Nothing here touches the workspace or the logs, so compiler diagnostics
// survive every outcome.
func (o *buildOverlay) finish(result error, settled bool, log io.Writer) error {
	if !settled {
		cacheIndexLog(log, "Lake artifact ingest left to the next store lock holder: %s", o.dir)
		return result
	}
	started := time.Now()
	stats, err := IngestArtifacts(o.store, o.upper)
	if err != nil {
		return errors.Join(result, fmt.Errorf("ingest Lake artifacts (kept in %s): %w", o.dir, err))
	}
	cacheIndexLog(log, "Lake artifact ingest ingested=%d existing=%d rejected=%d ignored=%d bytes=%d ingest_s=%.3f",
		stats.Ingested, stats.Existing, stats.Rejected, stats.Ignored, stats.Bytes, time.Since(started).Seconds())
	if err := removeOverlayTree(o.dir); err != nil {
		cacheIndexLog(log, "remove Lake build directory: %v", err)
	}
	return result
}
