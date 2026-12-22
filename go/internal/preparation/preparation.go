// Package preparation keeps the pinned source preparations of one host. A
// preparation captures one requested commit of a configured project as a
// recipe source object, in the bounded preparation sandbox, and publishes the
// object only after the host verified its complete Git identity.
//
// The controller owns the request and decides when to prepare, retry and
// release. The host keeps one record per preparation and one sandbox job per
// record. Three parties use a record's directory:
//
//	records/<name>/record.json   host: what to prepare; never changes
//	records/<name>/result.json   host: the outcome, written last
//	records/<name>/control/      host-written, read-only in the sandbox
//	    lock                     held by the capture process while it lives
//	    cancel                   a cancellation was asked
//	    expired                  the deadline passed while the capture ran
//	    ended                    the host decided; no capture may start
//	records/<name>/out/          the sandbox's only writable host directory
//	    started, log, source.tar, pinned.json, done
//	start/<name>                 the start request for the root dispatcher
//	reuse/<key>.json             host: verified captures by full identity
//	tombstones/<name>            the name was released and is used up
//	version                      StoreVersion
//
// The root dispatcher starts a fixed unit for each start file. The unit reads
// only Spec.Project and Spec.Commit from record.json, resolves the repository
// and toolchain from root-owned policy, and runs `cuenca-prep pinned` in the
// bounded container with control/ read-only, out/ read-write and the capture
// Git mirror directory. Nothing in out/ is trusted: the host reads it without
// following links, within bounds, and verifies the source with
// prep.VerifyPinned before it writes the verified bytes as a source object.
//
// Whoever holds control/lock decides, as in the attempt store: the capture
// process takes it before it writes out/started and keeps it until it exits.
// The host finishes a preparation only while it holds the lock itself, after
// it marked control/ended, so a capture never starts after the host decided.
package preparation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/frontend"
	"github.com/mathlib-initiative/cuenca/go/internal/policy"
	"golang.org/x/sys/unix"
)

// Version is the format of Spec, Record and Result.
const Version = 1

// StoreVersion is the format of the store's directories.
const StoreVersion = 1

// Format names the capture semantics in the reuse identity. Change it when
// a change to pinned capture or verification gives other source bytes.
const Format = "pinned-git-recipe-v2"

// Bounds.
const (
	MaxRecordBytes = 64 << 10
	MaxResultBytes = 64 << 10
	// MaxLogBytes bounds the sandbox log that the host serves (its tail).
	MaxLogBytes  = 64 << 10
	maxDoneBytes = 16 << 10
	maxMessage   = 1024
	// DefaultStartLimit covers the dispatcher, the unit and the container start.
	DefaultStartLimit = 2 * time.Minute
	// Deadline is the deadline that the controller sends with every
	// preparation. A host takes no longer deadline, and the preparation
	// unit's time limit (deploy/host/preparations.py) follows it.
	Deadline = 30 * time.Minute
	// TombstoneLifetime is how long a released name stays used.
	TombstoneLifetime = 48 * time.Hour
)

// The states of a preparation on its host.
const (
	StateStarting = "starting"
	StateRunning  = "running"
	StateEnded    = "ended"
)

// The outcomes of an ended preparation.
const (
	Succeeded = "succeeded"
	Failed    = "failed"
	Cancelled = "cancelled"
	// ReasonSource: the pinned source or its Lake preparation failed deterministically.
	ReasonSource = "source"
	// ReasonInfrastructure: the capture did not finish (fetch, start, limits,
	// host); another try can pass.
	ReasonInfrastructure = "infrastructure"
)

// The refusals of the store.
var (
	ErrInvalid          = errors.New("invalid preparation")
	ErrProject          = errors.New("the project is not prepared on this host")
	ErrConflict         = errors.New("the name belongs to another preparation")
	ErrFull             = errors.New("the host runs as many preparations as it takes")
	ErrRunning          = errors.New("the preparation has not ended")
	ErrUsed             = errors.New("the name was used by a preparation that was released")
	ErrNoPatch          = errors.New("the patch object is not on this host")
	ErrUnknown    error = unknown{}
	errDamaged          = errors.New("the record of the preparation cannot be read")
	errNotRegular       = errors.New("not a regular file")
	errTooLarge         = errors.New("larger than its limit")
)

// name is the attempt store's name pattern; a preparation is named like an
// attempt (<request>-p<n>).
var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

func validName(s string) bool { return namePattern.MatchString(s) }

type unknown struct{}

func (unknown) Error() string        { return "no such preparation" }
func (unknown) Is(target error) bool { return target == os.ErrNotExist }

// Spec is what the controller asks a host to prepare. It holds no command,
// path, environment, repository or toolchain: the project policy of the host
// and of the root launcher resolves those.
type Spec struct {
	Frontend frontend.Name `json:"frontend,omitempty"`
	Version  int           `json:"version"`
	Name     string        `json:"name"`
	Project  string        `json:"project"`
	// Commit is the full lowercase commit of the project's repository.
	Commit string `json:"commit"`
	// Patch, when set, is the SHA-256 of a patch object (prep.ReadPatch)
	// among the host's source objects. The preparation then gives the
	// pinned source of Commit with the patch applied (prep.DerivePatched).
	// The caller stores the object on the host before the preparation.
	Patch           string `json:"patch,omitempty"`
	DeadlineSeconds int    `json:"deadline_seconds"`
}

// Validate checks what needs no host state.
func (s Spec) Validate() error {
	if err := s.Frontend.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	fail := func(text string) error { return fmt.Errorf("%w: %s", ErrInvalid, text) }
	switch {
	case s.Version != Version:
		return fail("unknown version")
	case !validName(s.Name):
		return fail("invalid name")
	case !policy.ValidName(s.Project):
		return fail("invalid project name")
	case !fullCommit(s.Commit):
		return fail("commit must be a full lowercase Git commit SHA")
	case s.Patch != "" && !buildcontext.DigestValid(s.Patch):
		return fail("invalid patch digest")
	case s.DeadlineSeconds < 60:
		return fail("deadline_seconds must be at least 60")
	case time.Duration(s.DeadlineSeconds)*time.Second > Deadline:
		return fail("deadline_seconds must not exceed " + Deadline.String())
	}
	return nil
}

func fullCommit(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// Record is the host's record of one preparation.
type Record struct {
	PackageDir string `json:"package_dir"`
	Prepare    string `json:"prepare"`
	Spec       Spec   `json:"spec"`
	// Repository and Toolchain come from the host's project view at
	// acceptance. The host verifies the capture against them.
	Repository string    `json:"repository"`
	Accepted   time.Time `json:"accepted"`
	// StartBy is the last moment at which a capture may start.
	StartBy time.Time `json:"start_by"`
}

// Deadline is the moment by which the capture must have ended.
func (r Record) Deadline() time.Time {
	return r.Accepted.Add(time.Duration(r.Spec.DeadlineSeconds) * time.Second)
}

// Result is the outcome of an ended preparation.
type Result struct {
	ToolchainSHA256 string `json:"toolchain_sha256,omitempty"`
	FixedToolchain  bool   `json:"fixed_toolchain,omitempty"`

	Version   int    `json:"version"`
	State     string `json:"state"`
	Toolchain string `json:"toolchain,omitempty"`
	Reason    string `json:"reason,omitempty"`
	// Message is a bounded diagnostic. A failure that the sandbox reported
	// carries the sandbox's text, which is untrusted.
	Message      string       `json:"message,omitempty"`
	SourceSHA256 string       `json:"source_sha256,omitempty"`
	SourceBytes  int64        `json:"source_bytes,omitempty"`
	Dependencies []dependency `json:"dependencies,omitempty"`
	// Reused: a verified capture of the same identity supplied the source.
	Reused bool      `json:"reused,omitempty"`
	Ended  time.Time `json:"ended"`
}

// dependency mirrors prep.PinnedDependency in the wire format.
type dependency struct {
	SubDir string `json:"subDir,omitempty"`
	Name   string `json:"name"`
	URL    string `json:"url"`
	Commit string `json:"commit"`
}

// Status is the host's answer about one preparation.
type Status struct {
	Name     string    `json:"name"`
	State    string    `json:"state"`
	Accepted time.Time `json:"accepted"`
	Result   *Result   `json:"result,omitempty"`
}

// Config is the host's preparation policy.
type Config struct {
	Native *Native
	// Sources is the host's source object directory (hoststate.Layout.Sources).
	Sources string
	// Projects is the host view of the project policy.
	Projects policy.HostView
	// MaxActive bounds the preparations that have not ended.
	MaxActive int
}

// Store is the preparation store of one host.
type Store struct {
	root   string
	config Config
	// StartLimit is how long after acceptance a capture may start.
	StartLimit time.Duration
	// Now is the clock; a test replaces it.
	Now func() time.Time
	// inspecting serializes the inspections of this process, as in the
	// attempt store: an inspection holds control/lock for a moment.
	inspecting sync.Mutex
}

// Open opens, and makes if needed, the store at root.
func Open(root string, c Config) (*Store, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(c.Sources) || c.MaxActive < 1 || c.MaxActive > 64 {
		return nil, fmt.Errorf("preparations need a source directory, a toolchain identity and 1-64 active places")
	}
	if c.Projects.Version != policy.Version || len(c.Projects.Projects) == 0 {
		return nil, fmt.Errorf("preparations need the host project view")
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	if err := checkVersion(root); err != nil {
		return nil, err
	}
	for _, dir := range []string{"records", "start", "reuse", "tombstones"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			return nil, err
		}
	}
	return &Store{root: root, config: c, StartLimit: DefaultStartLimit, Now: time.Now}, nil
}

// checkVersion writes the version of a new store and refuses another one.
func checkVersion(root string) error {
	path := filepath.Join(root, "version")
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		entries, err := os.ReadDir(root)
		if err != nil {
			return err
		}
		if len(entries) > 0 {
			return fmt.Errorf("the preparation store %s has content and no version file", root)
		}
		if err := writeFile(path, []byte(strconv.Itoa(StoreVersion)+"\n")); err != nil {
			return err
		}
		b, err = os.ReadFile(path)
		if err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if strings.TrimSpace(string(b)) != strconv.Itoa(StoreVersion) {
		return fmt.Errorf("the preparation store %s has format %q; this program reads %d", root, strings.TrimSpace(string(b)), StoreVersion)
	}
	return nil
}

func (s *Store) dir(name string) string { return filepath.Join(s.root, "records", name) }

// MaxActive is the bound on preparations that have not ended.
func (s *Store) MaxActive() int { return s.config.MaxActive }

// StartDirectory holds one empty file per preparation for the dispatcher.
func (s *Store) StartDirectory() string { return filepath.Join(s.root, "start") }

// RecordFile, ControlDirectory and OutputDirectory are the paths that the
// root launcher uses for a preparation.
func (s *Store) RecordFile(name string) string       { return filepath.Join(s.dir(name), "record.json") }
func (s *Store) ControlDirectory(name string) string { return filepath.Join(s.dir(name), "control") }
func (s *Store) OutputDirectory(name string) string  { return filepath.Join(s.dir(name), "out") }

func (s *Store) control(name, file string) string {
	return filepath.Join(s.ControlDirectory(name), file)
}
func (s *Store) out(name, file string) string { return filepath.Join(s.OutputDirectory(name), file) }

// Load reads the record of a preparation.
func (s *Store) Load(name string) (Record, error) {
	var r Record
	if !validName(name) {
		return r, fmt.Errorf("preparation %q: %w", name, ErrUnknown)
	}
	b, err := readRegular(s.RecordFile(name), MaxRecordBytes)
	if errors.Is(err, os.ErrNotExist) {
		return r, fmt.Errorf("preparation %s: %w", name, ErrUnknown)
	}
	if err == nil {
		err = buildcontext.Decode(bytes.NewReader(b), &r)
	}
	if err != nil {
		return r, fmt.Errorf("preparation %s: %w: %w", name, errDamaged, err)
	}
	return r, nil
}

// Accept takes a preparation. The same name and content again changes
// nothing and answers the current status; other content is ErrConflict. A
// verified capture of the same identity ends the preparation at once,
// without a sandbox and without taking a place.
func (s *Store) Accept(ctx context.Context, spec Spec) (Status, error) {
	if err := spec.Validate(); err != nil {
		return Status{}, err
	}
	project, ok := s.config.Projects.Projects[spec.Project]
	if !ok {
		return Status{}, fmt.Errorf("preparation %s: %w", spec.Name, ErrProject)
	}
	held, err := s.lockStore()
	if err != nil {
		return Status{}, err
	}
	defer held.Close()
	if record, err := s.Load(spec.Name); err == nil {
		// An omitted frontend and the explicit default identify the same request.
		record.Spec.Frontend = record.Spec.Frontend.Effective()
		spec.Frontend = spec.Frontend.Effective()
		if record.Spec != spec || record.Repository != project.Repository || record.PackageDir != project.PackageDir || record.Prepare != project.Prepare {
			return Status{}, fmt.Errorf("preparation %s: %w", spec.Name, ErrConflict)
		}
		status, err := s.Inspect(spec.Name)
		if err == nil && status.State == StateStarting {
			// The host can stop between the record and the start file.
			err = s.writeStartFile(spec.Name)
		}
		return status, err
	} else if !errors.Is(err, ErrUnknown) {
		return Status{}, err
	}
	if exists(filepath.Join(s.root, "tombstones", spec.Name)) {
		return Status{}, fmt.Errorf("preparation %s: %w", spec.Name, ErrUsed)
	}
	if spec.Patch != "" {
		if info, err := os.Lstat(filepath.Join(s.config.Sources, spec.Patch)); err != nil || !info.Mode().IsRegular() {
			return Status{}, fmt.Errorf("preparation %s: %w", spec.Name, ErrNoPatch)
		}
	}
	s.prune()
	now := s.Now().UTC()
	record := Record{Spec: spec, PackageDir: project.PackageDir, Prepare: project.Prepare, Repository: project.Repository, Accepted: now,
		StartBy: now.Add(min(s.StartLimit, time.Duration(spec.DeadlineSeconds)*time.Second))}
	reused := s.reuse(record)
	if reused != nil && spec.Patch != "" && s.config.Native == nil {
		patched := s.applyPatch(record, *reused)
		patched.Version = Version
		reused = &patched
	}
	if reused == nil {
		active, err := s.Active()
		if err != nil {
			return Status{}, err
		}
		if len(active) >= s.config.MaxActive {
			return Status{}, ErrFull
		}
	}
	// The directory appears with its record, its lock and its outcome (for
	// a reuse) in one step.
	staging, err := os.MkdirTemp(filepath.Join(s.root, "records"), accepting)
	if err != nil {
		return Status{}, err
	}
	defer os.RemoveAll(staging)
	b, err := json.Marshal(record)
	if err != nil {
		return Status{}, err
	}
	files := map[string][]byte{"record.json": b}
	if reused != nil {
		reused.Ended = now
		if files["result.json"], err = json.Marshal(reused); err != nil {
			return Status{}, err
		}
	} else {
		files["control/lock"] = nil
	}
	// The sandbox user owns out/; control/ stays read-only to it by mount.
	for _, dir := range []string{"control", "out"} {
		if err := os.Mkdir(filepath.Join(staging, dir), 0700); err != nil {
			return Status{}, err
		}
	}
	for file, content := range files {
		if err := writeFile(filepath.Join(staging, file), content); err != nil {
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
	if reused != nil {
		return Status{Name: spec.Name, State: StateEnded, Accepted: now, Result: reused}, nil
	}
	if err := s.writeStartFile(spec.Name); err != nil {
		return Status{}, err
	}
	return Status{Name: spec.Name, State: StateStarting, Accepted: now}, nil
}

// writeStartFile makes the start file through a temporary file in the root.
func (s *Store) writeStartFile(name string) error {
	return markFrom(s.root, starting+"*", filepath.Join(s.StartDirectory(), name))
}

// Inspect reports a preparation and finishes one whose capture is over:
// it verifies and publishes the source, or records the failure.
func (s *Store) Inspect(name string) (Status, error) {
	record, err := s.Load(name)
	damaged := errors.Is(err, errDamaged)
	if err != nil && !damaged {
		return Status{}, err
	}
	status := Status{Name: name, Accepted: record.Accepted}
	if result, ok := s.result(name); ok {
		status.State, status.Result = StateEnded, result
		return status, nil
	}
	s.inspecting.Lock()
	defer s.inspecting.Unlock()
	lock, err := lockFile(s.control(name, "lock"))
	if errors.Is(err, unix.EWOULDBLOCK) {
		// A capture process holds the preparation.
		status.State = StateStarting
		if exists(s.out(name, "started")) {
			status.State = StateRunning
		}
		if !damaged && s.Now().After(record.Deadline()) {
			// The capture stops itself at this mark; the root unit's
			// runtime limit stops it in any case.
			_ = mark(s.control(name, "expired"))
		}
		return status, nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return status, err
	}
	async := false
	if lock != nil {
		defer func() {
			if !async {
				lock.Close()
			}
		}()
	}
	if result, ok := s.result(name); ok {
		status.State, status.Result = StateEnded, result
		return status, nil
	}
	started := exists(s.out(name, "started"))
	over := damaged || lock == nil || started || exists(s.control(name, "cancel")) || exists(s.control(name, "ended")) || s.Now().After(record.StartBy)
	if !over {
		status.State = StateStarting
		return status, nil
	}
	// From here no capture can start: it would find "ended" under the lock.
	if err := mark(s.control(name, "ended")); err != nil && !damaged {
		return status, err
	}
	if s.config.Native != nil && !damaged && started && lock != nil {
		async = true
		go func() {
			defer lock.Close()
			result := s.finish(name, record, false, true)
			result.Version, result.Ended = Version, s.Now().UTC()
			if b, err := json.Marshal(result); err == nil {
				_ = writeFile(filepath.Join(s.dir(name), "result.json"), b)
			}
		}()
		status.State = StateRunning
		return status, nil
	}
	result := s.finish(name, record, damaged, started)
	result.Version, result.Ended = Version, s.Now().UTC()
	b, err := json.Marshal(result)
	if err != nil {
		return status, err
	}
	if err := writeFile(filepath.Join(s.dir(name), "result.json"), b); err != nil {
		return status, err
	}
	status.State, status.Result = StateEnded, &result
	return status, nil
}

// result reads a written outcome.
func (s *Store) result(name string) (*Result, bool) {
	b, err := readRegular(filepath.Join(s.dir(name), "result.json"), MaxResultBytes)
	if err != nil {
		return nil, false
	}
	var r Result
	if json.Unmarshal(b, &r) != nil {
		return nil, false
	}
	return &r, true
}

// Cancel asks a preparation to stop. One that has not started never starts.
func (s *Store) Cancel(name string) (Status, error) {
	if _, err := s.Load(name); err != nil && !errors.Is(err, errDamaged) {
		return Status{}, err
	}
	if _, ok := s.result(name); !ok {
		if err := mark(s.control(name, "cancel")); err != nil {
			if _, gone := s.Load(name); errors.Is(gone, ErrUnknown) {
				return Status{}, gone
			}
			return Status{}, err
		}
	}
	return s.Inspect(name)
}

// Active lists the preparations that have not ended.
func (s *Store) Active() ([]Status, error) {
	names, err := s.names()
	if err != nil {
		return nil, err
	}
	active := []Status{}
	for _, name := range names {
		status, err := s.Inspect(name)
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
	return active, nil
}

func (s *Store) names() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(s.root, "records"))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if validName(e.Name()) {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// Referenced returns the source objects that preparation records hold. They
// stay until the controller releases the preparation (Remove); the host's
// source expiry keeps them, as it keeps the sources of active attempts.
func (s *Store) Referenced() (map[string]bool, error) {
	names, err := s.names()
	if err != nil {
		return nil, err
	}
	refs := map[string]bool{}
	for _, name := range names {
		if r, ok := s.result(name); ok && r.State == Succeeded {
			refs[r.SourceSHA256] = true
		}
		// The patch stays while a capture may still need it.
		if record, err := s.Load(name); err == nil && record.Spec.Patch != "" {
			refs[record.Spec.Patch] = true
		}
	}
	return refs, nil
}

// Log copies the tail of the sandbox log, at most MaxLogBytes. A missing log
// is empty.
func (s *Store) Log(name string, w io.Writer) error {
	if _, err := s.Load(name); err != nil && !errors.Is(err, errDamaged) {
		return err
	}
	f, err := openRegular(s.out(name, "log"))
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, errNotRegular) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if st.Size() > MaxLogBytes {
		if _, err := f.Seek(st.Size()-MaxLogBytes, io.SeekStart); err != nil {
			return err
		}
	}
	_, err = io.Copy(w, io.LimitReader(f, MaxLogBytes))
	return err
}

// Remove releases an ended preparation: its record and its source
// reference go, and its name is used up. An unknown name is no error.
func (s *Store) Remove(name string) error {
	if !validName(name) {
		return nil
	}
	held, err := s.lockStore()
	if err != nil {
		return err
	}
	defer held.Close()
	status, err := s.Inspect(name)
	if err != nil && !errors.Is(err, ErrUnknown) {
		return err
	}
	if err == nil && status.State != StateEnded {
		return fmt.Errorf("preparation %s: %w", name, ErrRunning)
	}
	if err := mark(filepath.Join(s.root, "tombstones", name)); err != nil {
		return err
	}
	if err != nil {
		return nil
	}
	if err := os.Remove(filepath.Join(s.StartDirectory(), name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	records := filepath.Join(s.root, "records")
	aside := filepath.Join(records, movedAside+name)
	if err := os.Rename(s.dir(name), aside); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := syncDir(records); err != nil {
		return err
	}
	return os.RemoveAll(aside)
}

// Temporary entries of the records directory and the root.
const (
	accepting  = ".new-"
	movedAside = ".removed-"
	starting   = ".start-"
)

// prune deletes leftovers of stopped processes and old tombstones. The
// caller holds the store lock.
func (s *Store) prune() {
	records := filepath.Join(s.root, "records")
	if entries, err := os.ReadDir(records); err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), accepting) || strings.HasPrefix(e.Name(), movedAside) {
				_ = os.RemoveAll(filepath.Join(records, e.Name()))
			}
		}
	}
	if entries, err := os.ReadDir(s.root); err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), starting) {
				_ = os.Remove(filepath.Join(s.root, e.Name()))
			}
		}
	}
	if entries, err := os.ReadDir(filepath.Join(s.root, "tombstones")); err == nil {
		for _, e := range entries {
			if info, err := e.Info(); err == nil && s.Now().Sub(info.ModTime()) > TombstoneLifetime {
				_ = os.Remove(filepath.Join(s.root, "tombstones", e.Name()))
			}
		}
	}
}

// lockStore serializes acceptance, release and mirror maintenance.
func (s *Store) lockStore() (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(s.root, "lock"), os.O_RDWR|os.O_CREATE|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// lockFile takes an exclusive lock on an existing regular file without
// waiting. It opens the file read-only: the sandbox sees control/ through a
// read-only mount. A held lock gives an error that wraps unix.EWOULDBLOCK.
func lockFile(path string) (*os.File, error) {
	f, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// openRegular opens a regular file without following a link in its last
// component and without waiting on a FIFO.
func openRegular(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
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

// readRegular reads a regular file of at most limit bytes.
func readRegular(path string, limit int64) ([]byte, error) {
	f, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = fmt.Errorf("%s: %w (%d bytes)", path, errTooLarge, limit)
	}
	return b, err
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// writeFile writes a new file durably through a temporary file and a rename.
func writeFile(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".write-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(0600)
	}
	if err == nil {
		err = f.Sync()
	}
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

func mark(path string) error { return markFrom(filepath.Dir(path), ".mark-*", path) }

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

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
