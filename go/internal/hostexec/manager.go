// Package hostexec admits and supervises the build workers of one host. The
// workspace manager owns the workspaces; this package holds the use lock of a
// workspace while its worker runs.
package hostexec

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/diaglog"
	"github.com/mathlib-initiative/cuenca/go/internal/diskspace"
	"github.com/mathlib-initiative/cuenca/go/internal/execution"
	"github.com/mathlib-initiative/cuenca/go/internal/hostslots"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

type Spec struct {
	Handle      string `json:"handle"`
	Coordinator string `json:"coordinator"`
	Slots       int    `json:"slots"`
}

// StartRequest is the body of a worker start: the spec and the build's
// runtime capability. The capability goes only into the worker's
// environment; Status and the saved record never hold it.
type StartRequest struct {
	Spec
	BuildToken string `json:"build_token"`
}

// BuildTokenValid reports whether s has the form of a build capability:
// 32 random bytes as lowercase hex.
func BuildTokenValid(s string) bool { return buildcontext.DigestValid(s) }

type Status struct {
	Spec Spec `json:"spec"`
	// Attempt is the ID of the attempt that the worker serves, from the
	// spec of its workspace.
	Attempt      string    `json:"attempt,omitempty"`
	State        string    `json:"state"`
	Error        string    `json:"error,omitempty"`
	LoggingError string    `json:"logging_error,omitempty"`
	Expires      time.Time `json:"expires"`
	// LeaseSeconds is how long a start or a renewal keeps the worker alive.
	// The caller measures it on its own clock, from the moment it sent the
	// request; Expires is this host's clock and is a record only.
	LeaseSeconds float64 `json:"lease_seconds,omitempty"`
}

// A worker lease lies in this range. A Manager keeps it, and a caller of
// another host checks it with Status.Lease.
const (
	MinLease = 100 * time.Millisecond
	MaxLease = 30 * time.Minute
)

// Lease gives the lease of a started or renewed worker. A value outside the
// range is an error, so that a caller can derive its renewal times from every
// lease that it gets.
func (s Status) Lease() (time.Duration, error) {
	if !(s.LeaseSeconds >= MinLease.Seconds() && s.LeaseSeconds <= MaxLease.Seconds()) {
		return 0, fmt.Errorf("worker lease of %g seconds is not from %s to %s", s.LeaseSeconds, MinLease, MaxLease)
	}
	return time.Duration(s.LeaseSeconds * float64(time.Second)), nil
}

type process struct {
	status Status
	cmd    *exec.Cmd
	input  *os.File
	done   chan struct{}
	// token is the digest of the build capability, so that a repeated
	// start can be compared without keeping the capability.
	token [sha256.Size]byte
}

type Limits struct {
	Executor       execution.Profile
	Workers, Slots int
	// HostSlotsDir, when set, makes Slots also the bound of the compilers
	// that run at once on this machine: every worker takes a slot from this
	// directory for each job. A build on this machine with a head worker
	// uses the same directory, so its jobs and the jobs of the workers of
	// other builds share the one bound.
	HostSlotsDir string
	CacheOutbox  string
	// The operator can allow workers to retain verified inputs outside workspaces.
	// Only the supervisor and its worker process use this directory.
	InputCacheDir          string
	InputCacheMaxBytes     int64
	InputCacheMaxEntries   int
	InputCacheMinFreeBytes int64
}

func (l Limits) validateInputCache() error {
	if l.InputCacheDir == "" && l.InputCacheMaxBytes == 0 && l.InputCacheMaxEntries == 0 && l.InputCacheMinFreeBytes == 0 {
		return nil
	}
	if l.Executor.Mode != "offline" {
		return fmt.Errorf("worker input cache requires offline execution")
	}
	if path := l.InputCacheDir; !filepath.IsAbs(path) || path == "/" || filepath.Clean(path) != path {
		return fmt.Errorf("worker input cache requires an absolute clean directory")
	}
	if l.InputCacheMaxBytes <= 0 || l.InputCacheMaxEntries <= 0 || l.InputCacheMinFreeBytes <= 0 {
		return fmt.Errorf("worker input cache requires positive byte, entry, and free-space limits")
	}
	return l.separateInputCache(l.CacheOutbox, l.Executor.RootFS)
}

func (l Limits) separateInputCache(roots ...string) error {
	if l.InputCacheDir == "" {
		return nil
	}
	contains := func(root, path string) bool {
		rel, err := filepath.Rel(root, path)
		return err == nil && filepath.IsLocal(rel)
	}
	for _, root := range roots {
		if root != "" && (contains(root, l.InputCacheDir) || contains(l.InputCacheDir, root)) {
			return fmt.Errorf("worker input cache must be separate from workspace, toolchain, outbox and executor roots")
		}
	}
	return nil
}

// Manager keeps in memory only the workers that have not ended. The record of
// an ended worker stays on disk (process.json), and Manager reads it when a
// caller asks for that handle. So admission, expiry and shutdown take time in
// proportion to the active workers, not to the host's history. The log of an
// ended worker (worker.log) stays until DeleteLog.
type Manager struct {
	mu                 sync.Mutex
	root, binary, host string
	workspaces         workspace.Manager
	processes          map[string]*process
	ttl                time.Duration
	lock               *os.File
	cancel             context.CancelFunc
	closed             bool
	limits             Limits
}

func New(root, binary, host string, workspaces workspace.Manager, ttl time.Duration, limits ...Limits) (*Manager, error) {
	if !filepath.IsAbs(binary) || host == "" || net.ParseIP(host) == nil && !validHostname(host) || workspaces == nil || ttl < MinLease || ttl > MaxLease {
		return nil, fmt.Errorf("absolute worker binary, advertise host, workspace manager and a lease from %s to %s are required", MinLease, MaxLease)
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	lock, err := buildcontext.Lock(filepath.Join(root, "agent.lock"), true, true)
	if err != nil {
		return nil, err
	}
	m := &Manager{root: root, binary: binary, host: host, workspaces: workspaces, ttl: ttl, lock: lock, processes: map[string]*process{}}
	m.limits = Limits{Workers: 64, Slots: 1024}
	if len(limits) != 0 {
		m.limits = limits[0]
	}
	if m.limits.Workers < 1 || m.limits.Slots < 1 {
		lock.Close()
		return nil, fmt.Errorf("positive host admission limits are required")
	}
	if err := m.limits.Executor.Validate(); err != nil {
		lock.Close()
		return nil, err
	}
	if p := m.limits.CacheOutbox; p != "" && (!filepath.IsAbs(p) || filepath.Clean(p) != p) {
		lock.Close()
		return nil, fmt.Errorf("cache outbox must be an absolute clean path")
	}
	if err := m.limits.validateInputCache(); err != nil {
		lock.Close()
		return nil, err
	}
	if err := m.limits.separateInputCache(root); err != nil {
		lock.Close()
		return nil, err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		lock.Close()
		return nil, err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), startingPrefix) {
			// The stage of a start that a crash stopped. No start runs
			// before New returns.
			if e := os.RemoveAll(filepath.Join(root, entry.Name())); e != nil {
				lock.Close()
				return nil, e
			}
			continue
		}
		if !entry.IsDir() || !buildcontext.DigestValid(entry.Name()) {
			continue
		}
		s, e := readRecord(root, entry.Name())
		if errors.Is(e, os.ErrNotExist) {
			// A build runs as the user that owns this directory, so it can
			// delete the record (see below). No worker survives a restart,
			// so the next pass of RemoveEnded deletes the directory.
			if e = removeLater(root, entry.Name()); e != nil {
				lock.Close()
				return nil, e
			}
			continue
		}
		if errors.Is(e, errInvalidRecord) {
			// The workers run as the user that owns this directory, so a
			// build can shape the record. The requests for this handle
			// report the error; the others are not held back by it.
			continue
		}
		if e != nil {
			lock.Close()
			return nil, e
		}
		// A worker ends when its lifetime pipe closes, so no worker survives
		// a restart of its supervisor.
		if s.State == "running" || s.State == "starting" || s.State == "stopping" {
			s.State, s.Error = "interrupted", "host supervisor restarted; worker lifetime pipe closed"
			if e = m.save(s); e != nil {
				lock.Close()
				return nil, e
			}
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	go m.expire(ctx)
	return m, nil
}

func validHostname(s string) bool {
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '.') {
			return false
		}
	}
	return len(s) <= 253
}

// Start starts the worker of a prepared workspace for one build. token is
// the build's runtime capability: the worker gets it in its environment,
// never in its arguments, and the host keeps only its digest.
func (m *Manager) Start(ctx context.Context, spec Spec, token string) (Status, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return Status{}, fmt.Errorf("supervisor closed")
	}
	if !buildcontext.DigestValid(spec.Handle) || spec.Slots < 1 || spec.Slots > 1024 {
		return Status{}, fmt.Errorf("invalid worker request")
	}
	if !BuildTokenValid(token) {
		return Status{}, fmt.Errorf("a worker needs the build capability")
	}
	digest := sha256.Sum256([]byte(token))
	host, port, err := net.SplitHostPort(spec.Coordinator)
	if err != nil || host == "" || port == "" {
		return Status{}, fmt.Errorf("invalid coordinator address")
	}
	if p := m.processes[spec.Handle]; p != nil {
		if p.status.Spec != spec || subtle.ConstantTimeCompare(p.token[:], digest[:]) != 1 {
			return p.status, fmt.Errorf("worker input conflict")
		}
		if !m.renew(p) {
			return p.status, fmt.Errorf("worker attempt has ended; use a new build")
		}
		return m.report(p.status), nil
	}
	if ended, err := m.ended(spec.Handle); err == nil {
		if ended.Spec != spec {
			return ended, fmt.Errorf("worker input conflict")
		}
		return ended, fmt.Errorf("worker attempt has ended; use a new build")
	} else if !errors.Is(err, os.ErrNotExist) {
		return Status{}, err
	}
	var workers, slots int
	for _, p := range m.processes {
		if p.status.State == "running" || p.status.State == "starting" || p.status.State == "stopping" {
			workers++
			slots += p.status.Spec.Slots
		}
	}
	if workers >= m.limits.Workers || slots+spec.Slots > m.limits.Slots {
		return Status{}, fmt.Errorf("host worker capacity exhausted")
	}
	r, err := m.workspaces.Inspect(ctx, spec.Handle)
	if err != nil {
		return Status{}, err
	}
	if r.State != "ready" {
		return Status{}, fmt.Errorf("workspace is not ready")
	}
	description, useLock, err := buildcontext.Acquire(r.DescriptionFile)
	if err != nil {
		return Status{}, err
	}
	if useLock == nil {
		return Status{}, fmt.Errorf("supervision requires a use lock")
	}
	if err := m.limits.separateInputCache(description.Workspace, description.LakeDir, description.ToolchainRoot); err != nil {
		useLock.Close()
		return Status{}, err
	}
	dir := filepath.Join(m.root, spec.Handle)
	stage, err := os.MkdirTemp(m.root, startingPrefix)
	if err != nil {
		useLock.Close()
		return Status{}, err
	}
	defer os.RemoveAll(stage)
	s := Status{Spec: spec, Attempt: r.Spec.AttemptID, State: "starting", Expires: time.Now().Add(m.ttl)}
	// The handle directory appears with a complete record, before the process
	// starts. So a crash during staging leaves no handle directory without
	// a record, only a stage that New deletes.
	if err = saveStatus(stage, s); err == nil {
		err = os.Rename(stage, dir)
	}
	if err != nil {
		useLock.Close()
		return s, err
	}
	p := &process{status: s, done: make(chan struct{}), token: digest}
	m.processes[spec.Handle] = p
	fail := func(e error) (Status, error) {
		useLock.Close()
		p.status.State, p.status.Error = "failed", e.Error()
		close(p.done)
		delete(m.processes, spec.Handle)
		return p.status, errors.Join(e, m.save(p.status))
	}
	log, err := diaglog.Open(filepath.Join(dir, "worker.log"), diaglog.Default)
	if err != nil {
		return fail(err)
	}
	read, write, err := os.Pipe()
	if err != nil {
		log.Close()
		return fail(err)
	}
	cmd := exec.Command(m.binary, m.arguments(r.DescriptionFile, spec, r.Spec.CacheKey)...)
	cmd.Stdin = read
	for _, kv := range execution.WithoutSecrets(os.Environ()) {
		key, _, _ := strings.Cut(kv, "=")
		if !strings.HasPrefix(key, "LAKE_DIST_") && !strings.HasPrefix(key, "LAKE_STUB_") && key != "LAKE_WRAPPED_EXEC" {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, execution.WorkerTokenVariable+"="+token)
	var logDrain buildcontext.LogDrain
	w := logDrain.Writer("worker.log", log)
	cmd.Stdout, cmd.Stderr = w, w
	cmd.ExtraFiles = []*os.File{useLock}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = time.Second
	p.cmd, p.input = cmd, write
	err = cmd.Start()
	read.Close()
	if err != nil {
		log.Close()
		write.Close()
		return fail(err)
	}
	p.status.State = "running"
	err = m.save(p.status)
	go func() {
		waitErr := cmd.Wait()
		// A killed worker cannot finish its tries. Hold the workspace lock
		// until their descendants have stopped.
		waitErr = errors.Join(waitErr, execution.RemoveWorkerCgroups(hostslots.JobCgroups(), cmd.Process.Pid))
		write.Close()
		logDrain.Record("close worker.log", log.Close())
		useLock.Close()
		m.mu.Lock()
		defer m.mu.Unlock()
		p.status.State = "stopped"
		if e := logDrain.Err(); e != nil {
			p.status.LoggingError = e.Error()
		}
		if waitErr != nil {
			p.status.State, p.status.Error = "failed", waitErr.Error()
		}
		if e := m.save(p.status); e != nil {
			// The record on disk is stale, so this one stays in memory.
			p.status.Error = errors.Join(waitErr, e).Error()
		} else {
			delete(m.processes, spec.Handle)
		}
		close(p.done)
	}()
	if err != nil {
		write.Close()
	}
	return m.report(p.status), err
}

// arguments are the worker's command-line arguments for one spec on a
// prepared workspace.
func (m *Manager) arguments(descriptionFile string, spec Spec, cacheKey string) []string {
	args := []string{"--workspace-file", descriptionFile, "--grpc-addr", "0.0.0.0:0", "--blob-addr", "0.0.0.0:0", "--advertise-host", m.host, "--coordinator-addr", spec.Coordinator, "--slots", fmt.Sprint(spec.Slots), "--supervised-stdin"}
	args = append(args, m.limits.Executor.Arguments()...)
	if m.limits.HostSlotsDir != "" {
		args = append(args, "--host-slots-dir", m.limits.HostSlotsDir, "--host-slots", fmt.Sprint(m.limits.Slots))
	}
	if m.limits.CacheOutbox != "" {
		args = append(args, "--cache-outbox", filepath.Join(m.limits.CacheOutbox, cacheKey))
	}
	if l := m.limits; l.InputCacheDir != "" {
		args = append(args, "--input-cache", filepath.Join(l.InputCacheDir, cacheKey),
			"--input-cache-max-bytes", fmt.Sprint(l.InputCacheMaxBytes),
			"--input-cache-max-entries", fmt.Sprint(l.InputCacheMaxEntries),
			"--input-cache-min-free-bytes", fmt.Sprint(l.InputCacheMinFreeBytes))
	}
	return args
}

// report adds the lease duration to a status sent to a caller.
func (m *Manager) report(s Status) Status {
	if s.State == "running" || s.State == "starting" {
		s.LeaseSeconds = m.ttl.Seconds()
	}
	return s
}

// renew extends the lease of a running worker and reports whether it did. It
// does not extend a lease that has run out, even when the expiry loop has not
// stopped the worker yet: the caller lost the worker, and the worker stops.
func (m *Manager) renew(p *process) bool {
	if p.status.State != "running" {
		return false
	}
	if time.Now().After(p.status.Expires) {
		m.expireLocked(p)
		return false
	}
	p.status.Expires = time.Now().Add(m.ttl)
	return true
}

// expireLocked starts the stop of a worker whose lease ran out: it closes the
// worker's lifetime pipe, and Stop kills a worker that does not end by itself.
func (m *Manager) expireLocked(p *process) {
	p.status.State, p.status.Error = "stopping", "execution lease expired"
	p.input.Close()
	_ = m.save(p.status)
	handle := p.status.Spec.Handle
	go func() {
		c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _ = m.Stop(c, handle)
	}()
}

// Active returns the workers that have not ended, by handle.
func (m *Manager) Active() []Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	var list []Status
	for _, p := range m.processes {
		if p.status.State == "running" || p.status.State == "starting" || p.status.State == "stopping" {
			list = append(list, m.report(p.status))
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Spec.Handle < list[j].Spec.Handle })
	return list
}

// Limits returns the admission limits of this host.
func (m *Manager) Limits() Limits { return m.limits }

// ended reads the record of a worker that is not in memory.
func (m *Manager) ended(handle string) (Status, error) {
	if !buildcontext.DigestValid(handle) {
		return Status{}, os.ErrNotExist
	}
	return readRecord(m.root, handle)
}

// maxRecordBytes bounds a record of a worker (process.json).
const maxRecordBytes = 1 << 20

// errInvalidRecord: the record of a worker is a link, not a regular file,
// longer than maxRecordBytes, or not a record of its handle.
var errInvalidRecord = errors.New("invalid process record")

// readRecord reads the record of the worker of handle. A record that is
// missing gives an error that wraps os.ErrNotExist.
func readRecord(root, handle string) (Status, error) {
	var s Status
	f, err := openRegular(filepath.Join(root, handle, "process.json"))
	if errors.Is(err, errNotRegular) {
		return s, fmt.Errorf("%w: %w", errInvalidRecord, err)
	}
	if err != nil {
		return s, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxRecordBytes+1))
	if err != nil {
		return s, err
	}
	if len(b) > maxRecordBytes || json.Unmarshal(b, &s) != nil || s.Spec.Handle != handle {
		return s, errInvalidRecord
	}
	return s, nil
}

// errNotRegular: a file is a link, a directory or a special file.
var errNotRegular = errors.New("not a regular file")

// openRegular opens a regular file to read it. It follows no link in the
// last part of the path and does not wait for the writer of a FIFO. A link
// and any other kind of file give an error that wraps errNotRegular.
func openRegular(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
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

// Inspect reports a worker. With renew, it also extends the lease of a running
// worker. A GET observes a worker and leaves its lease as it is; a caller
// renews the lease explicitly.
func (m *Manager) Inspect(handle string, renew bool) (Status, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.processes[handle]
	if p == nil {
		return m.ended(handle)
	}
	if renew {
		m.renew(p)
	}
	return m.report(p.status), nil
}

func (m *Manager) Stop(ctx context.Context, handle string) (Status, error) {
	m.mu.Lock()
	p := m.processes[handle]
	if p == nil {
		defer m.mu.Unlock()
		return m.ended(handle)
	}
	if p.status.State == "running" {
		p.status.State = "stopping"
		p.input.Close()
		_ = m.save(p.status)
	}
	m.mu.Unlock()
	select {
	case <-p.done:
	case <-ctx.Done():
		return Status{}, ctx.Err()
	case <-time.After(10 * time.Second):
		if p.cmd != nil {
			_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
		}
		select {
		case <-p.done:
		case <-ctx.Done():
			return Status{}, ctx.Err()
		}
	}
	return m.Inspect(handle, false)
}

// Log opens the log of a worker. The log of an unknown worker, a log that
// DeleteLog deleted, and a log that is a link or not a regular file give an
// error that wraps os.ErrNotExist.
func (m *Manager) Log(handle string) (*diaglog.View, error) {
	if !buildcontext.DigestValid(handle) {
		return nil, fmt.Errorf("invalid handle")
	}
	f, err := openRegular(filepath.Join(m.root, handle, "worker.log"))
	if errors.Is(err, errNotRegular) {
		err = fmt.Errorf("%w: %w", os.ErrNotExist, err)
	}
	if err != nil {
		return nil, err
	}
	f.Close()
	return diaglog.OpenView(filepath.Join(m.root, handle, "worker.log"))
}

// DeleteLog deletes the log of a worker that has ended, and keeps its record.
// A worker that has not ended keeps its log. An unknown worker, and a worker
// whose log is gone, are no error.
func (m *Manager) DeleteLog(handle string) error {
	if !buildcontext.DigestValid(handle) {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.processes[handle] != nil {
		return nil
	}
	err := diaglog.Remove(filepath.Join(m.root, handle, "worker.log"))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// RemoveEnded removes the records and logs of the workers that ended and
// whose record is older than diskspace.RecordLifetime. A start of such a
// handle can then run again; its workspace is released by that time. It
// returns the count of records that it removed.
//
// RemoveEnded lists the directory and checks the age of the records
// without the mutex. Then, under the mutex, it checks each worker again and
// renames its directory to a name that is not a handle. It deletes the
// directories without the mutex. An interruption thus leaves no handle
// directory without a record. The next pass deletes the directories that an
// interruption left.
func (m *Manager) RemoveEnded() (removed int64, err error) {
	entries, err := os.ReadDir(m.root)
	if err != nil {
		return 0, err
	}
	old := func(handle string) bool {
		info, e := os.Lstat(filepath.Join(m.root, handle, "process.json"))
		return e == nil && time.Since(info.ModTime()) > diskspace.RecordLifetime
	}
	var candidates []string
	for _, entry := range entries {
		handle := entry.Name()
		switch {
		case strings.HasPrefix(handle, removedPrefix):
			err = errors.Join(err, os.RemoveAll(filepath.Join(m.root, handle)))
		case entry.IsDir() && buildcontext.DigestValid(handle) && old(handle):
			candidates = append(candidates, handle)
		}
	}
	// A start of a handle can come between the listing and the rename.
	var deletions []string
	for _, handle := range candidates {
		m.mu.Lock()
		if m.processes[handle] == nil && old(handle) {
			if e := os.Rename(filepath.Join(m.root, handle), filepath.Join(m.root, removedPrefix+handle)); e != nil {
				err = errors.Join(err, e)
			} else {
				deletions = append(deletions, removedPrefix+handle)
				removed++
			}
		}
		m.mu.Unlock()
	}
	for _, name := range deletions {
		err = errors.Join(err, os.RemoveAll(filepath.Join(m.root, name)))
	}
	return removed, err
}

// removedPrefix starts the name of a worker directory that RemoveEnded
// deletes, and startingPrefix the name of the stage of a start.
const (
	removedPrefix  = ".removed-"
	startingPrefix = ".starting-"
)

// removeLater renames the directory of handle to a name that is not a
// handle. The next pass of RemoveEnded deletes it. A directory that an
// earlier removal of the same handle left goes first, so New uses it and
// RemoveEnded does not: that deletion holds no mutex.
func removeLater(root, handle string) error {
	target := filepath.Join(root, removedPrefix+handle)
	if err := os.RemoveAll(target); err != nil {
		return err
	}
	return os.Rename(filepath.Join(root, handle), target)
}

func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	m.cancel()
	var handles []string
	for h := range m.processes {
		handles = append(handles, h)
	}
	m.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for _, h := range handles {
		wg.Go(func() { _, _ = m.Stop(ctx, h) })
	}
	wg.Wait()
	return m.lock.Close()
}

func (m *Manager) expire(ctx context.Context) {
	t := time.NewTicker(min(m.ttl/3, time.Second))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		m.mu.Lock()
		for _, p := range m.processes {
			if p.status.State == "running" && time.Now().After(p.status.Expires) {
				m.expireLocked(p)
			}
		}
		m.mu.Unlock()
	}
}

func (m *Manager) save(s Status) error {
	return saveStatus(filepath.Join(m.root, s.Spec.Handle), s)
}

func saveStatus(dir string, s Status) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".process-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, "process.json"))
}
