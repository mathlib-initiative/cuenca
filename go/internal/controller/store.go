package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
)

// Store keeps the controller's state as a file tree:
//
//	requests/<xx>/<name>/request.json     the request, written once
//	requests/<xx>/<name>/patch            the patch object of a request with a patch, written once
//	requests/<xx>/<name>/record.json      the record, replaced on each change
//	requests/<xx>/<name>/attempts/<n>/    the result files of an attempt
//	active/<name>                         one empty file for each request that has not ended
//	pending-releases/<attempt>@<machine>  an ended attempt that the machine has not released yet
//	pending-preparation-releases/<preparation>@<machine>  a preparation (and its source reference) to release
//	pending-outbox-releases/<attempt>@<machine>  an attempt that will not publish; its outbox is to release
//	pending-cache/<name>                  publication work independent of request completion
//	sequence                              the last arrival number
//	requests/.expired-*                   a request that is being removed
//	requests/.patch-*                     a patch object of a submission that has not been stored
//	tombstones/<xx>                       the names of the requests that were removed, one in a line
//	version                               the format of the store (StoreVersion)
//
// A file reaches its name by a rename after a sync, except that a tombstone
// file grows by appends. Source objects are not here: the machine that prepared
// a source holds it until the controller releases the preparation. One process
// owns a store; a second one is refused. A start reads the active list and not
// the history, so its cost follows the queue and not the age of the service.
type Store struct {
	root string
	lock *os.File
	mu   sync.Mutex
	next uint64
	// Now is the clock; a test replaces it.
	Now func() time.Time
	// recent orders the requests by arrival for observation; it is built by
	// one scan at its first use and grows with each submission.
	recent  []recentEntry
	scanned bool
}

type recentEntry struct {
	sequence uint64
	name     string
}

// ErrConflict marks a submission whose name exists with other content.
var ErrConflict = errors.New("request name is in use with other content")

// ErrUsed marks a submission under the name of a request that the store has
// removed. A name belongs to one request permanently: the names of its attempts
// come from it, and a machine runs no attempt name twice.
var ErrUsed = fmt.Errorf("%w: the name belonged to a request that is no longer kept", ErrConflict)

func (s *Store) tombstoneFile(name string) string {
	sum := sha256.Sum256([]byte(name))
	return filepath.Join(s.root, "tombstones", hex.EncodeToString(sum[:1]))
}

// hasTombstone reports whether the name belonged to a request that was
// removed.
func (s *Store) hasTombstone(name string) (bool, error) {
	b, err := os.ReadFile(s.tombstoneFile(name))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// A whole line ends with the mark, which no name contains.
	for line := range strings.SplitSeq(string(b), "\n") {
		if line == name+tombstoneMark {
			return true, nil
		}
	}
	return false, nil
}

const tombstoneMark = ";"

// addTombstone records the name of a request before the request is removed. A
// line that a crash cut short has no mark at its end and matches no name,
// and the next removal of the request writes the line again.
func (s *Store) addTombstone(name string) error {
	f, err := os.OpenFile(s.tombstoneFile(name), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	_, err = f.WriteString("\n" + name + tombstoneMark + "\n")
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return syncDir(filepath.Dir(s.tombstoneFile(name)))
}

// StoreVersion is the format of the store's directories and files.
const StoreVersion = 2

// OpenStore opens or creates the store at root. A directory that is missing
// or empty becomes a new store. A store of another StoreVersion, and a
// directory with content and no version file, are refused.
func OpenStore(root string) (*Store, error) {
	if err := openVersion(root, StoreVersion); err != nil {
		return nil, err
	}
	for _, dir := range []string{"requests", "active", releaseAttempts, releasePreparations, releaseOutboxes, "pending-cache", "tombstones", "sessions"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			return nil, err
		}
	}
	lock, err := buildcontext.Lock(filepath.Join(root, "lock"), true, true)
	if err != nil {
		return nil, fmt.Errorf("another controller uses this state directory: %w", err)
	}
	s := &Store{root: root, lock: lock, Now: time.Now}
	if err := s.openBuildRecords(); err != nil {
		lock.Close()
		return nil, fmt.Errorf("build records: %w", err)
	}
	// What an interrupted expiry or submission left is on its way out.
	for _, pattern := range []string{".expired-*", patchStaging + "*"} {
		if left, err := filepath.Glob(filepath.Join(root, "requests", pattern)); err == nil {
			for _, dir := range left {
				_ = os.RemoveAll(dir)
			}
		}
	}
	b, err := os.ReadFile(filepath.Join(root, "sequence"))
	if err == nil {
		s.next, err = strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
	}
	if err != nil && !os.IsNotExist(err) {
		lock.Close()
		return nil, fmt.Errorf("sequence file: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error { return s.lock.Close() }

// versionTemporary begins the name of the temporary file through which
// openVersion writes the version file.
const versionTemporary = ".version-"

// openVersion checks the version file of the store at root. Into a directory
// that is missing or holds only temporary version files it writes the version
// first. Several processes can open a new store at the same time, and none of
// them retries. Each opener writes its own temporary version file and links it
// to the version file, which fails when the version file exists. Whatever the
// link answers, the opener then reads the version file. Only an opener that
// has read the version file removes temporary version files: those of openers
// that died, and those of openers that have not linked yet, which then find
// the version file. A temporary version file is no content.
func openVersion(root string, version int) error {
	path := filepath.Join(root, "version")
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		var entries []os.DirEntry
		entries, err = os.ReadDir(root)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		content := false
		for _, e := range entries {
			content = content || !strings.HasPrefix(e.Name(), versionTemporary)
		}
		// Content comes only after the version file. A listing that sees
		// content can miss a version file that appeared during it; the
		// version file is then there now.
		if _, e := os.Lstat(path); content && e != nil {
			return fmt.Errorf("the controller's store %s has content and no version file; this program reads version %d", root, version)
		}
		published := publishVersion(root, path, version)
		b, err = os.ReadFile(path)
		if os.IsNotExist(err) && published != nil {
			err = published
		}
	}
	if err != nil {
		return err
	}
	// The version file is durable before this opener writes content, also
	// when another opener has just published it.
	if err := syncDir(root); err != nil {
		return err
	}
	if got := strings.TrimSpace(string(b)); got != strconv.Itoa(version) {
		return fmt.Errorf("the controller's store %s has the format version %q; this program reads version %d", root, got, version)
	}
	// The version file exists: no opener needs a temporary version file.
	if entries, err := os.ReadDir(root); err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), versionTemporary) {
				_ = os.Remove(filepath.Join(root, e.Name()))
			}
		}
	}
	return nil
}

// publishVersion writes the version into a temporary file in root and links
// that file to the version file, which fails when the version file exists. It
// removes its temporary file in every case.
func publishVersion(root, path string, version int) error {
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(root, versionTemporary+"*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = fmt.Fprintf(f, "%d\n", version)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil {
		publishing()
		err = os.Link(f.Name(), path)
	}
	return err
}

// publishing runs between the write of a temporary version file and its link.
// A test sets it to order the steps of several openers.
var publishing = func() {}

func (s *Store) requestDir(name string) string {
	sum := sha256.Sum256([]byte(name))
	return filepath.Join(s.root, "requests", hex.EncodeToString(sum[:1]), name)
}

// Sequence is the arrival number of the last request that the store took.
func (s *Store) Sequence() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.next
}

// ExpireRequests removes the requests that ended before the cutoff, each
// with its record and the result files of its attempts, except those that
// skip names. Afterwards the store knows of each only that its name was used.
// It returns the count of requests that it removed.
func (s *Store) ExpireRequests(cutoff time.Time, skip map[string]bool) (int, error) {
	root := filepath.Join(s.root, "requests")
	shards, err := os.ReadDir(root)
	if err != nil {
		return 0, err
	}
	removed := 0
	var failed error
	for _, shard := range shards {
		if !shard.IsDir() || strings.HasPrefix(shard.Name(), ".") {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(root, shard.Name()))
		if err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		for _, e := range entries {
			if !requestName.MatchString(e.Name()) || skip[e.Name()] {
				continue
			}
			gone, err := s.expire(filepath.Join(root, shard.Name(), e.Name()), cutoff)
			if err != nil {
				failed = errors.Join(failed, fmt.Errorf("request %s: %w", e.Name(), err))
				continue
			}
			if gone == "" {
				continue
			}
			// The store has forgotten the request; its files go now.
			if err := os.RemoveAll(gone); err != nil {
				failed = errors.Join(failed, err)
			}
			removed++
		}
	}
	return removed, failed
}

// expire takes one request out of the store when it ended before the
// cutoff, and returns the directory that then holds its files. The move is
// one step under the store's lock: a submission of the same name comes
// before it and finds the old request, or after it and is refused.
func (s *Store) expire(dir string, cutoff time.Time) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := os.Lstat(filepath.Join(s.root, "active", filepath.Base(dir))); err == nil {
		return "", nil
	}
	if _, err := os.Lstat(filepath.Join(s.root, "pending-cache", filepath.Base(dir))); err == nil {
		return "", nil
	}
	record, err := s.load(dir)
	switch {
	case os.IsNotExist(err):
		// A submission that stopped before its record. No submission is at
		// work now, because it would hold the lock. No attempt had the
		// name, so the name stays free.
	case err != nil:
		return "", err
	case !record.Terminal() || record.Ended.IsZero() || !record.Ended.Before(cutoff):
		return "", nil
	default:
		if err := s.addTombstone(record.Request.RequestID); err != nil {
			return "", err
		}
	}
	gone, err := os.MkdirTemp(filepath.Join(s.root, "requests"), ".expired-")
	if err != nil {
		return "", err
	}
	if err := os.Rename(dir, filepath.Join(gone, filepath.Base(dir))); err != nil {
		os.Remove(gone)
		return "", err
	}
	return gone, syncDir(filepath.Dir(dir))
}

// Submit stores a new request as queued and returns its record. A request
// whose name exists with the same content returns the existing record and
// false; other content is ErrConflict. A request with a patch needs
// SubmitPatch.
func (s *Store) Submit(record Record, now time.Time) (Record, bool, error) {
	return s.SubmitPatch(record, now, "")
}

// ErrPatchTooLarge marks a staged patch object beyond its limit.
var ErrPatchTooLarge = errors.New("the patch object exceeds its limit")

// patchStaging begins the name of a staged patch object (StagePatch).
const patchStaging = ".patch-"

// StagePatch writes at most limit bytes of r into a file of the store and
// returns its path and SHA-256. The caller checks the patch, passes the file
// to SubmitPatch and removes it afterwards.
func (s *Store) StagePatch(r io.Reader, limit int64) (string, string, error) {
	f, err := os.CreateTemp(filepath.Join(s.root, "requests"), patchStaging+"*")
	if err != nil {
		return "", "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(r, limit+1))
	if err == nil && n > limit {
		err = ErrPatchTooLarge
	}
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		os.Remove(f.Name())
		return "", "", err
	}
	return f.Name(), hex.EncodeToString(h.Sum(nil)), nil
}

// PatchPath is the patch object of a request with a patch.
func (s *Store) PatchPath(request string) string {
	return filepath.Join(s.requestDir(request), "patch")
}

// SubmitPatch is Submit for a request whose patch object is the staged file
// patch (StagePatch). The file's SHA-256 must be the request's Patch; the
// store links the file into the request before its record appears.
func (s *Store) SubmitPatch(record Record, now time.Time, patch string) (Record, bool, error) {
	request := record.Request
	if err := request.Validate(); err != nil {
		return Record{}, false, err
	}
	if (request.Patch == "") != (patch == "") {
		return Record{}, false, fmt.Errorf("a request has a patch object exactly when it names a patch")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	dir := s.requestDir(request.RequestID)
	if existing, err := s.load(dir); err == nil {
		if !existing.Request.Equal(request) {
			return existing, false, ErrConflict
		}
		return existing, false, nil
	} else if !os.IsNotExist(err) {
		return Record{}, false, err
	}
	if used, err := s.hasTombstone(request.RequestID); err != nil || used {
		if err == nil {
			err = ErrUsed
		}
		return Record{}, false, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return Record{}, false, err
	}
	if patch != "" {
		// A submission that stopped before its record may have left a link.
		if err := os.Remove(filepath.Join(dir, "patch")); err != nil && !os.IsNotExist(err) {
			return Record{}, false, err
		}
		if err := os.Link(patch, filepath.Join(dir, "patch")); err != nil {
			return Record{}, false, err
		}
		if err := syncDir(dir); err != nil {
			return Record{}, false, err
		}
	}
	s.next++
	if err := writeFile(filepath.Join(s.root, "sequence"), []byte(strconv.FormatUint(s.next, 10)+"\n")); err != nil {
		return Record{}, false, err
	}
	record.Sequence, record.Submitted, record.State = s.next, now.UTC(), StateQueued
	if s.scanned {
		s.recent = append(s.recent, recentEntry{s.next, request.RequestID})
	}
	// The active mark comes first. A crash after it leaves a mark without a
	// record, which Active removes. A record without a mark would never run.
	if err := writeFile(filepath.Join(s.root, "active", request.RequestID), nil); err != nil {
		return Record{}, false, err
	}
	if err := writeJSON(filepath.Join(dir, "request.json"), request); err != nil {
		return Record{}, false, err
	}
	if err := writeJSON(filepath.Join(dir, "record.json"), record); err != nil {
		return Record{}, false, err
	}
	return record, true, nil
}

// Load returns the record of a request, or an error that wraps
// os.ErrNotExist.
func (s *Store) Load(name string) (Record, error) {
	if !requestName.MatchString(name) {
		return Record{}, os.ErrNotExist
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.load(s.requestDir(name))
}

func (s *Store) load(dir string) (Record, error) {
	var record Record
	b, err := os.ReadFile(filepath.Join(dir, "record.json"))
	if err != nil {
		return record, err
	}
	if err := json.Unmarshal(b, &record); err != nil || record.Request.RequestID != filepath.Base(dir) {
		return record, fmt.Errorf("invalid record of request %s", filepath.Base(dir))
	}
	record.Frontend = record.Frontend.Effective()
	return record, nil
}

// Save replaces the record. A record that has ended leaves the active list
// after it is written, so a crash between the two is repaired by Active.
func (s *Store) Save(record Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	dir := s.requestDir(record.Request.RequestID)
	if _, err := os.Stat(filepath.Join(dir, "request.json")); err != nil {
		return err
	}
	// Write the publication marker before a terminal record can leave active.
	// A crash before the record write leaves a harmless marker, repaired by
	// PendingCaches while the original active request still owns recovery.
	mark := filepath.Join(s.root, "pending-cache", record.Request.RequestID)
	if cacheNeedsFollow(record) {
		if err := writeFile(mark, nil); err != nil {
			return err
		}
	}
	// The build record's mark comes before the record, as the cache marker does:
	// a crash between them leaves a mark that the next write resolves.
	if err := s.markBuildRecord(record); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(dir, "record.json"), record); err != nil {
		return err
	}
	if !cacheNeedsFollow(record) {
		if err := os.Remove(mark); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if record.Terminal() {
		if err := os.Remove(filepath.Join(s.root, "active", record.Request.RequestID)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// Active returns the records of the requests that have not ended, in the
// order of their arrival. It repairs the list after a crash: a mark without
// a record, or of an ended request, is removed. A request whose record
// cannot be read stays marked and is named in damaged; the others are not
// held back by it.
func (s *Store) Active() (records []Record, damaged []string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(filepath.Join(s.root, "active"))
	if err != nil {
		return nil, nil, err
	}
	for _, e := range entries {
		if !requestName.MatchString(e.Name()) {
			continue
		}
		record, err := s.load(s.requestDir(e.Name()))
		if err == nil && !record.Terminal() {
			records = append(records, record)
			continue
		}
		if err != nil && !os.IsNotExist(err) {
			damaged = append(damaged, e.Name())
			continue
		}
		if err := os.Remove(filepath.Join(s.root, "active", e.Name())); err != nil && !os.IsNotExist(err) {
			return nil, nil, err
		}
	}
	sort.Slice(records, func(i, j int) bool { return records[i].Sequence < records[j].Sequence })
	return records, damaged, nil
}

// The directories of the release marks. Each mark is durable until its
// machine confirmed the release, and outlives the request's record.
const (
	releaseAttempts     = "pending-releases"
	releasePreparations = "pending-preparation-releases"
	releaseOutboxes     = "pending-outbox-releases"
)

// PendingRelease is an ended attempt (or a preparation) that one machine has
// not released yet. The attempt may have left a build that still runs,
// workers, workspaces, and its record with its result there.
type PendingRelease struct {
	Attempt string
	Machine string
}

func (p PendingRelease) file() string { return p.Attempt + "@" + p.Machine }

// AddPendingRelease records that a machine is to release an attempt. The
// controller releases it later, also after the request has ended.
func (s *Store) AddPendingRelease(attempt, machine string) error {
	return s.addMark(releaseAttempts, PendingRelease{attempt, machine}, nil)
}

// RemovePendingRelease deletes the mark of a release that is done.
func (s *Store) RemovePendingRelease(p PendingRelease) error {
	return s.removeMark(releaseAttempts, p)
}

// PendingReleases lists the releases that are still to do.
func (s *Store) PendingReleases() ([]PendingRelease, error) {
	return s.marks(releaseAttempts)
}

// AddPendingPreparationRelease records that a machine is to release a
// preparation and its source reference.
func (s *Store) AddPendingPreparationRelease(preparation, machine string) error {
	return s.addMark(releasePreparations, PendingRelease{preparation, machine}, nil)
}

func (s *Store) RemovePendingPreparationRelease(p PendingRelease) error {
	return s.removeMark(releasePreparations, p)
}

// PendingPreparationReleases lists the preparations still to release; the
// Attempt field names the preparation.
func (s *Store) PendingPreparationReleases() ([]PendingRelease, error) {
	return s.marks(releasePreparations)
}

// OutboxRelease is the controller's decision that an attempt will not
// publish: its cache outbox on a machine may go. The mark freezes the
// machine's installation and the two binding digests of the host cleanup.
type OutboxRelease struct {
	CacheKey        string `json:"cache_key"`
	Attempt         string `json:"attempt"`
	Machine         string `json:"machine"`
	InstanceID      string `json:"instance_id"`
	AuthoritySHA256 string `json:"authority_sha256"`
	AckSHA256       string `json:"ack_sha256"`
}

// AddPendingOutboxRelease records an outbox release; an existing mark stays.
func (s *Store) AddPendingOutboxRelease(o OutboxRelease) error {
	b, err := json.Marshal(o)
	if err != nil {
		return err
	}
	return s.addMark(releaseOutboxes, PendingRelease{o.Attempt, o.Machine}, b)
}

func (s *Store) RemovePendingOutboxRelease(o OutboxRelease) error {
	return s.removeMark(releaseOutboxes, PendingRelease{o.Attempt, o.Machine})
}

// PendingOutboxReleases lists the outbox releases still to do. A mark that
// cannot be read is left out; it never deletes anything.
func (s *Store) PendingOutboxReleases() ([]OutboxRelease, error) {
	marks, err := s.marks(releaseOutboxes)
	if err != nil {
		return nil, err
	}
	out := []OutboxRelease{}
	for _, m := range marks {
		b, err := os.ReadFile(filepath.Join(s.root, releaseOutboxes, m.file()))
		var o OutboxRelease
		if err != nil || json.Unmarshal(b, &o) != nil || o.Attempt != m.Attempt || o.Machine != m.Machine {
			continue
		}
		out = append(out, o)
	}
	return out, nil
}

func (s *Store) addMark(dir string, p PendingRelease, content []byte) error {
	path := filepath.Join(s.root, dir, p.file())
	if content != nil {
		if _, err := os.Lstat(path); err == nil {
			return nil
		}
	}
	return writeFile(path, content)
}

func (s *Store) removeMark(dir string, p PendingRelease) error {
	err := os.Remove(filepath.Join(s.root, dir, p.file()))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (s *Store) marks(dir string) ([]PendingRelease, error) {
	entries, err := os.ReadDir(filepath.Join(s.root, dir))
	if err != nil {
		return nil, err
	}
	pending := []PendingRelease{}
	for _, e := range entries {
		attempt, machine, ok := strings.Cut(e.Name(), "@")
		if strings.HasPrefix(e.Name(), ".") || !ok {
			continue
		}
		pending = append(pending, PendingRelease{attempt, machine})
	}
	return pending, nil
}

// Recent lists the names of the requests that the store keeps or kept,
// newest first. A name of a removed request can be in it.
func (s *Store) Recent() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.scanned {
		shards, err := os.ReadDir(filepath.Join(s.root, "requests"))
		if err != nil {
			return nil, err
		}
		for _, shard := range shards {
			if !shard.IsDir() || strings.HasPrefix(shard.Name(), ".") {
				continue
			}
			entries, err := os.ReadDir(filepath.Join(s.root, "requests", shard.Name()))
			if err != nil {
				return nil, err
			}
			for _, e := range entries {
				if record, err := s.load(filepath.Join(s.root, "requests", shard.Name(), e.Name())); err == nil {
					s.recent = append(s.recent, recentEntry{record.Sequence, record.Request.RequestID})
				}
			}
		}
		sort.Slice(s.recent, func(i, j int) bool { return s.recent[i].sequence < s.recent[j].sequence })
		s.scanned = true
	}
	names := make([]string, 0, len(s.recent))
	for _, v := range slices.Backward(s.recent) {
		names = append(names, v.name)
	}
	return names, nil
}

// PreparationLogPath is where the diagnostic of a request's preparation
// (1 is the first) is kept.
func (s *Store) PreparationLogPath(request string, number int) string {
	return filepath.Join(s.requestDir(request), "preparations", fmt.Sprintf("%d.log", number))
}

// RetryMapPath is where the retry map that attempt number of the request
// pinned is kept (Attempt.RetryMapSHA256); it goes with the request.
func (s *Store) RetryMapPath(request string, number int) string {
	return filepath.Join(s.requestDir(request), "retry-maps", fmt.Sprintf("%d.json", number))
}

// ResultPath is where the result files of one attempt are, whether they
// exist or not. It makes nothing, so a reader that runs during the removal of
// the request leaves nothing behind.
func (s *Store) ResultPath(request string, attempt int) string {
	return filepath.Join(s.requestDir(request), "attempts", strconv.Itoa(attempt))
}

// ResultDir returns the directory for the result files of one attempt, and
// makes it.
func (s *Store) ResultDir(request string, attempt int) (string, error) {
	attempts := filepath.Join(s.requestDir(request), "attempts")
	dir := s.ResultPath(request, attempt)
	if _, err := os.Stat(dir); err == nil {
		return dir, nil
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return dir, err
	}
	// The new directories are durable before a file in them counts.
	for _, made := range []string{attempts, s.requestDir(request)} {
		if err := syncDir(made); err != nil {
			return dir, err
		}
	}
	return dir, nil
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(path, append(b, '\n'))
}

// writeFile puts content at path by a rename, after a sync of the file, and
// syncs the directory.
func writeFile(path string, content []byte) error {
	return writeFileThrough(path, ".tmp-*", content)
}

// writeFileThrough is writeFile with its temporary file named by pattern.
func writeFileThrough(path, pattern string, content []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), pattern)
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(content)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
