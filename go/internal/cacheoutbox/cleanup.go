package cacheoutbox

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mathlib-initiative/cuenca/go/internal/diskspace"
	"golang.org/x/sys/unix"
)

// Fixed bounds of one cleanup call. When the scan of the outbox reaches a
// limit, the call removes only the receipts and archives of the build
// (scanBuild, selectBuild). When the build has more than maxReceipts
// receipts, the call is blocked and deletes nothing; the head reports the
// reason.
const (
	maxReceipts = 250_000
	maxEntries  = 500_000
	maxMetadata = 128 * 1024 * 1024
	maxReceipt  = 16 * 1024
	maxDeletes  = 4096
)

// Blocked reasons of a cleanup answer.
const (
	BlockedEntries  = "entry_limit"
	BlockedReceipts = "receipt_limit"
	BlockedMetadata = "metadata_limit"
)

var (
	errEntryLimit = limitError(BlockedEntries)
	errEOF        = io.EOF
	receiptName   = regexp.MustCompile(`^([a-f0-9]{64})-([a-f0-9]{64})\.json$`)
	archiveFile   = regexp.MustCompile(`^[a-f0-9]{64}\.ltar$`)
)

type limitError string

func (e limitError) Error() string { return string(e) }

// ReceiptSchema is the only receipt format.
const ReceiptSchema = 1

// Receipt records that a worker preserved one native archive in the outbox:
// preserved locally, not published. A worker commits it after the archive
// (go/internal/worker), and only a receipt that ParseReceipt accepts.
// Cleanup reads receipts as the reference set: an archive stays while a
// receipt of another attempt names it. A controller must match SHA256
// against an accepted native Lake output map before an upload sends the
// archive.
type Receipt struct {
	Schema       int    `json:"schema"`
	AttemptID    string `json:"attempt_id"`
	JobID        string `json:"job_id"`
	SourceOutput string `json:"source_output"`
	SHA256       string `json:"sha256"`
	Size         int64  `json:"size"`
	Path         string `json:"path"` // The archive name, relative to the outbox.
}

var receiptFields = []string{"schema", "attempt_id", "job_id", "source_output", "sha256", "size", "path"}

// Name is the committed file name of the receipt: the SHA-256 of build,
// NUL and job, then the archive SHA-256.
func (r Receipt) Name() string {
	identity := sha256.Sum256([]byte(r.AttemptID + "\x00" + r.JobID))
	return hex.EncodeToString(identity[:]) + "-" + r.SHA256 + ".json"
}

// ParseReceipt decodes a committed receipt with its exact key set and checks
// its fields and its file name. It refuses a receipt longer than the scan
// of cleanup reads (maxReceipt).
func ParseReceipt(name string, data []byte) (Receipt, error) {
	var r Receipt
	if len(data) > maxReceipt || decodeExact(data, &r, receiptFields) != nil || r.Schema != ReceiptSchema || !attemptName.MatchString(r.AttemptID) ||
		!boundedText(r.JobID) || !boundedText(r.SourceOutput) || !validArtifact(r.SHA256, r.Size) ||
		r.Path != r.SHA256+".ltar" || !receiptName.MatchString(name) || r.Name() != name {
		return Receipt{}, fmt.Errorf("outbox receipt identity differs")
	}
	return r, nil
}

type cleanupItem struct {
	AuthoritySHA256 string `json:"authority_sha256"`
	AckSHA256       string `json:"ack_sha256"`
	InstanceID      string `json:"instance_id"`
}

// cleanupBinding ties a build's reclamation to the head's acknowledged
// publication and to this installation.
type cleanupBinding struct {
	Version         int    `json:"version"`
	CacheKey        string `json:"cache_key"`
	AttemptID       string `json:"attempt_id"`
	AuthoritySHA256 string `json:"authority_sha256"`
	AckSHA256       string `json:"ack_sha256"`
	InstanceID      string `json:"instance_id"`
}

type cleanupRecord struct {
	cleanupBinding
	Complete bool `json:"complete"`
}

type cleanupBlocked struct {
	cleanupBinding
	Complete bool   `json:"complete"`
	Blocked  string `json:"blocked"`
}

// CleanupResult reports one bounded reclamation step. InvalidReceipts
// counts the receipts of the outbox that the scan skipped because
// ParseReceipt refuses them.
type CleanupResult struct {
	cleanupBinding
	Complete          bool   `json:"complete"`
	DeletedFiles      int    `json:"deleted_files"`
	UnlinkedBytes     int64  `json:"unlinked_bytes"`
	RemainingReceipts int    `json:"remaining_receipts"`
	InvalidReceipts   int    `json:"invalid_receipts"`
	AvailableBytes    uint64 `json:"available_bytes"`
	// limit is the limit that the scan reached. Then the call removed no
	// orphan archives and no expired entries of the outbox; it still
	// removes expired records of the cleanup journal. Only the status shows
	// the limit.
	limit string
}

var bindingFields = []string{"version", "cache_key", "attempt_id", "authority_sha256", "ack_sha256", "instance_id"}

// cleanup reclaims one acknowledged build: it removes the receipts of the
// build. It holds the outbox lock exclusively (LockFile), so no worker
// commits an archive or a receipt meanwhile; builds can run. Within its
// bound of deletions it also removes:
//
//   - the archives that no remaining valid receipt names, the archives of
//     the build included: no worker is between the link of such an archive
//     and its receipt;
//   - the receipts that ParseReceipt refuses, or that are not regular files
//     of this user, after diskspace.RecordLifetime; the scan skips them and
//     counts them;
//   - the temporary files of workers and the records of the cleanup journal,
//     after the same time.
//
// When the scan reaches a limit, the call removes only the receipts of the
// build (scanBuild) and the archives that only they name, each archive
// before its last receipt (selectBuild), and expired records of the
// cleanup journal. The status then gives the limit as the skip reason.
// This fallback reads the whole outbox under the outbox lock: an outbox
// that it cannot read within the time of a call gets no cleanup.
//
// A receipt that cannot be read stops the call. Cancellation stops the scan or
// the deletions; the next call with the same binding resumes. The status of
// the outbox shows the result of each call (ReportTo).
func (o *Outbox) cleanup(ctx context.Context, items map[string]json.RawMessage) (any, error) {
	if len(items) != 1 {
		return nil, invalid("cleanup requires one acknowledged build")
	}
	var build string
	var item cleanupItem
	for name, raw := range items {
		build = name
		if decodeExact(raw, &item, []string{"authority_sha256", "ack_sha256", "instance_id"}) != nil {
			return nil, invalid("invalid cleanup publication authority")
		}
	}
	if !attemptName.MatchString(build) || !shaPattern.MatchString(item.AuthoritySHA256) ||
		!shaPattern.MatchString(item.AckSHA256) || item.InstanceID != o.config.InstanceID {
		return nil, invalid("invalid cleanup publication authority")
	}
	binding := cleanupBinding{Version: 1, CacheKey: o.config.CacheKey, AttemptID: build,
		AuthoritySHA256: item.AuthoritySHA256, AckSHA256: item.AckSHA256, InstanceID: item.InstanceID}
	run := diskspace.Run{Start: time.Now()}
	defer func() { o.report(run) }()
	result, err := o.reclaim(ctx, binding)
	if limit, ok := errors.AsType[limitError](err); ok {
		run.Skip = string(limit)
		return cleanupBlocked{cleanupBinding: binding, Blocked: string(limit)}, nil
	}
	if err != nil {
		run.Err = err
		return nil, err
	}
	run.Removed, run.RemovedBytes, run.Skip = int64(result.DeletedFiles), result.UnlinkedBytes, result.limit
	run.Counts = map[string]int64{"invalid_receipts": int64(result.InvalidReceipts)}
	return result, nil
}

// ReportTo gives the result of each cleanup of this outbox to tasks, as the
// task outbox-cleanup/<cache key>.
func (o *Outbox) ReportTo(tasks *diskspace.Tasks) {
	o.report = func(r diskspace.Run) { tasks.Report("outbox-cleanup/"+o.config.CacheKey, r) }
}

type target struct {
	name, sha string
	// archive, above a scan limit, is the archive to delete before the
	// receipt (selectBuild).
	archive string
}

// selectBuild selects the receipts of the build that a call above a scan limit
// removes, in their order, within deletes unlinks. With the last receipt of the
// build that names an archive, the call also removes the archive, before the
// receipt, when no receipt of another build names it. It also gives the
// receipts that stay and the count of unlinks. A call removes at least one
// receipt, when the build has one.
func selectBuild(targets []target, other map[string]bool, deletes int) (selected, kept []target, used int) {
	remaining := map[string]int{}
	for _, t := range targets {
		remaining[t.sha]++
	}
	for i, t := range targets {
		cost := 1
		if remaining[t.sha] == 1 && !other[t.sha] {
			t.archive, cost = t.sha+".ltar", 2
		}
		if used > 0 && used+cost > deletes {
			return selected, targets[i:], used
		}
		remaining[t.sha]--
		selected, used = append(selected, t), used+cost
	}
	return selected, nil, used
}

func (o *Outbox) reclaim(ctx context.Context, binding cleanupBinding) (CleanupResult, error) {
	root, err := o.openOutbox(true)
	if err != nil {
		return CleanupResult{}, fmt.Errorf("cache outbox unavailable")
	}
	defer unix.Close(root)
	lock, err := Lock(ctx, root, true)
	if err != nil {
		return CleanupResult{}, fmt.Errorf("cache outbox lock: %w", err)
	}
	defer lock.Close()
	journal, err := privateDirectory(root, "cleanup", true)
	if err != nil {
		return CleanupResult{}, fmt.Errorf("cleanup receipt directory unavailable")
	}
	defer unix.Close(journal)
	recordName := binding.AttemptID + ".json"
	var previous *cleanupRecord
	data, err := readMetadata(journal, recordName, maxReceipt)
	if err == nil {
		var record cleanupRecord
		if decodeExact(data, &record, append(bindingFields, "complete")) != nil || record.cleanupBinding != binding {
			return CleanupResult{}, fmt.Errorf("outbox cleanup acknowledgment differs")
		}
		previous = &record
	} else if !errors.Is(err, unix.ENOENT) {
		return CleanupResult{}, fmt.Errorf("outbox cleanup record unavailable")
	}
	found, err := o.scan(ctx, root, binding.AttemptID)
	var limit limitError
	if errors.As(err, &limit) {
		found, err = o.scanBuild(ctx, root, binding.AttemptID)
	}
	if err != nil {
		return CleanupResult{}, err
	}
	targets, other := found.targets, found.other
	journals, err := expired(journal, func(name string) bool { return name != recordName && strings.HasSuffix(name, ".json") })
	if err != nil {
		return CleanupResult{}, fmt.Errorf("outbox cleanup records unavailable")
	}
	if previous != nil && previous.Complete && len(targets) != 0 {
		return CleanupResult{}, fmt.Errorf("completed outbox build has new receipts")
	}
	// One rule deletes archives: the call deletes an archive when no
	// remaining valid receipt names it. Below the limits, the call deletes
	// first the receipts of the build and then the orphan archives; a crash
	// between the two leaves orphans that the next call removes. Above a
	// limit no call finds orphans, so the call deletes an archive of the
	// build before the last receipt that names it (selectBuild).
	var selected, kept []target
	var orphans []string
	deletes := min(len(targets), o.deletes)
	if limit == "" {
		selected, kept = targets[:deletes], targets[deletes:]
		named := maps.Clone(other)
		for _, t := range kept {
			named[t.sha] = true
		}
		for _, name := range found.archives {
			if !named[strings.TrimSuffix(name, ".ltar")] {
				orphans = append(orphans, name)
			}
		}
	} else {
		selected, kept, deletes = selectBuild(targets, other, o.deletes)
	}
	if previous == nil {
		if err := writeMetadata(journal, recordName, cleanupRecord{cleanupBinding: binding}); err != nil {
			return CleanupResult{}, fmt.Errorf("outbox cleanup record failed")
		}
		if err := unix.Fsync(root); err != nil {
			return CleanupResult{}, err
		}
	}
	// A cancelled call stops between two unlinks; the next call with the
	// same binding finishes.
	result := CleanupResult{cleanupBinding: binding, InvalidReceipts: found.invalid, limit: string(limit)}
	for _, t := range selected {
		if err := ctx.Err(); err != nil {
			return CleanupResult{}, err
		}
		if t.archive != "" {
			var st unix.Stat_t
			statErr := unix.Fstatat(root, t.archive, &st, unix.AT_SYMLINK_NOFOLLOW)
			if err := unlink(root, t.archive); err == nil {
				result.DeletedFiles++
				if statErr == nil && st.Mode&unix.S_IFMT == unix.S_IFREG {
					result.UnlinkedBytes += st.Size
				}
			} else if !errors.Is(err, unix.ENOENT) {
				return CleanupResult{}, fmt.Errorf("outbox archive deletion failed")
			}
		}
		if err := unlink(root, t.name); err == nil {
			result.DeletedFiles++
		} else if !errors.Is(err, unix.ENOENT) {
			return CleanupResult{}, fmt.Errorf("outbox receipt deletion failed")
		}
	}
	// Orphan archives, expired entries and cleanup records go within the
	// rest of the bound.
	for _, extra := range []struct {
		dir   int
		names []string
	}{{root, orphans}, {root, found.expired}, {journal, journals}} {
		for _, name := range extra.names {
			if deletes >= o.deletes {
				break
			}
			if err := ctx.Err(); err != nil {
				return CleanupResult{}, err
			}
			deletes++
			var st unix.Stat_t
			if unix.Fstatat(extra.dir, name, &st, unix.AT_SYMLINK_NOFOLLOW) != nil || unlink(extra.dir, name) != nil {
				continue
			}
			result.DeletedFiles++
			if st.Mode&unix.S_IFMT == unix.S_IFREG {
				result.UnlinkedBytes += st.Size
			}
		}
	}
	for _, dir := range []int{root, journal} {
		if err := unix.Fsync(dir); err != nil {
			return CleanupResult{}, err
		}
	}
	result.RemainingReceipts = len(kept)
	result.Complete = result.RemainingReceipts == 0
	if result.Complete {
		if err := writeMetadata(journal, recordName, cleanupRecord{cleanupBinding: binding, Complete: true}); err != nil {
			return CleanupResult{}, fmt.Errorf("outbox cleanup record failed")
		}
	}
	var fs unix.Statfs_t
	if err := unix.Fstatfs(root, &fs); err != nil {
		return CleanupResult{}, err
	}
	result.AvailableBytes = uint64(fs.Bavail) * uint64(fs.Bsize)
	return result, nil
}

func unlink(dir int, name string) error {
	return unix.Unlinkat(dir, name, 0)
}

// old reports an entry of dir whose modification is older than
// diskspace.RecordLifetime.
func old(dir int, name string) bool {
	var st unix.Stat_t
	return unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil &&
		time.Since(time.Unix(st.Mtim.Unix())) > diskspace.RecordLifetime
}

// expired lists the entries of dir that match and are older than
// diskspace.RecordLifetime. It reads at most maxEntries entries; a later
// call finds the others.
func expired(dir int, match func(name string) bool) ([]string, error) {
	var names []string
	err := readDirectory(dir, maxEntries, func(name string) error {
		if match(name) && old(dir, name) {
			names = append(names, name)
		}
		return nil
	})
	if errors.Is(err, errEntryLimit) {
		err = nil
	}
	return names, err
}

// scanned is what one scan of the outbox found.
type scanned struct {
	// targets are the sorted receipts of the build, and other the archives
	// that receipts of other builds name.
	targets []target
	other   map[string]bool
	// invalid counts the receipts that the scan skipped; expired names
	// those, and the temporary files of workers, that are older than
	// diskspace.RecordLifetime.
	invalid int
	expired []string
	// archives are the names of the archives.
	archives []string
}

// scan reads every receipt of the outbox. It skips a receipt that is not a
// regular file of this user or that ParseReceipt refuses; any other error
// stops it. A valid receipt names its archive whatever the size of the
// archive.
func (o *Outbox) scan(ctx context.Context, root int, build string) (scanned, error) {
	found := scanned{other: map[string]bool{}}
	count := 0
	var metadata int64
	err := readDirectory(root, o.entries, func(name string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		switch {
		case archiveFile.MatchString(name):
			found.archives = append(found.archives, name)
			return nil
		case strings.HasPrefix(name, TemporaryArchive) || strings.HasPrefix(name, TemporaryReceipt):
			if old(root, name) {
				found.expired = append(found.expired, name)
			}
			return nil
		case !strings.HasSuffix(name, ".json"):
			return nil
		}
		if count++; count > o.receipts {
			return limitError(BlockedReceipts)
		}
		r, size, err := readReceipt(root, name)
		if metadata += int64(size); metadata > o.metadata {
			return limitError(BlockedMetadata)
		}
		if errors.Is(err, errInvalidReceipt) {
			found.invalid++
			if old(root, name) {
				found.expired = append(found.expired, name)
			}
			return nil
		}
		if err != nil {
			return err
		}
		if r.AttemptID == build {
			found.targets = append(found.targets, target{name: name, sha: r.SHA256})
		} else {
			found.other[r.SHA256] = true
		}
		return nil
	})
	if err != nil {
		return scanned{}, err
	}
	sort.Slice(found.targets, func(i, j int) bool { return found.targets[i].name < found.targets[j].name })
	return found, nil
}

// scanBuild finds the receipts of build when scan reaches a limit. It
// reads every receipt of the outbox once, and keeps only the receipts of
// build, so it uses memory in proportion to these receipts. Then it lists
// the names of the outbox again, and reads only the receipts of other
// builds whose name has the SHA-256 of an archive of build: they keep that
// archive. A receipt of another build names the archive whatever it holds,
// so a list of all their archives would need memory in proportion to the
// outbox. It finds no orphan archives and no expired entries. More than
// o.receipts receipts of build give the limit error.
func (o *Outbox) scanBuild(ctx context.Context, root int, build string) (scanned, error) {
	found := scanned{other: map[string]bool{}}
	archives, names := map[string]bool{}, map[string]bool{}
	err := readDirectory(root, math.MaxInt, func(name string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !strings.HasSuffix(name, ".json") || strings.HasPrefix(name, TemporaryReceipt) {
			return nil
		}
		r, _, err := readReceipt(root, name)
		if errors.Is(err, errInvalidReceipt) {
			found.invalid++
			return nil
		}
		if err != nil || r.AttemptID != build {
			return err
		}
		if len(found.targets) == o.receipts {
			return limitError(BlockedReceipts)
		}
		found.targets = append(found.targets, target{name: name, sha: r.SHA256})
		archives[r.SHA256], names[name] = true, true
		return nil
	})
	if err != nil {
		return scanned{}, err
	}
	err = readDirectory(root, math.MaxInt, func(name string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		match := receiptName.FindStringSubmatch(name)
		if match == nil || names[name] || !archives[match[2]] || found.other[match[2]] {
			return nil
		}
		r, _, err := readReceipt(root, name)
		if errors.Is(err, errInvalidReceipt) {
			return nil
		}
		if err == nil && r.AttemptID != build {
			found.other[r.SHA256] = true
		}
		return err
	})
	if err != nil {
		return scanned{}, err
	}
	sort.Slice(found.targets, func(i, j int) bool { return found.targets[i].name < found.targets[j].name })
	return found, nil
}

// errInvalidReceipt: a receipt is not a regular file of this user, or
// ParseReceipt refuses it.
var errInvalidReceipt = errors.New("invalid outbox receipt")

// readReceipt reads and parses the receipt name of root. It also gives the
// count of bytes that it read.
func readReceipt(root int, name string) (Receipt, int, error) {
	data, err := readMetadata(root, name, maxReceipt)
	if errors.Is(err, errNotMetadata) {
		return Receipt{}, 0, errInvalidReceipt
	}
	if err != nil {
		return Receipt{}, 0, fmt.Errorf("outbox receipt unreadable: %w", err)
	}
	r, err := ParseReceipt(name, data)
	if err != nil {
		return Receipt{}, len(data), errInvalidReceipt
	}
	return r, len(data), nil
}

func boundedText(value string) bool {
	n := utf8.RuneCountInString(value)
	return n > 0 && n <= 4096
}

// errNotMetadata: an entry is not a small regular file of this user that
// nobody else can write.
var errNotMetadata = errors.New("not an outbox metadata file")

// readMetadata reads a small regular file of this user that nobody else can
// write, without following a link or blocking on a special file. Another
// kind of entry, a link included, gives errNotMetadata.
func readMetadata(dir int, name string, limit int64) ([]byte, error) {
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ELOOP) {
		return nil, errNotMetadata
	}
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || int(st.Uid) != os.Geteuid() || uint32(st.Mode)&0022 != 0 || st.Size > limit {
		return nil, errNotMetadata
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errNotMetadata
	}
	return data, nil
}

// writeMetadata replaces name atomically and durably.
func writeMetadata(dir int, name string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	temporary := ".cleanup-" + rand.Text()
	fd, err := unix.Openat(dir, temporary, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), temporary)
	defer unix.Unlinkat(dir, temporary, 0)
	_, err = f.Write(append(data, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := unix.Renameat(dir, temporary, dir, name); err != nil {
		return err
	}
	return unix.Fsync(dir)
}
