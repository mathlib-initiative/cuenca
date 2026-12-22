package inputcache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/artifactio"
	"golang.org/x/sys/unix"
)

const incoming = ".incoming"

// Open initializes a cache directory. All users of a directory must agree on
// its byte and entry limits. Zero limits disable caching.
func Open(dir string, limits Limits) (*Store, error) {
	if limits.MaxBytes < 0 || limits.MaxEntries < 0 {
		return nil, fmt.Errorf("negative input cache limit")
	}
	if limits.MaxBytes == 0 || limits.MaxEntries == 0 {
		return nil, nil
	}
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("input cache directory must be absolute")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	// Keep room for a maximum-size input in each shard when the total
	// budget permits it. Small stores use one shard for their whole budget.
	shards := min(int64(64), max(1, int64(limits.MaxEntries/1024)), max(1, limits.MaxBytes/artifactio.MaxSize))
	s := &Store{root: dir, limits: limits, shards: int(shards)}
	if err := s.checkLayout(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) checkLayout() error {
	lock, err := os.OpenFile(filepath.Join(s.root, ".layout.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	want, err := json.Marshal(struct {
		Version, Shards, Entries int
		Bytes                    int64
	}{1, s.shards, s.limits.MaxEntries, s.limits.MaxBytes})
	if err != nil {
		return err
	}
	path := filepath.Join(s.root, "layout.json")
	actual, err := os.ReadFile(path)
	if err == nil {
		if !bytes.Equal(actual, want) {
			return fmt.Errorf("input cache layout differs from configured limits")
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	staged := filepath.Join(s.root, ".layout.tmp")
	if err := os.WriteFile(staged, want, 0600); err != nil {
		return err
	}
	f, err := os.Open(staged)
	if err != nil {
		return err
	}
	err = f.Sync()
	f.Close()
	if err != nil {
		return err
	}
	if err := os.Rename(staged, path); err != nil {
		return err
	}
	return syncDirectory(s.root)
}

type usage struct {
	bytes   int64
	entries int
}

func (s *Store) location(digest string) (string, usage) {
	prefix, _ := strconv.ParseUint(digest[:2], 16, 8)
	id := int(prefix) % s.shards
	max := usage{s.limits.MaxBytes / int64(s.shards), s.limits.MaxEntries / s.shards}
	if int64(id) < s.limits.MaxBytes%int64(s.shards) {
		max.bytes++
	}
	if id < s.limits.MaxEntries%s.shards {
		max.entries++
	}
	return filepath.Join(s.root, fmt.Sprintf("%02x", id)), max
}

func (s *Store) remember(ctx context.Context, d Descriptor, source *os.File) bool {
	dir, max := s.location(d.SHA256)
	if d.Size > max.bytes || ctx.Err() != nil || !s.hasSpace(d.Size) {
		return false
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return false
	}
	// The ledger file is also the lock inode. A concurrent writer can skip
	// caching rather than hold up the verified transfer.
	ledger, err := os.OpenFile(filepath.Join(dir, ".usage"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return false
	}
	defer ledger.Close()
	if err := unix.Flock(int(ledger.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return false
	}
	stage := filepath.Join(dir, incoming)
	if err := os.Remove(stage); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false
	}
	used, known := readUsage(ledger, max)
	path := filepath.Join(dir, d.SHA256)
	if current, err := openBlob(path); err == nil {
		st, statErr := current.Stat()
		valid := statErr == nil && st.Mode().IsRegular() && st.Size() == d.Size
		if valid {
			_, err = verify(ctx, io.Discard, current, d)
			valid = err == nil
		}
		current.Close()
		if valid {
			return true
		}
		if ctx.Err() != nil || os.Remove(path) != nil {
			return false
		}
		known = false
	} else if !errors.Is(err, os.ErrNotExist) {
		return false
	}
	if !known || !used.fits(d.Size, max) {
		used, err = makeRoom(ctx, dir, d.Size, max)
		if err != nil {
			return false
		}
		// Commit removals before lowering the recorded usage. After a crash
		// an old ledger remains an upper bound, including any abandoned stage.
		if err := syncDirectory(dir); err != nil {
			return false
		}
	}
	used.bytes += d.Size
	used.entries++
	// Reserve first. A stopped writer can overcount, but its next writer
	// cannot publish more objects than the quota allows. On pressure, the
	// next writer recovers unused reservations from the directory.
	if err := writeUsage(ledger, used); err != nil {
		return false
	}
	out, err := os.OpenFile(stage, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return false
	}
	defer os.Remove(stage)
	err = copyBlob(ctx, out, source, d)
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	return err == nil && os.Rename(stage, path) == nil
}

func (s *Store) hasSpace(size int64) bool {
	if s.limits.MinFreeBytes == 0 {
		return true
	}
	var stat unix.Statfs_t
	if err := unix.Statfs(s.root, &stat); err != nil || stat.Bsize == 0 {
		return false
	}
	block := uint64(stat.Bsize)
	blocks := func(n uint64) uint64 {
		count := n / block
		if n%block != 0 {
			count++
		}
		return count
	}
	floor, free := blocks(s.limits.MinFreeBytes), uint64(stat.Bavail)
	return free >= floor && free-floor >= blocks(uint64(size))
}

func (u usage) fits(size int64, max usage) bool {
	return u.entries < max.entries && u.bytes <= max.bytes-size
}

func readUsage(file *os.File, max usage) (usage, bool) {
	var data [16 + sha256.Size]byte
	if _, err := file.ReadAt(data[:], 0); err != nil {
		return usage{}, false
	}
	digest := sha256.Sum256(data[:16])
	if !bytes.Equal(digest[:], data[16:]) {
		return usage{}, false
	}
	usedBytes, usedEntries := binary.LittleEndian.Uint64(data[:8]), binary.LittleEndian.Uint64(data[8:16])
	if usedBytes > uint64(max.bytes) || usedEntries > uint64(max.entries) {
		return usage{}, false
	}
	return usage{int64(usedBytes), int(usedEntries)}, true
}

func writeUsage(file *os.File, used usage) error {
	var data [16 + sha256.Size]byte
	binary.LittleEndian.PutUint64(data[:8], uint64(used.bytes))
	binary.LittleEndian.PutUint64(data[8:16], uint64(used.entries))
	digest := sha256.Sum256(data[:16])
	copy(data[16:], digest[:])
	if _, err := file.WriteAt(data[:], 0); err != nil {
		return err
	}
	return file.Sync()
}

type cachedBlob struct {
	name string
	size int64
	time time.Time
}

func makeRoom(ctx context.Context, dir string, size int64, quota usage) (usage, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return usage{}, err
	}
	var used usage
	var blobs []cachedBlob
	for _, entry := range entries {
		if !validDigest(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			return usage{}, fmt.Errorf("invalid cache object in %s", dir)
		}
		blobs = append(blobs, cachedBlob{entry.Name(), info.Size(), info.ModTime()})
		used.bytes += info.Size()
		used.entries++
	}
	if used.fits(size, quota) {
		return used, nil
	}
	// Free some extra space to avoid rescanning a full shard for each input.
	target := usage{max(size, quota.bytes-quota.bytes/16), max(1, quota.entries-quota.entries/16)}
	sort.SliceStable(blobs, func(i, j int) bool { return blobs[i].time.Before(blobs[j].time) })
	for _, blob := range blobs {
		if used.fits(size, target) {
			break
		}
		if err := ctx.Err(); err != nil {
			return usage{}, err
		}
		if err := os.Remove(filepath.Join(dir, blob.name)); err != nil {
			return usage{}, err
		}
		used.bytes -= blob.size
		used.entries--
	}
	return used, nil
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
