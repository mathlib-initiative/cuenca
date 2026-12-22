package cacheoutbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/artifactio"
	"github.com/mathlib-initiative/cuenca/go/internal/diskspace"
	"golang.org/x/sys/unix"
)

const (
	// RequestLimit bounds one encoded request and one encoded response.
	RequestLimit = 1024 * 1024
	// LocateLimit and UploadLimit bound the items of one request.
	LocateLimit = 256
	UploadLimit = 128
	// UploadBytes bounds the sum of artifact sizes in one upload request.
	UploadBytes = artifactio.MaxSize
	// MaxArtifactBytes bounds one native archive.
	MaxArtifactBytes = artifactio.MaxSize
	// UploadConcurrency bounds simultaneous frozen files and PUT requests.
	UploadConcurrency = 8
)

// LockFile is the lock of an outbox directory. A worker holds it shared
// from the link of an archive to the commit of its receipt, and cleanup
// holds it exclusively, so cleanup never sees an archive whose receipt is
// still to come.
const LockFile = "cuenca.lock"

// TemporaryArchive and TemporaryReceipt start the names of the files that a
// worker writes before it links them; cleanup removes such a file after
// diskspace.RecordLifetime.
const (
	TemporaryArchive = ".cache-upload-"
	TemporaryReceipt = ".cache-receipt-"
)

// Lock takes the lock of the outbox directory open as dir, shared or
// exclusive. It waits until ctx ends.
func Lock(ctx context.Context, dir int, exclusive bool) (*os.File, error) {
	fd, err := unix.Openat(dir, LockFile, unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), LockFile)
	how := unix.LOCK_SH
	if exclusive {
		how = unix.LOCK_EX
	}
	for {
		err := unix.Flock(fd, how|unix.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Operations of the cache outbox, for the cache service (the role cache).
const (
	Locate  = "locate"
	Upload  = "upload"
	Cleanup = "cleanup"
)

// ErrInvalidRequest marks a request that the caller must not repeat unchanged.
var ErrInvalidRequest = errors.New("invalid publisher request")

var (
	archiveName = regexp.MustCompile(`^[a-f0-9]{16}\.ltar$`)
	attemptName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
)

// Outbox operates on STATE/cache-outbox/ENVIRONMENT, the directory that this
// host gives its workers, and on private upload scratch STATE/cache-upload-tmp.
type Outbox struct {
	config   Config
	state    string
	client   *http.Client
	delays   []time.Duration
	deletes  int
	receipts int
	entries  int
	metadata int64
	// report receives the result of each cleanup (ReportTo).
	report func(diskspace.Run)
}

// New binds the host owner's policy to the host state directory. It removes
// frozen copies that a previous process left after a crash.
func New(config Config, state string) (*Outbox, error) {
	if !buildcontext.CacheKeyValid(config.CacheKey) {
		return nil, fmt.Errorf("invalid cache key")
	}
	if err := config.Validate(); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(state) || filepath.Clean(state) != state {
		return nil, fmt.Errorf("publisher host state must be absolute and clean")
	}
	o := &Outbox{config: config, state: state, client: newClient(), delays: retryDelays,
		deletes: maxDeletes, receipts: maxReceipts, entries: maxEntries, metadata: maxMetadata, report: func(diskspace.Run) {}}
	scratch, err := o.openScratch()
	if err != nil {
		return nil, err
	}
	defer unix.Close(scratch)
	if err := purge(scratch); err != nil {
		return nil, fmt.Errorf("upload scratch cleanup: %w", err)
	}
	return o, nil
}

// Directory is the outbox that the host's workers must use.
func (o *Outbox) Directory() string {
	return filepath.Join(o.state, "cache-outbox", o.config.CacheKey)
}

// CacheKey is the build environment of this outbox.
func (o *Outbox) CacheKey() string { return o.config.CacheKey }

type request struct {
	Operation string                     `json:"operation"`
	CacheKey  string                     `json:"cache_key"`
	Items     map[string]json.RawMessage `json:"items"`
}

// Handle performs one encoded operation and returns its encoded answer. An
// error wrapping ErrInvalidRequest names a malformed or out-of-scope request;
// other errors are local or remote failures. Errors never contain signed URLs.
func (o *Outbox) Handle(ctx context.Context, operation string, body []byte) ([]byte, error) {
	if len(body) > RequestLimit {
		return nil, ErrInvalidRequest
	}
	var r request
	if decodeExact(body, &r, []string{"operation", "cache_key", "items"}) != nil ||
		r.Operation != operation || r.CacheKey != o.config.CacheKey || r.Items == nil {
		return nil, ErrInvalidRequest
	}
	var answer any
	var err error
	switch operation {
	case Locate:
		answer, err = o.locate(r.Items)
	case Upload:
		answer, err = o.upload(ctx, r.Items)
	case Cleanup:
		answer, err = o.cleanup(ctx, r.Items)
	default:
		return nil, ErrInvalidRequest
	}
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(answer)
	if err != nil || len(data) > RequestLimit {
		return nil, fmt.Errorf("publisher answer exceeds bound")
	}
	return data, nil
}

func invalid(reason string) error { return fmt.Errorf("%w: %s", ErrInvalidRequest, reason) }

type locateItem struct {
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// locate reports which archives this outbox holds with the expected size. A
// link, a special file or a size mismatch is not a located archive.
func (o *Outbox) locate(items map[string]json.RawMessage) (map[string]bool, error) {
	if len(items) > LocateLimit {
		return nil, invalid("too many items")
	}
	wanted := make(map[string]locateItem, len(items))
	for name, raw := range items {
		var item locateItem
		if !archiveName.MatchString(name) || decodeExact(raw, &item, []string{"bytes", "sha256"}) != nil ||
			!validArtifact(item.SHA256, item.Bytes) {
			return nil, invalid("invalid locate descriptor")
		}
		wanted[name] = item
	}
	answer := make(map[string]bool, len(items))
	for name := range wanted {
		answer[name] = false
	}
	if len(items) == 0 {
		return answer, nil
	}
	dir, err := o.openOutbox(false)
	if errors.Is(err, unix.ENOENT) {
		return answer, nil
	}
	if err != nil {
		return nil, err
	}
	defer unix.Close(dir)
	for name, item := range wanted {
		var st unix.Stat_t
		err := unix.Fstatat(dir, item.SHA256+".ltar", &st, unix.AT_SYMLINK_NOFOLLOW)
		if errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("outbox archive unavailable")
		}
		answer[name] = st.Mode&unix.S_IFMT == unix.S_IFREG && st.Size == item.Bytes
	}
	return answer, nil
}

func validArtifact(sha string, size int64) bool {
	return shaPattern.MatchString(sha) && size > 0 && size <= MaxArtifactBytes
}

const directoryFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

// openPath opens every component of an absolute clean path without following
// a symbolic link.
func openPath(path string) (int, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return -1, fmt.Errorf("path must be absolute and clean")
	}
	fd, err := unix.Open("/", directoryFlags, 0)
	if err != nil {
		return -1, err
	}
	for part := range strings.SplitSeq(path, "/") {
		if part == "" {
			continue
		}
		next, err := unix.Openat(fd, part, directoryFlags, 0)
		unix.Close(fd)
		if err != nil {
			return -1, err
		}
		fd = next
	}
	return fd, nil
}

// owned requires this process's user and none of the forbidden mode bits.
func owned(fd int, forbidden uint32) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if int(st.Uid) != os.Geteuid() || uint32(st.Mode)&forbidden != 0 {
		return fmt.Errorf("outbox directory ownership differs")
	}
	return nil
}

// privateDirectory opens, and optionally creates, a 0700 directory of this
// user below parent.
func privateDirectory(parent int, name string, create bool) (int, error) {
	if create {
		if err := unix.Mkdirat(parent, name, 0700); err != nil && !errors.Is(err, unix.EEXIST) {
			return -1, err
		}
	}
	fd, err := unix.Openat(parent, name, directoryFlags, 0)
	if err != nil {
		return -1, err
	}
	if err := owned(fd, 0077); err != nil {
		unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

func (o *Outbox) openState() (int, error) {
	fd, err := openPath(o.state)
	if err != nil {
		return -1, fmt.Errorf("publisher host state unavailable: %w", err)
	}
	if err := owned(fd, 0022); err != nil {
		unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

// openOutbox opens STATE/cache-outbox/ENVIRONMENT. Without create, a missing
// directory returns an error wrapping ENOENT.
func (o *Outbox) openOutbox(create bool) (int, error) {
	fd, err := o.openState()
	if err != nil {
		return -1, err
	}
	for _, name := range []string{"cache-outbox", o.config.CacheKey} {
		next, err := privateDirectory(fd, name, create)
		unix.Close(fd)
		if err != nil {
			return -1, err
		}
		fd = next
	}
	return fd, nil
}

func (o *Outbox) openScratch() (int, error) {
	fd, err := o.openState()
	if err != nil {
		return -1, err
	}
	defer unix.Close(fd)
	return privateDirectory(fd, "cache-upload-tmp", true)
}

// readDirectory calls each for the entry names of an open directory and
// returns errEntryLimit after limit names. It reads through a new
// close-on-exec descriptor with its own offset, so every call lists the
// whole directory and dir's offset does not change.
func readDirectory(dir int, limit int, each func(name string) error) error {
	fd, err := unix.Openat(dir, ".", directoryFlags, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), "outbox")
	defer f.Close()
	for count := 0; ; {
		names, err := f.Readdirnames(1024)
		for _, name := range names {
			count++
			if count > limit {
				return errEntryLimit
			}
			if err := each(name); err != nil {
				return err
			}
		}
		if err != nil {
			if errors.Is(err, errEOF) {
				return nil
			}
			return err
		}
	}
}
