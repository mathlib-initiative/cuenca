// Package attempt keeps the attempts of one machine. An attempt is one build
// that a caller asked this machine to run as the head.
//
// Two processes use an attempt's directory. The host service accepts the
// attempt, writes its record, and answers questions about it. The build of
// the attempt runs in a process of its own, which a unit of the host starts
// from the start file that the host service leaves. The two agree through
// files:
//
//	records/<name>/record.json  what to run; never changes
//	records/<name>/lock         held by the build's process while it lives
//	records/<name>/started      the build's process took the attempt
//	records/<name>/ended        the attempt is over and will not run (again)
//	records/<name>/cancel       a cancellation was asked
//	records/<name>/admission.json  the late workers; the list only grows (Admit)
//	records/<name>/result/      the build's result directory
//	start/<name>                the start file: the host is to start the process
//	tombstones/<name>           the attempt was removed; the name is used up
//	version                     the format of the store (StoreVersion)
//
// Whoever holds the lock decides. The build's process takes the lock
// before it writes "started", and keeps it. Anyone who finds the lock free
// knows that no process runs the attempt, and may then write "ended": after
// "started", because the process is gone; before it, because the attempt was
// cancelled or the time to start it has passed. A process that takes the
// lock and finds "ended" does not run. So an attempt runs at most once, and
// an attempt that is reported as ended never runs later.
package attempt

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/diaglog"
	"github.com/mathlib-initiative/cuenca/go/internal/frontend"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
	"golang.org/x/sys/unix"
)

// Version is the format of Spec and Record.
const Version = 3

// StoreVersion is the format of the store's directories and files.
const StoreVersion = 1

// The limits of the files that the store reads. The attempt's Lake build runs as
// the user that owns the attempt's directory, so it can shape every file
// there.
const (
	// MaxRecordBytes bounds record.json, and MaxResultBytes bounds
	// result.json.
	MaxRecordBytes = 1 << 20
	MaxResultBytes = 1 << 20
	// MaxRuntimeLogFiles bounds the count of files of the runtime logs. A
	// build writes a log for each of its workers (workspace.MaxWorkers at
	// most), and five more.
	MaxRuntimeLogFiles = 128
)

// The refusals of the store.
var (
	// ErrInvalid: the attempt is wrong as it is.
	ErrInvalid = errors.New("invalid attempt")
	// ErrConflict: the name belongs to an attempt with other content.
	ErrConflict = errors.New("the name belongs to another attempt")
	// ErrFull: the machine runs as many attempts as it takes.
	ErrFull = errors.New("the machine takes no more attempts at the moment")
	// ErrRunning: the operation needs an attempt that has ended.
	ErrRunning = errors.New("the attempt has not ended")
	// ErrOver: the attempt is over and does not run.
	ErrOver = errors.New("the attempt is over")
	// ErrUnknown: the store has no attempt of this name. It also matches
	// os.ErrNotExist; a file that the store misses for another reason does
	// not match ErrUnknown.
	ErrUnknown error = unknown{}
	// ErrUsed: the name belonged to an attempt that was removed.
	ErrUsed = errors.New("the name was used by an attempt that was removed")
	// errDamaged: the record of the attempt cannot be read. Such an attempt
	// starts no process; Inspect reports it by its lock alone.
	errDamaged = errors.New("the record of the attempt cannot be read")
	// errNotRegular: a file that the store reads is a link, a directory or
	// a special file.
	errNotRegular = errors.New("not a regular file")
)

type unknown struct{}

func (unknown) Error() string        { return "no such attempt" }
func (unknown) Is(target error) bool { return target == os.ErrNotExist }

var name = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// ValidName reports whether s can name an attempt, a build or a machine.
func ValidName(s string) bool { return name.MatchString(s) }

// MaxDeadline is the longest deadline of an attempt.
const MaxDeadline = 24 * time.Hour

// Spec says what one attempt runs. It holds no build decision: the Lake
// arguments pass through to Lake.
type Spec struct {
	Frontend frontend.Name `json:"frontend,omitempty"`
	Version  int           `json:"version"`
	// Name is the attempt's name. The machine runs it at most once. While it
	// keeps the record, a start with the same name gets that attempt or
	// ErrConflict. For TombstoneLifetime after the removal a start gets ErrUsed.
	Name string `json:"name"`
	// SourceFormat and SourceSHA256 name the frozen source object. The caller
	// stores it on the machine before the start.
	SourceFormat string `json:"source_format"`
	SourceSHA256 string `json:"source_sha256"`
	// CacheKey must be the machine's.
	ToolchainSHA256 string `json:"toolchain_sha256"`
	CacheKey        string `json:"cache_key"`
	// Project is the controller's name of the project. A machine with
	// per-project native cache profiles selects the profile by it and refuses
	// an attempt without one. A record can omit it.
	Project     string `json:"project,omitempty"`
	WorkerCache bool   `json:"worker_cache,omitempty"`
	// CriticalPath passes the available slot budget to the driver.
	CriticalPath  bool     `json:"critical_path,omitempty"`
	LakeArguments []string `json:"lake_arguments"`
	CleanProject  bool     `json:"clean_project,omitempty"`
	// Publish says that the attempt publishes the project's native cache:
	// it builds a pushed commit that the controller trusts, not a patch.
	// The build then keeps its head workspace for the publication, also when
	// Lake ran to its end with failed jobs; the release of the attempt frees
	// it. An attempt without it leaves only its log and its outcome. The
	// machine's record of the attempt carries the fact, so the host decides
	// by it whether the head can become a trusted template.
	Publish bool `json:"publish,omitempty"`
	// Session names the build session that the attempt belongs to. The
	// build starts from the session's last good state (its template scope)
	// and keeps its head as a publishing attempt does. At the release the
	// host seals the head in the scope of the session (hostservice
	// sealScope) and keeps it as the session's live workspace. Such an
	// attempt never publishes.
	Session string `json:"session,omitempty"`
	// RetryMapSHA256 names the source object of the retry map that the
	// caller stored on the machine for an infrastructure retry of a
	// publishing request (retrymap). The build imports its rows into its
	// isolated cache view only; a missing or invalid object is a cache miss.
	RetryMapSHA256 string `json:"retry_map_sha256,omitempty"`
	// DeadlineSeconds bounds the attempt, counted from its acceptance.
	DeadlineSeconds int `json:"deadline_seconds"`
	// Workers names the machines that give a worker host to the attempt.
	// The machine knows their addresses.
	Workers []string `json:"workers,omitempty"`
	// WorkerSlots is how many compiler slots the build asks of each of
	// Workers. The caller has reserved them there. Zero leaves the count to
	// this machine's own configuration.
	WorkerSlots int `json:"worker_slots,omitempty"`
	// WorkerSlotsByHost gives each worker host its reserved slot count when
	// the counts differ. It requires an entry for every host in Workers.
	WorkerSlotsByHost map[string]int `json:"worker_slots_by_host,omitempty"`
	// MaxLateWorkers and MaxLateSlots bound the worker hosts that join the
	// running attempt (Admit) and the sum of their slots. The build sizes
	// Lake's job pool and scheduler budget with them before Lake starts.
	MaxLateWorkers int `json:"max_late_workers,omitempty"`
	MaxLateSlots   int `json:"max_late_slots,omitempty"`
}

// Validate checks what the machine can check without its own state.
func (s Spec) Validate() error {
	fail := func(text string) error { return fmt.Errorf("%w: %s", ErrInvalid, text) }
	if err := s.Frontend.Validate(); err != nil {
		return fail(err.Error())
	}
	switch {
	case s.Version != Version:
		return fail("unknown version")
	case !ValidName(s.Name):
		return fail("invalid name")
	case s.SourceFormat == "" || !buildcontext.DigestValid(s.SourceSHA256):
		return fail("invalid source")
	case !buildcontext.CacheKeyValid(s.CacheKey) || !buildcontext.DigestValid(s.ToolchainSHA256):
		return fail("invalid cache identity")
	case s.Project != "" && !ValidName(s.Project):
		return fail("invalid project name")
	case s.Session != "" && (!ValidName(s.Session) || s.Project == "" || s.Publish):
		return fail("a session attempt needs a valid session name and a project, and does not publish")
	case s.CleanProject && !s.WorkerCache:
		// The build also requires the native cache (buildrun).
		return fail("clean_project requires worker_cache")
	case s.RetryMapSHA256 != "" && (!buildcontext.DigestValid(s.RetryMapSHA256) || !s.Publish || !s.WorkerCache || s.CleanProject || s.Session != "" || s.Project == ""):
		return fail("a retry map needs a publishing worker-cache attempt of a project, not clean and not in a session")
	case s.DeadlineSeconds < 1 || time.Duration(s.DeadlineSeconds)*time.Second > MaxDeadline:
		return fail("invalid deadline")
	case len(s.Workers) > workspace.MaxWorkers || len(s.LakeArguments) > 256:
		return fail("too many workers or arguments")
	case s.WorkerSlots < 0 || s.WorkerSlots > 1024 || (s.WorkerSlots > 0 && len(s.Workers) == 0):
		return fail("invalid worker slots")
	case len(s.WorkerSlotsByHost) > 0 && (s.WorkerSlots != 0 || len(s.WorkerSlotsByHost) != len(s.Workers)):
		return fail("invalid worker slots by host")
	case s.MaxLateWorkers < 0 || s.MaxLateSlots < 0 || (s.MaxLateWorkers == 0) != (s.MaxLateSlots == 0) ||
		s.MaxLateSlots > 1024*s.MaxLateWorkers || len(s.Workers)+s.MaxLateWorkers > workspace.MaxWorkers:
		return fail("invalid late worker ceilings")
	}
	seen := map[string]bool{}
	for _, w := range s.Workers {
		if !ValidName(w) || seen[w] {
			return fail("invalid worker names")
		}
		if len(s.WorkerSlotsByHost) > 0 {
			if slots := s.WorkerSlotsByHost[w]; slots < 1 || slots > 1024 {
				return fail("invalid worker slots by host")
			}
		}
		seen[w] = true
	}
	for _, a := range s.LakeArguments {
		if a == "" || len(a) > 1024 || strings.ContainsRune(a, 0) {
			return fail("invalid Lake argument")
		}
	}
	return nil
}

// Record is an accepted attempt as the store keeps it.
type Record struct {
	Spec Spec `json:"spec"`
	// Accepted is when the machine took the attempt. The attempt's deadline
	// counts from here, on this machine's clock.
	Accepted time.Time `json:"accepted"`
	// StartBy is the last moment at which a process may take the attempt.
	StartBy time.Time `json:"start_by"`
}

// Deadline is the moment at which the attempt must have ended.
func (r Record) Deadline() time.Time {
	return r.Accepted.Add(time.Duration(r.Spec.DeadlineSeconds) * time.Second)
}

// The states of an attempt on its machine.
const (
	// StateStarting: accepted, and no process has taken it yet.
	StateStarting = "starting"
	// StateRunning: a process holds it.
	StateRunning = "running"
	// StateEnded: it is over. The result says how, when there is one.
	StateEnded = "ended"
)

// Status is the machine's answer about one attempt.
type Status struct {
	Name     string    `json:"name"`
	State    string    `json:"state"`
	Accepted time.Time `json:"accepted"`
	// Result is the build's result.json, for an ended attempt that left
	// one: a regular file of at most MaxResultBytes with valid JSON. A
	// build that was killed leaves the state it last wrote, or nothing;
	// the caller decides what counts.
	Result json.RawMessage `json:"result,omitempty"`
}

// Store is the attempt store of one machine. Several processes can open the
// same directory.
type Store struct {
	root string
	// StartLimit is how long after its acceptance an attempt may start.
	StartLimit time.Duration
	// MaxRunningAttempts bounds the attempts that have not ended.
	MaxRunningAttempts int
	// Now is the clock; a test replaces it.
	Now func() time.Time
	// inspecting serializes the inspections of this process. Without it, an
	// inspection reads the lock that another inspection holds as a process
	// that runs the attempt.
	inspecting sync.Mutex
}

// TombstoneLifetime is how long the store keeps the tombstone of a removed
// attempt. A start that was sent before the removal cannot arrive later than
// this.
const TombstoneLifetime = 48 * time.Hour

// DefaultStartLimit covers the host's unit and the start of a container.
const DefaultStartLimit = 2 * time.Minute

// Open opens, and makes if needed, the store at root. A directory that is
// missing or empty becomes a new store. A store of another StoreVersion, and
// a directory with content and no version file, are refused.
func Open(root string) (*Store, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := openVersion(root, StoreVersion); err != nil {
		return nil, err
	}
	for _, dir := range []string{root, filepath.Join(root, "records"), filepath.Join(root, "start"), filepath.Join(root, "tombstones")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
	}
	return &Store{root: root, StartLimit: DefaultStartLimit, MaxRunningAttempts: 1, Now: time.Now}, nil
}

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
			return fmt.Errorf("the attempt store %s has content and no version file; this program reads version %d", root, version)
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
		return fmt.Errorf("the attempt store %s has the format version %q; this program reads version %d", root, got, version)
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

// openRegular opens a regular file to read it. It follows no link in the
// last part of the path and does not wait for the writer of a FIFO. A link
// and any other kind of file give an error that wraps errNotRegular.
func openRegular(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ELOOP) {
		return nil, fmt.Errorf("%s: %w", path, errNotRegular)
	}
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s: %w", path, errNotRegular)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// readRegular reads a regular file of at most limit bytes. It reads no more
// than that, also from a file that grows while it reads.
func readRegular(path string, limit int64) ([]byte, error) {
	f, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = fmt.Errorf("%s is larger than %d bytes", path, limit)
	}
	return b, err
}

func (s *Store) dir(name string) string { return filepath.Join(s.root, "records", name) }

// StartDirectory holds one empty file for each attempt that the host is to
// start. The host removes a file when it has started the attempt's unit.
func (s *Store) StartDirectory() string { return filepath.Join(s.root, "start") }

// ResultDirectory is the build's result directory. The build makes it.
func (s *Store) ResultDirectory(name string) string { return filepath.Join(s.dir(name), "result") }

// CancelFile exists once a cancellation was asked.
func (s *Store) CancelFile(name string) string { return filepath.Join(s.dir(name), "cancel") }

// LogFile is the build log of the attempt.
func (s *Store) LogFile(name string) string {
	return filepath.Join(s.ResultDirectory(name), "build.log")
}

// OpenLog opens the build log of the attempt. A log that is missing, a link
// or not a regular file gives an error that wraps os.ErrNotExist.
func (s *Store) OpenLog(name string) (*os.File, error) {
	f, err := openRegular(s.LogFile(name))
	if errors.Is(err, errNotRegular) {
		err = fmt.Errorf("%w: %w", os.ErrNotExist, err)
	}
	return f, err
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// mark makes an empty file. It syncs the file and its directory before it
// returns, so an answer that depends on a mark holds after a power loss.
func mark(path string) error {
	return markFrom(filepath.Dir(path), ".mark-*", path)
}

// markFrom is mark with its temporary file in dir, under pattern. dir must be
// on the filesystem of path.
func markFrom(dir, pattern, path string) error {
	if exists(path) {
		return nil
	}
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = f.Sync()
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err == nil {
		err = syncDir(filepath.Dir(path))
	}
	return err
}

// lockStore takes the store's own lock, which makes the count of the attempts
// and the arrival of a new one a single step for every process.
func (s *Store) lockStore() (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(s.root, "lock"), os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// Load reads the record of an attempt. An unknown attempt gives an error
// that wraps os.ErrNotExist. A record that is a link, not a regular file,
// longer than MaxRecordBytes or not valid gives an error that wraps
// errDamaged.
func (s *Store) Load(name string) (Record, error) {
	var record Record
	if !ValidName(name) {
		return record, fmt.Errorf("attempt %q: %w", name, ErrUnknown)
	}
	b, err := readRegular(filepath.Join(s.dir(name), "record.json"), MaxRecordBytes)
	if errors.Is(err, os.ErrNotExist) {
		return record, fmt.Errorf("attempt %s: %w", name, ErrUnknown)
	}
	if err == nil {
		err = buildcontext.Decode(bytes.NewReader(b), &record)
	}
	if err != nil {
		return record, fmt.Errorf("attempt %s: %w: %w", name, errDamaged, err)
	}
	return record, nil
}

// Accept takes an attempt and asks the host to start it. An attempt of the
// same name and content that is there already is returned as it is, so a
// caller that lost the answer can send the attempt again.
//
// ctx is the caller's. Accept checks it before the record appears, so a
// caller that has gone away gets no new attempt.
func (s *Store) Accept(ctx context.Context, spec Spec) (Status, error) {
	if err := spec.Validate(); err != nil {
		return Status{}, err
	}
	held, err := s.lockStore()
	if err != nil {
		return Status{}, err
	}
	defer held.Close()
	if record, err := s.Load(spec.Name); err == nil {
		if !reflect.DeepEqual(normal(record.Spec), normal(spec)) {
			return Status{}, fmt.Errorf("attempt %s: %w", spec.Name, ErrConflict)
		}
		status, err := s.Inspect(spec.Name)
		if err == nil && status.State == StateStarting {
			// The machine can stop between the record and the start
			// file. This writes the start file again.
			err = s.writeStartFile(spec.Name)
		}
		return status, err
	} else if !errors.Is(err, ErrUnknown) {
		return Status{}, err
	}
	if exists(filepath.Join(s.root, "tombstones", spec.Name)) {
		return Status{}, fmt.Errorf("attempt %s: %w", spec.Name, ErrUsed)
	}
	s.pruneTombstones()
	active, err := s.Active()
	if err != nil {
		return Status{}, err
	}
	if len(active) >= s.MaxRunningAttempts {
		return Status{}, ErrFull
	}
	now := s.Now().UTC()
	record := Record{Spec: spec, Accepted: now, StartBy: now.Add(min(s.StartLimit, time.Duration(spec.DeadlineSeconds)*time.Second))}
	// The directory appears with its record in one step.
	staging, err := os.MkdirTemp(filepath.Join(s.root, "records"), accepting)
	if err != nil {
		return Status{}, err
	}
	defer os.RemoveAll(staging)
	b, err := json.Marshal(record)
	if err != nil {
		return Status{}, err
	}
	for file, content := range map[string][]byte{"record.json": b, "lock": nil} {
		f, err := os.OpenFile(filepath.Join(staging, file), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return Status{}, err
		}
		_, err = f.Write(content)
		if err == nil {
			err = f.Sync()
		}
		if e := f.Close(); err == nil {
			err = e
		}
		if err != nil {
			return Status{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return Status{}, err
	}
	if err := os.Rename(staging, s.dir(spec.Name)); err != nil {
		return Status{}, err
	}
	if err := syncDir(filepath.Join(s.root, "records")); err != nil {
		return Status{}, err
	}
	if err := s.writeStartFile(spec.Name); err != nil {
		return Status{}, err
	}
	return Status{Name: spec.Name, State: StateStarting, Accepted: record.Accepted}, nil
}

// normal gives omitted fields and their explicit defaults the same value, so
// that equivalent specs compare equal.
func normal(s Spec) Spec {
	s.Frontend = s.Frontend.Effective()
	if len(s.Workers) == 0 {
		s.Workers = nil
	}
	if len(s.WorkerSlotsByHost) == 0 {
		s.WorkerSlotsByHost = nil
	}
	if len(s.LakeArguments) == 0 {
		s.LakeArguments = nil
	}
	return s
}

// writeStartFile makes the start file through a temporary file in the store's
// root. The host removes every entry of the start directory that does not
// name an attempt, also a temporary file before its rename. The caller holds
// the store's lock, so pruneTombstones deletes no temporary file at work.
func (s *Store) writeStartFile(name string) error {
	return markFrom(s.root, starting+"*", filepath.Join(s.StartDirectory(), name))
}

// Inspect reports the state of an attempt. It also records the end of an
// attempt whose process is gone or will not come.
func (s *Store) Inspect(name string) (Status, error) {
	record, err := s.Load(name)
	// A record that cannot be read starts no process. Its attempt still
	// counts while a process holds it, and it is over when none does, so
	// that it can be released.
	damaged := errors.Is(err, errDamaged)
	if err != nil && !damaged {
		return Status{}, err
	}
	status := Status{Name: name, Accepted: record.Accepted}
	dir := s.dir(name)
	s.inspecting.Lock()
	defer s.inspecting.Unlock()
	if !exists(filepath.Join(dir, "ended")) {
		lock, err := buildcontext.Lock(filepath.Join(dir, "lock"), true, false)
		if err != nil {
			if !errors.Is(err, unix.EWOULDBLOCK) {
				return status, err
			}
			// A process holds the attempt. Before its "started" it only
			// decides whether to run.
			status.State = StateRunning
			if !exists(filepath.Join(dir, "started")) {
				status.State = StateStarting
			}
			return status, nil
		}
		defer lock.Close()
		// No process holds the attempt, and none can take it while this
		// call holds the lock.
		over := damaged || exists(filepath.Join(dir, "started")) || exists(filepath.Join(dir, "cancel")) || s.Now().After(record.StartBy)
		if !over && !exists(filepath.Join(dir, "ended")) {
			status.State = StateStarting
			return status, nil
		}
		if err := mark(filepath.Join(dir, "ended")); err != nil {
			return status, err
		}
	}
	status.State = StateEnded
	// A result that cannot be read, a link, a special file, a file longer
	// than MaxResultBytes and a file that is not JSON count as no result.
	b, err := readRegular(filepath.Join(s.ResultDirectory(name), "result.json"), MaxResultBytes)
	if err == nil && json.Valid(b) {
		status.Result = b
	}
	return status, nil
}

// Cancel asks an attempt to stop as a cancellation. An attempt that has not
// started never starts. An attempt whose record cannot be read gets the
// cancel mark too: its process, if one holds it, reads the mark.
func (s *Store) Cancel(name string) (Status, error) {
	if _, err := s.Load(name); err != nil && !errors.Is(err, errDamaged) {
		return Status{}, err
	}
	if err := mark(s.CancelFile(name)); err != nil {
		// A removal at the same time takes the directory away.
		if _, gone := s.Load(name); errors.Is(gone, ErrUnknown) {
			return Status{}, gone
		}
		return Status{}, err
	}
	return s.Inspect(name)
}

// Active lists the attempts that have not ended, by name.
func (s *Store) Active() ([]Status, error) {
	entries, err := os.ReadDir(filepath.Join(s.root, "records"))
	if err != nil {
		return nil, err
	}
	active := []Status{}
	for _, e := range entries {
		if !ValidName(e.Name()) {
			continue
		}
		status, err := s.Inspect(e.Name())
		if errors.Is(err, ErrUnknown) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if status.State != StateEnded {
			active = append(active, status)
		}
	}
	sort.Slice(active, func(i, j int) bool { return active[i].Name < active[j].Name })
	return active, nil
}

// OpenCacheFile exposes only complete native cache evidence from an ended attempt.
// Unlike diagnostic logs, these files must never be truncated.
func (s *Store) OpenCacheFile(name, kind string) (*os.File, int64, error) {
	status, err := s.Inspect(name)
	if err != nil {
		return nil, 0, err
	}
	if status.State != StateEnded {
		return nil, 0, ErrRunning
	}
	file, limit := "", int64(0)
	switch kind {
	case "outputs":
		file, limit = "lake-outputs.jsonl", 128<<20
	case "profile":
		file, limit = "lake-cache-profile.json", 1<<20
	default:
		return nil, 0, ErrInvalid
	}
	f, err := openRegular(filepath.Join(s.ResultDirectory(name), file))
	if err != nil {
		return nil, 0, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	if info.Size() > limit {
		f.Close()
		return nil, 0, fmt.Errorf("%w: native cache evidence exceeds its bound", ErrInvalid)
	}
	return f, info.Size(), nil
}

// MaxRuntimeLogBytes bounds one file of the runtime logs. A longer log gives
// its end.
const MaxRuntimeLogBytes = 64 << 20

// RuntimeLogs writes the runtime logs of an ended attempt as a tar
// stream: the regular log files of the result directory but the build log
// (the coordinator's, the workers', the stubs'), at most MaxRuntimeLogFiles of
// them, by name. A file longer than MaxRuntimeLogBytes gives its last bytes
// under the name with ".tail".
func (s *Store) RuntimeLogs(name string, w io.Writer) error {
	status, err := s.Inspect(name)
	if err != nil {
		return err
	}
	if status.State != StateEnded {
		return fmt.Errorf("attempt %s: %w", name, ErrRunning)
	}
	// The directory is read in parts, so that a directory with very many
	// files costs no more memory than the limit.
	var logs []string
	dir, err := os.Open(s.ResultDirectory(name))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if dir != nil {
		defer dir.Close()
		for len(logs) < MaxRuntimeLogFiles {
			entries, err := dir.ReadDir(256)
			for _, e := range entries {
				if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".log") && e.Name() != "build.log" && len(logs) < MaxRuntimeLogFiles {
					logs = append(logs, e.Name())
				}
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}
		}
	}
	sort.Strings(logs)
	archive := tar.NewWriter(w)
	for _, log := range logs {
		if err := addFile(archive, filepath.Join(s.ResultDirectory(name), log), log); err != nil {
			return err
		}
	}
	return archive.Close()
}

// addFile adds a regular file to the archive, at most MaxRuntimeLogBytes of
// it. A file that is gone, or that is a link or a special file, is left out.
func addFile(archive *tar.Writer, path, name string) error {
	f, err := openRegular(path)
	if errors.Is(err, errNotRegular) || os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	view, err := diaglog.OpenView(path)
	if err != nil {
		return err
	}
	defer view.Close()
	if view.Managed {
		if err := archive.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: view.Size, ModTime: view.ModTime, Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		_, err = io.CopyN(archive, view, view.Size)
		return err
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	if size > MaxRuntimeLogBytes {
		if _, err := f.Seek(size-MaxRuntimeLogBytes, io.SeekStart); err != nil {
			return err
		}
		size, name = MaxRuntimeLogBytes, name+".tail"
	}
	if err := archive.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: size, ModTime: info.ModTime(), Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	_, err = io.CopyN(archive, f, size)
	return err
}

// Remove deletes an ended attempt with its result and its log, and uses its
// name up. An unknown attempt is no error; its name is used up too.
func (s *Store) Remove(name string) error {
	if !ValidName(name) {
		return nil
	}
	// Accept holds the same lock from its check of the tombstone to the
	// record. So a start of this name either made its record before this
	// call reads it, or finds the tombstone.
	held, err := s.lockStore()
	if err != nil {
		return err
	}
	err = s.moveAside(name)
	held.Close()
	// The files go after the lock: a result can hold archives of several
	// gigabytes, and every start waits for the lock.
	s.deleteRemoved()
	return err
}

// moveAside uses the name up and takes the attempt's directory out of the
// records. The caller holds the store's lock.
func (s *Store) moveAside(name string) error {
	status, err := s.Inspect(name)
	if err != nil && !errors.Is(err, ErrUnknown) {
		return err
	}
	if err == nil && status.State != StateEnded {
		return fmt.Errorf("attempt %s: %w", name, ErrRunning)
	}
	// The tombstone comes before the record goes, and also when there is no
	// record. So a start of this attempt that arrives late finds the name
	// used and does not make the attempt after its release.
	s.pruneTombstones()
	if e := mark(filepath.Join(s.root, "tombstones", name)); e != nil {
		return e
	}
	if err != nil {
		return nil
	}
	if err := os.Remove(filepath.Join(s.StartDirectory(), name)); err != nil && !os.IsNotExist(err) {
		return err
	}
	// One rename takes the directory out of the records, so deleteRemoved
	// can delete a directory that was moved aside at any time.
	records := filepath.Join(s.root, "records")
	if err := os.Rename(s.dir(name), filepath.Join(records, movedAside+name)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return syncDir(records)
}

// The records directory holds two kinds of entries that are not attempts:
// the record that Accept writes before it gives it its name, and the
// directory of a removed attempt before its files are deleted.
const (
	accepting  = ".new-"
	movedAside = ".removed-"
)

// starting begins the name of the temporary file of a start file in the
// store's root.
const starting = ".start-"

// deleteRemoved deletes the directories of removed attempts, also the ones
// that a stopped process left. It needs no lock: nothing reads a directory
// that was moved aside.
func (s *Store) deleteRemoved() {
	s.clear(movedAside)
}

func (s *Store) clear(prefix string) {
	records := filepath.Join(s.root, "records")
	entries, err := os.ReadDir(records)
	if err != nil {
		return
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) {
			_ = os.RemoveAll(filepath.Join(records, e.Name()))
		}
	}
}

// pruneTombstones deletes the tombstones of attempts that were removed long
// ago, and the records and temporary start files that a stopped process left
// before they had a name. The caller holds the store's lock, so no Accept is
// at work on such a record or file.
func (s *Store) pruneTombstones() {
	s.clear(accepting)
	if leftovers, err := os.ReadDir(s.root); err == nil {
		for _, e := range leftovers {
			if strings.HasPrefix(e.Name(), starting) {
				_ = os.Remove(filepath.Join(s.root, e.Name()))
			}
		}
	}
	entries, err := os.ReadDir(filepath.Join(s.root, "tombstones"))
	if err != nil {
		return
	}
	for _, e := range entries {
		if info, err := e.Info(); err == nil && s.Now().Sub(info.ModTime()) > TombstoneLifetime {
			_ = os.Remove(filepath.Join(s.root, "tombstones", e.Name()))
		}
	}
}

// Run is an attempt that this process holds.
type Run struct {
	Record Record
	store  *Store
	lock   *os.File
}

// Begin takes an attempt for this process. It fails with ErrOver when the
// attempt has run, was cancelled, or is too late to start; the attempt is
// then recorded as ended. The caller runs the build and calls End.
func (s *Store) Begin(name string) (*Run, error) {
	record, err := s.Load(name)
	if err != nil {
		return nil, err
	}
	dir := s.dir(name)
	var lock *os.File
	// An inspection by the host service holds the lock for a moment, so
	// Begin retries for up to 30 seconds.
	for wait := 0; ; wait++ {
		lock, err = buildcontext.Lock(filepath.Join(dir, "lock"), true, false)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) || wait >= 300 {
			return nil, err
		}
		time.Sleep(100 * time.Millisecond)
	}
	over := func(text string) (*Run, error) {
		defer lock.Close()
		if err := mark(filepath.Join(dir, "ended")); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("attempt %s: %w: %s", name, ErrOver, text)
	}
	now := s.Now()
	switch {
	case exists(filepath.Join(dir, "ended")):
		return over("it has ended")
	case exists(filepath.Join(dir, "started")):
		return over("a process took it before")
	case exists(filepath.Join(dir, "cancel")):
		return over("it was cancelled before its start")
	case now.After(record.StartBy) || !now.Before(record.Deadline()):
		return over("its time to start has passed")
	}
	if err := mark(filepath.Join(dir, "started")); err != nil {
		lock.Close()
		return nil, err
	}
	return &Run{Record: record, store: s, lock: lock}, nil
}

// Remaining is the time until the attempt's deadline.
func (r *Run) Remaining() time.Duration { return r.Record.Deadline().Sub(r.store.Now()) }

// End records that the attempt is over and gives it up.
func (r *Run) End() error {
	defer r.lock.Close()
	return mark(filepath.Join(r.store.dir(r.Record.Spec.Name), "ended"))
}
