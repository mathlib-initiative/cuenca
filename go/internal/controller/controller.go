package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
	"github.com/mathlib-initiative/cuenca/go/internal/diaglog"
	"github.com/mathlib-initiative/cuenca/go/internal/diskspace"
	"github.com/mathlib-initiative/cuenca/go/internal/frontend"
	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	"github.com/mathlib-initiative/cuenca/go/internal/identity"
)

// The refusals of a submission. A caller tells them apart: a forbidden or
// refused request is wrong as it is; a busy controller can take it later.
var (
	ErrForbidden = errors.New("the caller may not do this")
	ErrRefused   = errors.New("the request cannot run")
	ErrBusy      = errors.New("the controller takes no request at the moment")
	// ErrStartRefused is what Machine.Stage and Machine.Start wrap when the
	// machine answered and will not run the attempt. The controller then
	// abandons the attempt. Any other error of these calls says nothing
	// about the attempt, and the controller sends the start again.
	ErrStartRefused = errors.New("the machine refuses the attempt")
)

// Controller follows every request from its submission to its end. Step does
// all the work and can run at any time: every decision it takes is written
// to the store before it acts on a machine, and every action on a machine is
// safe to repeat, so a controller that stops at any point goes on from the
// store when it starts again.
type Controller struct {
	// stepping serializes placement decisions and their durable reservations.
	stepping sync.Mutex
	// sessions serializes the changes of session records (session.go). Its
	// holder takes no request lock.
	sessions sync.Mutex
	store    *Store
	config   Config
	machines map[string]Machine
	// fleetMu protects membership changes, separately from request state.
	fleetMu sync.RWMutex
	names   []string
	// draining names the machines that take no new preparation, attempt or
	// worker (SetDrain). Their running work continues. fleetMu protects it.
	draining map[string]bool
	log      *slog.Logger
	// Now is the clock; a test replaces it.
	Now func() time.Time
	// exports answers client cache exports (SetCacheExports).
	exports CacheExports
	// allowed reports whether the current policy still lets a request's
	// owner build its project (SetAccess); nil allows every request.
	allowed func(principal, owner, project string, patches bool) bool
	// outboxCursor is the outbox release mark served last.
	outboxCursor string

	wake         chan struct{}
	mu           sync.Mutex
	requestLocks map[string]*requestLock
	// lastStatus is what the last Step read from the machines.
	lastStatus map[string]*MachineStatus
	// unreachableSince is when each machine first gave no status in a row
	// of Steps; an answer deletes it. Memory only: a restart grants another
	// unreachableAfter. Step holds stepping while it uses it.
	unreachableSince map[string]time.Time
	// submitting serializes submissions, so that the count of the queue and
	// the new request are one step.
	submitting sync.Mutex
	// expired is when Step last removed what is past its retention.
	expired time.Time
	// reload is the result of the last configuration reload; mu protects it.
	reload ReloadView
	// disk keeps the free space of the store's filesystem (space.go).
	// cacheReport is the last report of the cache service, and
	// evidenceBytes the last measure of the cache evidence; mu protects
	// them.
	disk          *diskspace.Loop
	cacheReport   *CacheReport
	evidenceBytes int64
}

// RecordReload records the result of one configuration reload, so that the
// operator's tools can tell an applied reload from a refused one.
func (c *Controller) RecordReload(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reload.Generation++
	c.reload.Error = ""
	if err != nil {
		c.reload.Error = err.Error()
	}
}

// requestLock is the lock of one request while someone uses or waits for
// it.
type requestLock struct {
	mu   sync.Mutex
	uses int
}

// callLimit bounds one call to a machine, so that a machine that hangs holds
// up a step for a bounded time. Each call has its own limit: a call that
// stalls leaves the next one its whole time. A test sets a shorter limit.
var callLimit = 20 * time.Second

// streamLimit bounds one call that streams a file.
const (
	streamLimit = 5 * time.Minute // a source object or a log can be long
	// resultCopyLimit is how long the controller tries to copy the result
	// files of an ended attempt before it ends the request without them.
	// The machine keeps them until the attempt is released.
	resultCopyLimit = 10 * time.Minute
	// finishAfterCancel is how long a build may take to finish after the
	// controller cancelled it at the attempt's bound, while its machine says
	// that it runs. The build writes its result only after its cleanup,
	// which stops its remote workers and releases its workspaces one after
	// the other. The deployment's unit ends a build ten minutes after the
	// longest deadline.
	finishAfterCancel = 10 * time.Minute
	// expiryInterval is the time between two removals of what is past its
	// retention.
	expiryInterval = 15 * time.Minute
	// stepInterval is the longest time between two steps. A change that
	// the API makes starts a step at once.
	stepInterval = 2 * time.Second
	// unreachableAfter is how long a machine gives no status before the
	// controller moves a prepared source or a session away from it.
	unreachableAfter = 2 * time.Minute
	// deadlineGrace covers clock skew and network delay. The controller
	// waits this long past the deadline of an attempt or a preparation
	// that it cannot see on the machine, and sends a start again for this
	// long after the placement.
	deadlineGrace = 2 * time.Minute
)

// MachineView is one machine in an Overview.
type MachineView struct {
	InstalledTopology *hostservice.InstalledTopology `json:"installed_topology,omitempty"`
	DesiredTopology   int64                          `json:"desired_topology,omitempty"`
	TopologyCurrent   bool                           `json:"topology_current,omitempty"`
	Name              string                         `json:"name"`
	// Reachable is false when the machine did not answer the last time.
	Reachable          bool                        `json:"reachable"`
	Toolchains         buildcontext.ToolchainTable `json:"toolchains"`
	Attempts           int                         `json:"attempts"`
	MaxRunningAttempts int                         `json:"max_running_attempts"`
	HeadWorkerSlots    *int                        `json:"head_worker_slots"`
	// Workers and WorkerSlots are the workers that the machine reported and
	// the sum of their slots; MaxWorkers and MaxSlots are its limits.
	Workers     int `json:"workers"`
	WorkerSlots int `json:"worker_slots"`
	MaxWorkers  int `json:"max_workers"`
	MaxSlots    int `json:"max_slots"`
	// FreeBytes and MinFreeBytes are the machine's free space and the free
	// space below which it takes no attempt.
	FreeBytes    uint64 `json:"free_bytes"`
	MinFreeBytes uint64 `json:"min_free_bytes"`
	// UnallocatedBytes is the Btrfs unallocated space of the machine's state
	// filesystem, when the machine reports it. Metadata grows only into it.
	UnallocatedBytes *uint64 `json:"unallocated_bytes,omitempty"`
	// Templates lists the machine's sealed workspace templates, newest first.
	Templates []MachineTemplate `json:"templates,omitempty"`
	// CuencaRevision is the build of the machine's programs, when it
	// answered.
	CuencaRevision string `json:"cuenca_revision,omitempty"`
	// Draining is set while the machine takes no new work (SetDrain).
	Draining bool `json:"draining"`
	// Work is what the controller still has on the machine; a draining
	// machine whose Empty is true can leave the fleet.
	Work  MachineWork `json:"work"`
	Empty bool        `json:"empty"`
	// WorkUnknown is set when the controller could not count the work
	// (an unreadable request record); Empty is then false.
	WorkUnknown bool `json:"work_unknown,omitempty"`
}

// ReloadView is the result of the last configuration reload (SIGHUP).
// Generation counts the reloads since the start; Error is empty when the
// last one was applied.
type ReloadView struct {
	Generation int    `json:"generation"`
	Error      string `json:"error,omitempty"`
}

// Overview is the controller's view of its work, for a caller that decides
// whether to send a request here.
type Overview struct {
	Queued   int           `json:"queued"`
	Running  int           `json:"running"`
	Machines []MachineView `json:"machines"`
	Reload   ReloadView    `json:"reload"`
	// Control is the disk state of the controller's own machine.
	Control ControlView `json:"control"`
}

// Overview counts the requests that have not ended and lists the machines
// as the last Step saw them.
func (c *Controller) Overview() (Overview, error) {
	var v Overview
	active, _, err := c.store.Active()
	if err != nil {
		return v, err
	}
	for i := range active {
		if active[i].Current() != nil {
			v.Running++
		} else {
			v.Queued++
		}
	}
	v.Control = c.control()
	// Unknown work (a record that cannot be read) never shows a machine as
	// empty; the overview still answers.
	work, workErr := c.fleetWork()
	c.mu.Lock()
	defer c.mu.Unlock()
	v.Reload = c.reload
	for _, name := range c.machineNames() {
		m := MachineView{Name: name, Draining: c.isDraining(name), WorkUnknown: workErr != nil}
		if host, ok := c.machine(name).(*HostMachine); ok && host.topology != nil {
			m.DesiredTopology = host.topology.desired.Revision
			if s := c.lastStatus[name]; s != nil {
				m.TopologyCurrent = host.topology.desired.Matches(s.InstalledTopology)
			}
		}
		if w := work[name]; w != nil {
			m.Work = *w
		}
		m.Empty = workErr == nil && m.Work.Empty()
		if s := c.lastStatus[name]; s != nil {
			m.Reachable, m.Toolchains, m.Attempts, m.MaxRunningAttempts = true, s.Toolchains, s.Attempts, s.MaxRunningAttempts
			m.Workers, m.MaxWorkers, m.MaxSlots = len(s.Workers), s.MaxWorkers, s.MaxSlots
			m.FreeBytes, m.MinFreeBytes = s.FreeBytes, s.MinFreeBytes
			m.UnallocatedBytes, m.Templates = s.UnallocatedBytes, s.Templates
			m.HeadWorkerSlots = s.HeadWorkerSlots
			m.CuencaRevision = s.CuencaRevision
			m.InstalledTopology = s.InstalledTopology
			for _, w := range s.Workers {
				m.WorkerSlots += w.Slots
			}
		}
		v.Machines = append(v.Machines, m)
	}
	return v, nil
}

// New returns a controller over the store and the machines.
func New(store *Store, config Config, machines []Machine, log *slog.Logger) (*Controller, error) {
	if err := config.Validate(); err != nil {
		return nil, err
	}
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	c := &Controller{store: store, config: config, machines: map[string]Machine{}, draining: map[string]bool{}, log: log, Now: time.Now, wake: make(chan struct{}, 1), requestLocks: map[string]*requestLock{},
		disk: &diskspace.Loop{Path: store.root, Tasks: []diskspace.Task{{Name: "runtime-logs", Source: &runtimeLogs{root: store.root}}}}}
	for _, m := range machines {
		if m.Name() == "" || c.machines[m.Name()] != nil {
			return nil, fmt.Errorf("machines need distinct names")
		}
		c.machines[m.Name()] = m
		c.names = append(c.names, m.Name())
	}
	sort.Strings(c.names)
	return c, nil
}

// lock serializes the changes of one request's record between Step and the
// calls of the API. The entry of a request exists only while it is in use.
func (c *Controller) lock(request string) func() {
	c.mu.Lock()
	h := c.requestLocks[request]
	if h == nil {
		h = &requestLock{}
		c.requestLocks[request] = h
	}
	h.uses++
	c.mu.Unlock()
	h.mu.Lock()
	return func() {
		h.mu.Unlock()
		c.mu.Lock()
		if h.uses--; h.uses == 0 {
			delete(c.requestLocks, request)
		}
		c.mu.Unlock()
	}
}

func (c *Controller) signal() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// SetAccess makes the controller check, before each preparation and each
// placement, that the current policy still lets a request's owner build its
// project (identity.Authenticator.StillAllowed). Call it before Run.
func (c *Controller) SetAccess(allowed func(principal, owner, project string, patches bool) bool) {
	c.allowed = allowed
}

// stillAllowed applies SetAccess to a record.
func (c *Controller) stillAllowed(record Record) bool {
	r := record.Request
	return c.allowed == nil || c.allowed(record.Principal, record.Owner, r.Project, r.Patch != "" || r.Session != "")
}

// Submit stores a request of the caller. The second value is false when the
// request was already there. The caller must be allowed to build the commit
// of the project; the request belongs to the caller's owner. A request with
// a patch needs SubmitPatch.
func (c *Controller) Submit(caller identity.Caller, r Request) (Record, bool, error) {
	return c.SubmitPatch(caller, r, "")
}

// SubmitPatch is Submit for a request whose patch object is the staged file
// patch (Store.StagePatch), or "" for a request without a patch. The patch
// must be a valid patch object of the request's commit whose SHA-256 is
// the request's Patch. The caller removes the staged file afterwards. A
// refusal is a *Refusal (refusal.go), or wraps ErrConflict or ErrBusy.
func (c *Controller) SubmitPatch(caller identity.Caller, r Request, patch string) (Record, bool, error) {
	if err := r.Validate(); err != nil {
		return Record{}, false, invalidRequest("%v", err)
	}
	project, ok := c.config.Projects[r.Project]
	if !ok {
		return Record{}, false, invalidRequest("unknown project %s", r.Project)
	}
	authorize := caller.Authorize
	if r.Patch != "" || r.Session != "" {
		// Only a GitHub login, or a principal with policy Patches, builds a
		// patch or in a build session.
		if !caller.MayBuildPatches() {
			return Record{}, false, loginRequired()
		}
		if r.Patch != "" {
			authorize = caller.AuthorizePatch
		}
	}
	if (r.Patch == "") != (patch == "") {
		return Record{}, false, invalidRequest("the request names a patch; send the patch object in a multipart body")
	}
	if err := authorize(r.Project, r.Commit); err != nil {
		return Record{}, false, forbidden()
	}
	if r.CleanProject && !(project.NativeCache && project.WorkerCache) {
		return Record{}, false, invalidRequest("clean_project is not available for project %s", r.Project)
	}
	var joined func() error
	same := func(existing Record) (Record, bool, error) {
		// A name belongs to the owner that used it first.
		if existing.Principal != caller.Principal || existing.Owner != caller.Owner || !existing.Request.Equal(r) {
			return Record{}, false, ErrConflict
		}
		return existing, false, nil
	}
	// A known name is answered without a lock: a step holds the request's
	// lock during machine calls that take minutes. The store reads and
	// replaces a record under its own lock, so the record is whole.
	if existing, err := c.store.Load(r.RequestID); err == nil {
		return same(existing)
	}
	// A new name: the locks make the count of the queue and the new request
	// one step, and the store is asked again under them.
	c.submitting.Lock()
	defer c.submitting.Unlock()
	defer c.lock(r.RequestID)()
	if existing, err := c.store.Load(r.RequestID); err == nil {
		return same(existing)
	}
	active, damaged, err := c.store.Active()
	if err != nil {
		return Record{}, false, err
	}
	if n := len(active) + len(damaged); n >= c.config.MaxQueued {
		return Record{}, false, fmt.Errorf("%w: %d requests have not ended", ErrBusy, n)
	}
	free, _, err := c.disk.Space(c.store.root)
	if err != nil {
		return Record{}, false, fmt.Errorf("measure the free space of the store: %w", err)
	}
	if free < c.config.ReserveBytes {
		return Record{}, false, shortOfSpace()
	}
	record := Record{Request: r, Principal: caller.Principal, Owner: caller.Owner, Authority: caller.Authority(r.Commit, r.Patch),
		Priority: c.config.Priorities[caller.Principal], Frontend: project.Frontend}
	if r.Session != "" {
		c.sessions.Lock()
		defer c.sessions.Unlock()
		if joined, err = c.joinSession(caller, &record); err != nil {
			return Record{}, false, err
		}
	}
	record, created, err := c.store.SubmitPatch(record, c.Now(), patch)
	if err == nil && joined != nil {
		err = joined()
	}
	if err == nil {
		c.signal()
	}
	return record, created, err
}

// Get returns a request's record to its owner. Another caller, and a caller
// whose policy no longer grants the project, learns nothing of it: for each
// of them, and for a name without a request, the error is noRequest.
func (c *Controller) Get(caller identity.Caller, name string) (Record, error) {
	record, err := c.store.Load(name)
	if errors.Is(err, os.ErrNotExist) || err == nil && !caller.MayRead(record.Principal, record.Owner, record.Request.Project) {
		return Record{}, noRequest(name)
	}
	return record, err
}

// read returns a record to an internal principal of the request's project.
func (c *Controller) read(p Principal, name string) (Record, error) {
	record, err := c.store.Load(name)
	if err == nil && !p.allows(p.Projects, record.Request.Project) {
		return Record{}, os.ErrNotExist
	}
	return record, err
}

// Cancel asks for the end of a request. A request that has ended stays as
// it is. A build whose build ends with an outcome before the cancellation
// reaches it keeps that outcome.
func (c *Controller) Cancel(caller identity.Caller, name string) (Record, error) {
	if !requestName.MatchString(name) {
		return Record{}, os.ErrNotExist
	}
	defer c.lock(name)()
	record, err := c.Get(caller, name)
	if err != nil || record.Terminal() || record.CancelRequested {
		return record, err
	}
	record.CancelRequested = true
	if err := c.store.Save(record); err != nil {
		return record, err
	}
	c.signal()
	return record, nil
}

// Log copies the build log of the request's last attempt that has one in
// the store, or else the diagnostic of its last preparation.
func (c *Controller) Log(caller identity.Caller, name string, w io.Writer) error {
	record, err := c.Get(caller, name)
	if err != nil {
		return err
	}
	for i := len(record.Attempts); i > 0; i-- {
		f, err := os.Open(filepath.Join(c.store.ResultPath(name, i), "build.log"))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(w, f)
		return err
	}
	for i := len(record.Preparations); i > 0; i-- {
		f, err := os.Open(c.store.PreparationLogPath(name, i))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(w, f)
		return err
	}
	return os.ErrNotExist
}

// LogView describes a range that OpenLog opens.
type LogView struct {
	// Attempt is the number of the attempt whose build log it is (1 is the
	// first), or 0 for the diagnostic of a preparation.
	Attempt int
	// Live: the attempt has not ended on the controller, and its log may
	// grow.
	Live bool
	// Start is the stream position of the range's first byte, and Total
	// the length of the stream so far. Start is after the asked position
	// when rotation on the machine overwrote the bytes between them.
	Start, Total int64
}

// OpenLog opens a range of the request's current log for its owner, from
// stream position from: the build log of the attempt that still runs, read
// from its machine now, else Log's copy. Positions count the bytes that the
// build wrote, so a follower's position stays valid when the machine's
// log rotates and when the attempt ends. The caller closes the range.
func (c *Controller) OpenLog(ctx context.Context, caller identity.Caller, name string, from int64) (io.ReadCloser, LogView, error) {
	record, err := c.Get(caller, name)
	if err != nil {
		return nil, LogView{}, err
	}
	if a := record.Current(); a != nil && a.Confirmed {
		machine := c.machine(a.Machine)
		if machine == nil {
			return nil, LogView{}, ErrUnavailable
		}
		// One bound covers the call and the copy of its range.
		limit, stop := context.WithTimeout(ctx, callLimit)
		body, start, total, err := machine.LogRange(limit, a.Name, from)
		if errors.Is(err, os.ErrNotExist) {
			// The build has not written its log yet.
			body, start, total, err = io.NopCloser(strings.NewReader("")), from, 0, nil
		}
		if err != nil {
			stop()
			return nil, LogView{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
		return struct {
			io.Reader
			io.Closer
		}{body, closeThen{body, stop}}, LogView{Attempt: len(record.Attempts), Live: true, Start: start, Total: total}, nil
	}
	open := func(path string, segments string, attempt int) (io.ReadCloser, LogView, error) {
		f, err := os.Open(path)
		if err != nil {
			return nil, LogView{}, err
		}
		info, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, LogView{}, err
		}
		segs := diaglog.Segments{{Position: 0, Offset: 0, Size: info.Size()}}
		if segments != "" {
			text, err := os.ReadFile(segments)
			if err == nil {
				segs, err = diaglog.ParseSegments(string(text))
			}
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				f.Close()
				return nil, LogView{}, err
			}
		}
		total := int64(0)
		if n := len(segs); n > 0 {
			total = segs[n-1].Position + segs[n-1].Size
		}
		offset, start, n := segs.Locate(from, hostservice.MaxLogRange)
		// A cut copy is shorter than its segments say.
		n = max(min(n, info.Size()-offset), 0)
		return struct {
			io.Reader
			io.Closer
		}{io.NewSectionReader(f, offset, n), f}, LogView{Attempt: attempt, Start: start, Total: total}, nil
	}
	for i := len(record.Attempts); i > 0; i-- {
		dir := c.store.ResultPath(name, i)
		r, view, err := open(filepath.Join(dir, "build.log"), filepath.Join(dir, logSegmentsFile), i)
		if os.IsNotExist(err) {
			continue
		}
		return r, view, err
	}
	for i := len(record.Preparations); i > 0; i-- {
		r, view, err := open(c.store.PreparationLogPath(name, i), "", 0)
		if os.IsNotExist(err) {
			continue
		}
		return r, view, err
	}
	return nil, LogView{}, os.ErrNotExist
}

// Run calls Step until ctx ends: after each change that the API makes, and
// every stepInterval. It also runs the free-space loop of the store's
// filesystem.
func (c *Controller) Run(ctx context.Context) {
	var disk sync.WaitGroup
	disk.Go(func() { c.disk.Run(ctx) })
	defer disk.Wait()
	t := time.NewTicker(stepInterval)
	defer t.Stop()
	for {
		if err := c.Step(ctx); err != nil && ctx.Err() == nil {
			c.log.Error("controller step", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-c.wake:
		case <-t.C:
		}
	}
}

// Step reads the machines, follows the attempts that run, places the
// requests that wait and releases the ended attempts that machines still
// hold. Every expiryInterval it also
// removes what is past its retention. A failure on one request does not stop
// the work on the others; Step returns the failures together.
func (c *Controller) Step(ctx context.Context) error {
	c.stepping.Lock()
	defer c.stepping.Unlock()
	statuses := c.poll(ctx)
	c.mu.Lock()
	c.lastStatus = statuses
	c.mu.Unlock()
	if c.unreachableSince == nil {
		c.unreachableSince = map[string]time.Time{}
	}
	for _, name := range c.machineNames() {
		if statuses[name] != nil {
			delete(c.unreachableSince, name)
		} else if _, ok := c.unreachableSince[name]; !ok {
			c.unreachableSince[name] = c.Now()
		}
	}
	active, damaged, err := c.store.Active()
	if err != nil {
		return err
	}
	var failures []error
	for _, name := range damaged {
		failures = append(failures, fmt.Errorf("request %s: its record cannot be read", name))
	}
	// load is, for each machine, the attempts it has: those it counted when
	// it was asked, and those of this controller that it had not accepted
	// yet at that moment.
	load := map[string]int{}
	for name, status := range statuses {
		if status != nil {
			load[name] = status.Attempts
		}
	}
	for _, record := range active {
		if a := record.Current(); a != nil {
			if !a.Confirmed || record.State == StateFinalizing {
				load[a.Machine]++
			}
			if err := c.follow(ctx, record.Request.RequestID, statuses); err != nil {
				failures = append(failures, fmt.Errorf("request %s: %w", record.Request.RequestID, err))
			}
		}
	}
	pendingCache, damagedCache, err := c.store.PendingCaches()
	if err != nil {
		return errors.Join(append(failures, err)...)
	}
	for _, name := range damagedCache {
		failures = append(failures, fmt.Errorf("pending cache %s: its record cannot be read", name))
	}
	for _, record := range pendingCache {
		if record.Terminal() {
			if err := c.repairDeferredPreparation(ctx, record.Request.RequestID); err != nil {
				failures = append(failures, err)
			}
			if err := c.finishDeferredCache(record.Request.RequestID); err != nil {
				failures = append(failures, err)
			}
		}
	}
	if err := c.stepSessions(ctx, statuses); err != nil {
		failures = append(failures, err)
	}
	if active, damaged, err = c.store.Active(); err != nil {
		return errors.Join(append(failures, err)...)
	}
	// A request without a source is prepared first. A preparation takes a
	// preparation place on its machine and no compiler capacity, so it runs
	// while other requests build. preparing starts with the preparations that
	// their host has not accepted yet (a move, a host that was full); queues
	// is each machine's attempts and the sources that wait there.
	preparing, queues := map[string]int{}, heldSources(active)
	for m, n := range load {
		queues[m] += n
	}
	for _, record := range active {
		if p := record.CurrentPreparation(); p != nil && !p.Accepted {
			preparing[p.Machine]++
		}
	}
	for _, record := range active {
		if record.Current() == nil && record.Source == nil {
			if err := c.prepare(ctx, record.Request.RequestID, statuses, preparing, queues); err != nil {
				failures = append(failures, fmt.Errorf("request %s: %w", record.Request.RequestID, err))
			}
		}
	}
	if active, damaged, err = c.store.Active(); err != nil {
		return errors.Join(append(failures, err)...)
	}
	pendingReleases, err := c.store.PendingReleases()
	if err != nil {
		return errors.Join(append(failures, err)...)
	}
	var waiting []Record
	for _, record := range active {
		if record.Current() == nil && (record.Source != nil || record.CancelRequested) && record.CurrentPreparation() == nil {
			// A session's build waits for the release of the session's
			// build before it, which seals the state that it starts from.
			if !record.CancelRequested && c.sessionWaits(record, pendingReleases) {
				continue
			}
			waiting = append(waiting, record)
		}
	}
	sortWaiting(waiting)
	leftovers, err := c.heldByPendingReleases()
	if err != nil {
		return errors.Join(append(failures, err)...)
	}
	unpublished, admissionErr := c.unpublishedAttempts(active, damaged)
	if admissionErr != nil {
		failures = append(failures, admissionErr)
	}
	free := freeCapacity(statuses, active, leftovers)
	// queued counts, on each machine, the waiting requests that it prepares
	// or whose source it holds; place moves a source only to a machine
	// without them.
	queued := heldSources(active)
	for _, record := range active {
		if p := record.CurrentPreparation(); p != nil {
			queued[p.Machine]++
		}
	}
	// A build holds the native store lock of its head and cache key, and another
	// build waits for it only for buildcontext.StoreLockWait. Reserve each
	// head/key before sending a start, so a waiting request consumes no attempt
	// or workers.
	occupied := map[[2]string]bool{}
	blocked := map[string]bool{}
	for _, record := range active {
		if a := record.Current(); a != nil {
			occupied[[2]string{a.Machine, a.CacheKey}] = true
		}
		if a := record.Current(); a != nil && a.Publish {
			blocked[record.Request.Project] = true
		}
	}
	for _, record := range waiting {
		// Only a request that will publish waits for the publications
		// before it.
		native := c.config.Projects[record.Request.Project].publishes(record.Request)
		cacheBlocked := native && (admissionErr != nil || len(unpublished) >= c.config.MaxUnpublishedAttempts)
		if err := c.setCacheBackpressure(record.Request.RequestID, cacheBlocked); err != nil {
			failures = append(failures, err)
			continue
		}
		if (cacheBlocked || (native && blocked[record.Request.Project])) && !record.CancelRequested {
			continue
		}
		if err := c.place(ctx, record.Request.RequestID, statuses, load, free, queued, occupied); err != nil {
			failures = append(failures, fmt.Errorf("request %s: %w", record.Request.RequestID, err))
		}
		if latest, err := c.store.Load(record.Request.RequestID); err == nil {
			if native && len(latest.Attempts) > len(record.Attempts) {
				// Even a refused start can leave a pending release. Count the
				// new attempt until the next durable inventory proves it free.
				unpublished[latest.Attempts[len(latest.Attempts)-1].Name] = struct{}{}
			}
			if a := latest.Current(); a != nil {
				occupied[[2]string{a.Machine, a.CacheKey}] = true
			}
			if a := latest.Current(); a != nil && a.Publish {
				blocked[record.Request.Project] = true
			}
		} else {
			admissionErr = err
			failures = append(failures, err)
		}
	}
	// Running attempts grow after the waiting requests had their placement.
	if active, _, err = c.store.Active(); err != nil {
		return errors.Join(append(failures, err)...)
	}
	for _, record := range active {
		if a := record.Current(); a != nil && a.MaxLateWorkers > 0 {
			if err := c.grow(ctx, record.Request.RequestID, statuses, free); err != nil {
				failures = append(failures, fmt.Errorf("request %s: %w", record.Request.RequestID, err))
			}
		}
	}
	if err := c.releasePending(ctx, statuses); err != nil {
		failures = append(failures, err)
	}
	if err := c.releasePreparations(ctx, statuses); err != nil {
		failures = append(failures, err)
	}
	if err := c.releaseOutboxes(ctx, statuses); err != nil {
		failures = append(failures, err)
	}
	if err := c.writeBuildRecords(); err != nil {
		failures = append(failures, err)
	}
	if now := c.Now(); now.Sub(c.expired) >= expiryInterval {
		c.expired = now
		if err := c.expire(now); err != nil {
			failures = append(failures, fmt.Errorf("expiry: %w", err))
		}
	}
	return errors.Join(failures...)
}

// expire removes the requests that ended longer ago than their retention,
// and measures the cache evidence that stays.
// Source objects are not the controller's: each stays on the machine that
// prepared it until the controller releases its preparation.
func (c *Controller) expire(now time.Time) error {
	pendingCache, damagedCache, err := c.store.PendingCaches()
	if err != nil {
		return err
	}
	var failed error
	// A request stays while one of its attempts or preparations is still to
	// release: the release and the hold of that attempt's worker slots read
	// its record.
	pending, err := c.store.PendingReleases()
	if err != nil {
		return errors.Join(failed, err)
	}
	preparations, err := c.store.PendingPreparationReleases()
	if err != nil {
		return errors.Join(failed, err)
	}

	skip := map[string]bool{}
	for _, record := range pendingCache {
		skip[record.Request.RequestID] = true
	}
	for _, name := range damagedCache {
		skip[name] = true
	}
	for _, release := range pending {
		if i := strings.LastIndex(release.Attempt, "-a"); i > 0 {
			skip[release.Attempt[:i]] = true
		}
	}
	for _, release := range preparations {
		if i := strings.LastIndex(release.Attempt, "-p"); i > 0 {
			skip[release.Attempt[:i]] = true
		}
	}
	// A request stays until its build record is written.
	records, err := c.store.PendingBuildRecords(math.MaxInt)
	if err != nil {
		return errors.Join(failed, err)
	}
	for _, name := range records {
		skip[name] = true
	}
	requests, err := c.store.ExpireRequests(now.Add(-time.Duration(c.config.RequestRetentionSeconds)*time.Second), skip)
	if requests > 0 {
		c.log.Info("requests expired", "count", requests)
	}
	return errors.Join(failed, err, c.measureEvidence())
}

// capacity is what a machine can still give to the workers of new attempts.
type capacity struct{ workers, slots int }

func (r *capacity) take(slots int) { r.workers, r.slots = r.workers-1, r.slots-slots }

// freeCapacity computes the free capacity of every machine that answered:
// its limits, less what the controller holds there for its own attempts, less
// the workers of other builds that the machine reports. The controller
// holds a worker's place and its slots from the placement of an attempt to
// its end, whether the machine reports that worker or not: a build starts
// its workers some time after its start, and a machine's report is older than
// this step. An ended attempt that is still to release on a worker host
// (leftovers) holds its place the same way, because its build may have
// left a worker there.
func freeCapacity(statuses map[string]*MachineStatus, active []Record, leftovers []Attempt) map[string]*capacity {
	free, own := map[string]*capacity{}, map[string]bool{}
	for name, status := range statuses {
		if status != nil {
			free[name] = &capacity{workers: status.MaxWorkers, slots: status.MaxSlots}
		}
	}
	hold := func(a Attempt) {
		own[a.Name] = true
		for _, worker := range a.Workers {
			if r := free[worker]; r != nil {
				slots := a.WorkerSlots
				if len(a.WorkerSlotsByHost) > 0 {
					slots = a.WorkerSlotsByHost[worker]
				}
				if slots == 0 {
					// A record without WorkerSlots left the choice of the
					// slots to the machine. Such an attempt holds the whole
					// host.
					slots = statuses[worker].MaxSlots
				}
				r.take(slots)
			}
		}
	}
	for i := range active {
		if a := active[i].Current(); a != nil {
			hold(*a)
			// The head worker of the attempt takes its slots of the head
			// machine's compiler bound, which the machine's workers share.
			if r := free[a.Machine]; r != nil && a.HeadWorkerSlots != nil {
				r.slots -= *a.HeadWorkerSlots
			}
		}
	}
	for _, a := range leftovers {
		if !own[a.Name] {
			hold(a)
		}
	}
	for name, status := range statuses {
		if status == nil {
			continue
		}
		for _, w := range status.Workers {
			if !own[w.Attempt] {
				free[name].take(w.Slots)
			}
		}
	}
	return free
}

// heldByPendingReleases returns, for each ended attempt that is still to
// release on one of its worker hosts, the attempt with those worker hosts
// only.
func (c *Controller) heldByPendingReleases() ([]Attempt, error) {
	pending, err := c.store.PendingReleases()
	if err != nil {
		return nil, err
	}
	hosts := map[string][]string{}
	for _, release := range pending {
		hosts[release.Attempt] = append(hosts[release.Attempt], release.Machine)
	}
	var leftovers []Attempt
	for name, machines := range hosts {
		i := strings.LastIndex(name, "-a")
		if i <= 0 {
			continue
		}
		record, err := c.store.Load(name[:i])
		if err != nil {
			// The request is gone or damaged; the machine's report counts.
			continue
		}
		for _, a := range record.Attempts {
			if a.Name != name {
				continue
			}
			var workers []string
			for _, worker := range a.Workers {
				for _, machine := range machines {
					if worker == machine {
						workers = append(workers, worker)
					}
				}
			}
			if len(workers) > 0 {
				a.Workers = workers
				leftovers = append(leftovers, a)
			}
		}
	}
	return leftovers, nil
}

// unreachableLonger reports whether a machine has given no status for longer
// than unreachableAfter, measured from the first Step in which it gave none.
func (c *Controller) unreachableLonger(machine string) bool {
	since, ok := c.unreachableSince[machine]
	return ok && c.Now().After(since.Add(unreachableAfter))
}

// poll asks every machine for its status. A machine that does not answer has
// no entry: nothing is placed there, and nothing about it is decided.
func (c *Controller) poll(ctx context.Context) map[string]*MachineStatus {
	statuses := map[string]*MachineStatus{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, name := range c.machineNames() {
		wg.Go(func() {
			// Polls run in parallel but each scheduling step waits for all
			// of them. The shorter limit bounds the delay of an offline worker.
			limit, stop := context.WithTimeout(ctx, min(callLimit, 3*time.Second))
			defer stop()
			status, err := c.machine(name).Status(limit)
			if err != nil {
				c.log.Warn("machine status", "machine", name, "error", err)
				return
			}
			if status.Unfit != "" {
				c.log.Warn("the machine takes no attempt and no worker", "machine", name, "reason", status.Unfit)
			}
			// A draining machine is unfit for new work, as one that speaks
			// another API is: the controller still follows and releases
			// what runs there.
			if c.isDraining(name) {
				status.Draining = true
				if status.Unfit == "" {
					status.Unfit = "the machine is draining"
				}
			}
			mu.Lock()
			statuses[name] = &status
			mu.Unlock()
		})
	}
	wg.Wait()
	return statuses
}

func (c *Controller) spec(record Record, a Attempt) AttemptSpec {
	r := record.Request
	// The spec is the one of the attempt's start: late workers join through
	// Admit and never change it.
	workers, slots, byHost := initialWorkers(a)
	return AttemptSpec{Name: a.Name, Frontend: record.Frontend,
		SourceFormat: c.config.Projects[r.Project].SourceFormat, SourceSHA256: record.SourceSHA256,
		CacheKey: a.CacheKey, ToolchainSHA256: a.ToolchainSHA256, Project: r.Project, WorkerCache: a.WorkerCache, CriticalPath: a.CriticalPath, LakeArguments: r.LakeArguments(), CleanProject: r.CleanProject, Publish: a.Publish, Session: r.Session, RetryMapSHA256: a.RetryMapSHA256, DeadlineSeconds: a.DeadlineSeconds, Workers: workers, WorkerSlots: slots, WorkerSlotsByHost: byHost,
		MaxLateWorkers: a.MaxLateWorkers, MaxLateSlots: a.MaxLateSlots}
}

// send starts the attempt on its machine, which holds the prepared source.
// The record holds the time of each send before the machine hears of it, so
// the machine takes the attempt no later than that time plus callLimit.
func (c *Controller) send(ctx context.Context, record *Record) error {
	a := record.Current()
	machine, spec := c.machine(a.Machine), c.spec(*record, *a)
	c.stageRetryMap(ctx, machine, *record)
	// From here the machine may run the attempt.
	a.Started = c.Now().UTC()
	if err := c.store.Save(*record); err != nil {
		return err
	}
	short, stop := context.WithTimeout(ctx, callLimit)
	defer stop()
	err := machine.Start(short, spec)
	switch {
	case err == nil:
		a.Confirmed = true
		return c.store.Save(*record)
	case errors.Is(err, ErrStartRefused):
		return c.abandon(record, buildrun.ReasonLost, err.Error())
	}
	c.log.Warn("start", "attempt", a.Name, "machine", a.Machine, "error", err)
	return nil
}

// follow brings one running attempt forward.
func (c *Controller) follow(ctx context.Context, name string, statuses map[string]*MachineStatus) error {
	defer c.lock(name)()
	record, err := c.store.Load(name)
	if err != nil {
		return err
	}
	a := record.Current()
	if a == nil {
		return nil
	}
	machine := c.machine(a.Machine)
	if record.State == StateFinalizing {
		if a.CacheEvidence != nil && record.Cache == nil {
			raw, result, ok := c.heldResult(&record)
			if !ok {
				return fmt.Errorf("cache evidence preservation lost its copied result")
			}
			var away error
			if machine == nil {
				away = errors.New("the machine is not configured")
			}
			if err := c.complete(ctx, &record, machine, raw, result, away); err != nil {
				return err
			}
			return c.deferPreparation(ctx, &record, machine)
		}
		if record.Cache == nil {
			raw, result, ok := c.heldResult(&record)
			if !ok {
				return fmt.Errorf("native finalization lost its copied result")
			}
			if err := c.beginCachePreparation(&record, result); err != nil {
				return err
			}
			if err := c.prepareCache(ctx, &record, machine, raw, result); err != nil {
				return err
			}
			return c.deferPreparation(ctx, &record, machine)
		}
		if record.Cache.State == "pending" {
			if err := c.publicationDeadline(&record); err != nil {
				return err
			}
			if !c.Now().Before(a.CachePublicationDeadline) {
				return c.deferCache(&record)
			}
			return nil
		}
		raw, result, ok := c.heldResult(&record)
		if !ok {
			return fmt.Errorf("native finalization lost its copied result")
		}
		return c.finishCache(&record, raw, result)
	}
	// The machine counts the attempt's deadline from the moment it took the
	// attempt, which is before the last send of the start ended. After the
	// deadline and deadlineGrace, an attempt that the controller cannot see
	// has ended. Before the first send the machine holds nothing, and the
	// bound is deadlineGrace after the placement.
	bound := a.Placed.Add(deadlineGrace)
	if !a.Started.IsZero() {
		bound = a.Started.Add(callLimit + time.Duration(a.DeadlineSeconds)*time.Second + deadlineGrace)
	}
	overdue := c.Now().After(bound)
	// Once the controller has written Overdue, Overdue governs every decision
	// about the attempt, also after a restart. The controller sends the
	// cancel in each step in which it reaches the machine, and waits
	// finishAfterCancel from Overdue for a final result, whatever the machine
	// answers or does not answer. Then it ends the attempt at its deadline,
	// and decide places no other attempt after it.
	expired := !a.Overdue.IsZero() && c.Now().After(a.Overdue.Add(finishAfterCancel))
	// stopWaiting ends the attempt when its machine has no result for it,
	// or does not answer for too long.
	stopWaiting := func(reason, text string) error {
		return c.abandon(&record, reason, text)
	}
	// afterCancel decides an attempt with Overdue for which the machine gives
	// no final result.
	afterCancel := func(text string) error {
		if expired {
			return stopWaiting(buildrun.ReasonDeadline, "the attempt ran past its deadline; "+text)
		}
		return nil
	}
	// Once Seen is set and the final result is in the controller's store,
	// that result decides the request, whatever the machine answers or does
	// not answer afterwards, also after a restart. fromHeld ends the attempt
	// from it when the machine gives no final result in this step.
	heldRaw, held, holds := c.heldResult(&record)
	fromHeld := func(text string) error {
		return c.complete(ctx, &record, machine, heldRaw, held, errors.New(text))
	}
	if machine == nil || statuses[a.Machine] == nil {
		if holds {
			return fromHeld("the machine was not reached")
		}
		// Nothing is known. A second attempt now could run beside this one,
		// so the controller waits.
		if !a.Overdue.IsZero() {
			return afterCancel("the machine was not reached")
		}
		if overdue {
			return stopWaiting(buildrun.ReasonLost, "the machine was not reached until after the attempt's deadline")
		}
		return nil
	}
	if !a.Confirmed {
		// For deadlineGrace after the placement the start is sent again, while
		// the machine is a head. After that, for a request that is to be
		// cancelled, and for a machine that is no longer a head, the
		// controller only asks what the machine holds, so that the bound
		// above can pass.
		if !record.CancelRequested && statuses[a.Machine].Head && c.Now().Before(a.Placed.Add(deadlineGrace)) {
			return c.send(ctx, &record)
		}
		_, err := inspect(ctx, machine, a.Name)
		switch {
		case errors.Is(err, os.ErrNotExist):
			// No start is on its way: every send has returned.
			return stopWaiting(buildrun.ReasonLost, "the machine did not take the start")
		case err != nil:
			if overdue {
				return stopWaiting(buildrun.ReasonLost, "the machine did not answer about the attempt: "+err.Error())
			}
			return nil
		}
		a.Confirmed = true
		if err := c.store.Save(record); err != nil {
			return err
		}
	}
	// The inspection comes first. An attempt that has ended, or whose final
	// result the controller holds, is decided from its result without a
	// cancel. Every other attempt of a request that is to be cancelled, or
	// with Overdue, gets the cancel in each step that reaches the machine.
	status, err := inspect(ctx, machine, a.Name)
	if (record.CancelRequested || !a.Overdue.IsZero()) && !holds && (err != nil || !status.Ended) {
		if err := cancel(ctx, machine, a.Name); err != nil && !errors.Is(err, os.ErrNotExist) {
			c.log.Warn("cancel", "attempt", a.Name, "error", err)
		}
	}
	switch {
	case errors.Is(err, os.ErrNotExist):
		if holds {
			return fromHeld("the machine does not know the attempt")
		}
		if !a.Overdue.IsZero() {
			return afterCancel("the machine does not know the attempt")
		}
		return stopWaiting(buildrun.ReasonLost, "the machine does not know the attempt")
	case err != nil:
		if holds {
			return fromHeld("the machine did not answer about the attempt: " + err.Error())
		}
		if !a.Overdue.IsZero() {
			return afterCancel("the machine did not answer about the attempt: " + err.Error())
		}
		if overdue {
			return stopWaiting(buildrun.ReasonLost, "the machine did not answer about the attempt: "+err.Error())
		}
		return nil
	case !status.Ended:
		if holds {
			return fromHeld("the machine says that the attempt runs")
		}
		if !a.Overdue.IsZero() {
			// The cancel went out above.
			return afterCancel("it still ran after its cancel")
		}
		if !overdue {
			return nil
		}
		// The build runs past the bound. The controller cancels it and
		// waits finishAfterCancel for its result: a build that ended just
		// before its deadline is still in its cleanup. Overdue is in the
		// record before the machine gets the cancel.
		a.Overdue = c.Now().UTC()
		if err := c.store.Save(record); err != nil {
			return err
		}
		if err := cancel(ctx, machine, a.Name); err != nil {
			c.log.Warn("cancel an attempt past its deadline", "attempt", a.Name, "error", err)
		}
		return nil
	}
	result, final := finalResult(status.Result, a.Name, record.Frontend)
	switch {
	case !final && holds:
		// The machine gives no final result now; the held one decides.
		status.Result, result = heldRaw, held
	case !final && !a.Overdue.IsZero():
		// No result can come any more.
		return stopWaiting(buildrun.ReasonDeadline, "the attempt ran past its deadline and ended without a result")
	case !final:
		return stopWaiting(buildrun.ReasonLost, "the attempt ended without a result")
	}
	return c.complete(ctx, &record, machine, status.Result, result, nil)
}

// inspect and cancel are one call to a machine, each with its own limit.
func inspect(ctx context.Context, machine Machine, attempt string) (AttemptStatus, error) {
	limit, stop := context.WithTimeout(ctx, callLimit)
	defer stop()
	return machine.Inspect(limit, attempt)
}

func cancel(ctx context.Context, machine Machine, attempt string) error {
	limit, stop := context.WithTimeout(ctx, callLimit)
	defer stop()
	return machine.Cancel(limit, attempt)
}

// finalResult reads a build's result. A build writes its result while it
// runs. Only a final state, under the attempt's name, is the attempt's result;
// a process that was killed leaves an earlier one.
func finalResult(raw json.RawMessage, attempt string, selected frontend.Name) (buildrun.Result, bool) {
	var result buildrun.Result
	if err := selected.Validate(); err != nil {
		return result, false
	}
	final := json.Unmarshal(raw, &result) == nil && result.AttemptID == attempt && result.Frontend.Effective() == selected.Effective() &&
		(result.State == StateSucceeded || result.State == StateFailed || result.State == StateCancelled)
	return result, final
}

// heldResult returns the final result of the record's current attempt that
// the controller read in an earlier step: Seen is set, and the result is in
// the controller's store.
func (c *Controller) heldResult(record *Record) (json.RawMessage, buildrun.Result, bool) {
	a := cacheAttempt(record)
	if a == nil {
		return nil, buildrun.Result{}, false
	}
	if a.Seen.IsZero() {
		return nil, buildrun.Result{}, false
	}
	raw, err := os.ReadFile(filepath.Join(c.store.ResultPath(record.Request.RequestID, len(record.Attempts)), "result.json"))
	if err != nil {
		return nil, buildrun.Result{}, false
	}
	result, final := finalResult(raw, a.Name, record.Frontend)
	return raw, result, final
}

// complete ends the current attempt from its final result. The result files
// are in the controller's store before the request ends. The machine keeps
// them until the release, so a copy that fails is tried again in the next
// steps, for resultCopyLimit from Seen. away is nil when the machine answers.
// Otherwise it says why the machine gives no result files in this step: the
// controller then copies none, waits until resultCopyLimit has passed, and
// ends the request without the files that no earlier step copied.
func (c *Controller) complete(ctx context.Context, record *Record, machine Machine, raw json.RawMessage, result buildrun.Result, away error) error {
	a := record.Current()
	if a.Seen.IsZero() {
		a.Seen = c.Now().UTC()
		if err := c.store.Save(*record); err != nil {
			return err
		}
	}
	patient := c.Now().Before(a.Seen.Add(resultCopyLimit))
	if away != nil && patient {
		c.log.Warn("copy the result files", "attempt", a.Name, "error", away)
		return nil
	}
	dir, err := c.store.ResultDir(record.Request.RequestID, len(record.Attempts))
	if err != nil {
		return err
	}
	if away == nil {
		if err := writeFile(filepath.Join(dir, "result.json"), raw); err != nil {
			return err
		}
	}
	if result.HeadRecoveryRequired && !a.HeadRecoveryRequired {
		a.HeadRecoveryRequired = true
		if err := c.store.Save(*record); err != nil {
			return err
		}
	}
	if a.Publish && !a.HeadRecoveryRequired {
		if err := c.beginCachePreparation(record, result); err != nil {
			return err
		}
		if err := c.preserveCacheEvidence(ctx, record, machine, raw); err != nil {
			record.State = StateFinalizing
			record.Error = "preserve native cache evidence: " + err.Error()
			return c.store.Save(*record)
		}
		record.Error = ""
	}
	// fetch copies one result file. Without the machine, the copy of an
	// earlier step counts.
	fetch := func(file string, copyFile func() error) error {
		if away == nil {
			return copyFile()
		}
		if _, err := os.Stat(filepath.Join(dir, file)); err == nil {
			return nil
		}
		return away
	}
	// The notes about result files that the controller did not copy stay
	// with the attempt (ResultFilesNote), so that a later finalization from
	// the stored result keeps them.
	var note string
	if err := fetch("build.log", func() error { return c.copyLog(ctx, machine, a.Name, dir) }); err != nil {
		if patient {
			c.log.Warn("copy the build log", "attempt", a.Name, "error", err)
			return nil
		}
		note += fmt.Sprintf(" (the build log was not copied: %v)", err)
	}
	if policy := c.config.Projects[record.Request.Project].RuntimeLogs; policy == RuntimeLogsAlways || (policy == RuntimeLogsFailures && result.State != StateSucceeded) {
		err := fetch("runtime-logs.tar", func() error {
			// The runtime logs are optional. The controller keeps the
			// reserve for the state of requests: a copy of the longest
			// runtime logs must not take the free space below it.
			if free, _, err := c.disk.Space(c.store.root); err == nil && free < c.config.ReserveBytes+uint64(maxRuntimeLogsBytes) {
				return errBelowReserve
			}
			return c.copyStream(ctx, machine.RuntimeLogs, a.Name, dir, "runtime-logs.tar", maxRuntimeLogsBytes, "")
		})
		switch {
		case errors.Is(err, errBelowReserve):
			note += fmt.Sprintf(" (the runtime logs were not copied: the free space of the control volume is below the sum of reserve_bytes and %d bytes)", maxRuntimeLogsBytes)
		case errors.Is(err, errPassedLimit):
			// A copy of the same logs would pass the limit again.
			note += fmt.Sprintf(" (the runtime logs were not kept: they are longer than %d bytes)", maxRuntimeLogsBytes)
		case err != nil && !errors.Is(err, os.ErrNotExist):
			if patient {
				c.log.Warn("copy the runtime logs", "attempt", a.Name, "error", err)
				return nil
			}
			note += fmt.Sprintf(" (the runtime logs were not copied: %v)", err)
		}
	}
	a.ResultFilesNote = note
	if a.HeadRecoveryRequired {
		// A failed retention write is not proof that outputs may be deleted.
		// Keep the head and original result; only remote cleanup is automatic.
		a.Outcome, a.Failure, a.Reason, a.Error, a.Result, a.Ended = result.State, result.Failure, result.Reason, result.Error+a.ResultFilesNote, raw, c.Now().UTC()
		for _, worker := range a.Workers {
			if err := c.store.AddPendingRelease(a.Name, worker); err != nil {
				return err
			}
		}
		return c.decide(record)
	}
	if a.Publish && (result.State == StateSucceeded || result.State == StateFailed && result.Failure == buildrun.FailureBuild && result.HeadRetained && result.BuildExitCode != nil && *result.BuildExitCode != 0) {
		return c.prepareCache(ctx, record, machine, raw, result)
	}
	a.Outcome, a.Failure, a.Reason, a.Error, a.Result, a.Ended = result.State, result.Failure, result.Reason, result.Error+a.ResultFilesNote, raw, c.Now().UTC()
	// The head keeps the attempt's record, result and log until they are
	// released; the result files are in the store now. A build that could
	// not clean up may also have left workers and workspaces on its worker
	// hosts.
	if err := c.queueRelease(*a, !result.Cleanup); err != nil {
		return err
	}
	// This end has no publishable result: the attempt's outboxes may go.
	if err := c.queueOutboxRelease(*record, *a); err != nil {
		return err
	}
	return c.decide(record)
}

// The limits of the result files that the controller copies. The build
// shapes these files, and the copies are on the controller's disk. Tests set
// smaller limits.
var (
	// maxBuildLogBytes bounds the build log. It is the cut of one file of
	// the runtime logs on the machine. Host machines provide a bounded
	// beginning-and-end view so late diagnostics survive this storage limit.
	maxBuildLogBytes int64 = attempt.MaxRuntimeLogBytes
	// maxRuntimeLogsBytes bounds the archive of the runtime logs.
	maxRuntimeLogsBytes int64 = 1 << 30
)

// errPassedLimit says that a stream is longer than the limit of its copy.
var errPassedLimit = errors.New("the stream is longer than the limit of its copy")

// errBelowReserve says that the free space of the store's filesystem is
// below Config.ReserveBytes.
var errBelowReserve = errors.New("the free space of the store is below the reserve")

func (c *Controller) copyLog(ctx context.Context, machine Machine, attempt, dir string) error {
	cut := fmt.Sprintf("[The controller cut the build log here: the log is longer than %d bytes.]", maxBuildLogBytes)
	// The segments are on disk before the copy takes its name: a stored log
	// never lacks the segments that place it in the build's stream. A
	// failed copy leaves no build.log, so the next copy writes both again.
	read := func(ctx context.Context, name string, w io.Writer) error {
		segs, err := machine.Log(ctx, name, w)
		if err != nil && segs == nil && !errors.Is(err, errPassedLimit) {
			// Nothing came: keep what an earlier copy stored.
			return err
		}
		return errors.Join(err, storeSegments(dir, segs))
	}
	err := c.copyStream(ctx, read, attempt, dir, "build.log", maxBuildLogBytes, cut)
	if errors.Is(err, os.ErrNotExist) {
		// The attempt ended before Lake wrote a line.
		if err = storeSegments(dir, nil); err == nil {
			err = writeFile(filepath.Join(dir, "build.log"), nil)
		}
	}
	return err
}

// storeSegments keeps the segments of a stored build log, or removes them
// when the copy is the stream from its start.
func storeSegments(dir string, segs diaglog.Segments) error {
	path := filepath.Join(dir, logSegmentsFile)
	if segs == nil {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return writeFile(path, []byte(segs.String()))
}

// closeThen closes c, then calls after.
type closeThen struct {
	c     io.Closer
	after func()
}

func (c closeThen) Close() error {
	err := c.c.Close()
	c.after()
	return err
}

// logSegmentsFile places a stored build log in the stream that the build
// wrote (diaglog.Segments). Without it, the copy is that stream from its start.
const logSegmentsFile = "build.log.segments"

// copyStream stores one of an attempt's result files, whole or not at all.
// It reads at most limit bytes of the stream. A longer stream is stored with
// its first limit bytes and the line cut at their end, or, when cut is empty,
// not stored, and copyStream returns errPassedLimit.
func (c *Controller) copyStream(ctx context.Context, read func(context.Context, string, io.Writer) error, attempt, dir, file string, limit int64, cut string) error {
	f, err := os.CreateTemp(dir, ".copy-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	bounded, stop := context.WithTimeout(ctx, streamLimit)
	defer stop()
	w := &limitWriter{w: f, left: limit, last: '\n'}
	err = read(bounded, attempt, w)
	if w.passed {
		// The reader stopped at the error of the writer.
		err = errPassedLimit
		if cut != "" {
			if w.last != '\n' {
				cut = "\n" + cut
			}
			_, err = io.WriteString(f, cut+"\n")
		}
	}
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(dir, file)); err != nil {
		return err
	}
	// The machine deletes its copy at the release; this one must last.
	return syncDir(dir)
}

// limitWriter writes at most left bytes to w. The write that would pass the
// limit writes what fits and fails with errPassedLimit.
type limitWriter struct {
	w      io.Writer
	left   int64
	passed bool
	// last is the last byte written.
	last byte
}

func (l *limitWriter) Write(p []byte) (int, error) {
	fits := p
	if int64(len(p)) > l.left {
		fits, l.passed = p[:l.left], true
	}
	n, err := l.w.Write(fits)
	l.left -= int64(n)
	if n > 0 {
		l.last = fits[n-1]
	}
	if err == nil && l.passed {
		err = errPassedLimit
	}
	return n, err
}

// queueRelease records a pending release of an ended attempt on its head
// and, when workers is true, on its worker hosts. An attempt with a cleanup
// receipt queues no worker release: each worker host already confirmed its
// release, or got a durable pending release (CleanupDeferredWorkers) before
// the receipt was saved. Only that host's confirmation or the machine's
// retirement removes such a release, so publication never writes one again,
// also not for a machine that an operator retired in between.
func (c *Controller) queueRelease(a Attempt, workers bool) error {
	machines := []string{a.Machine}
	if workers && a.CleanupReconciliation == nil {
		machines = append(machines, a.Workers...)
	}
	for _, machine := range machines {
		if err := c.store.AddPendingRelease(a.Name, machine); err != nil {
			return err
		}
	}
	return nil
}

// abandon ends the current attempt without its result: the controller stops
// waiting for it. Its build may still run, and it may hold workers and
// workspaces on every machine of the attempt.
func (c *Controller) abandon(record *Record, reason, text string) error {
	a := record.Current()
	if err := c.queueRelease(*a, true); err != nil {
		return err
	}
	// An abandoned attempt never publishes; its outboxes may go.
	if err := c.queueOutboxRelease(*record, *a); err != nil {
		return err
	}
	a.Outcome, a.Failure, a.Reason, a.Error, a.Ended = OutcomeAbandoned, buildrun.FailureInfrastructure, reason, text, c.Now().UTC()
	return c.decide(record)
}

// retryable reports whether another attempt can pass where this one did not.
func retryable(a Attempt) bool {
	switch {
	case a.Outcome == StateCancelled:
		// Nobody asked the controller for it: the machine stopped it.
		return true
	case a.Failure != buildrun.FailureInfrastructure:
		return false
	}
	return a.Reason == buildrun.ReasonLost || a.Reason == buildrun.ReasonExecutor || a.Reason == buildrun.ReasonInterrupted
}

// decide sets the request's state after its last attempt ended.
func (c *Controller) decide(record *Record) error {
	a := record.Attempts[len(record.Attempts)-1]
	switch {
	case a.HeadRecoveryRequired:
		// Recovery owns the original head; a retry must not hide that hold.
		record.State, record.Failure, record.Reason, record.Error, record.Retryable = a.Outcome, a.Failure, a.Reason, a.Error, false
	case a.Outcome == StateSucceeded:
		// A build that ended before a cancellation reached it keeps its
		// outcome, without the reason of that cancellation.
		record.State, record.Reason = StateSucceeded, ""
	case a.Outcome == StateFailed && (a.Failure == buildrun.FailureBuild || a.Failure == buildrun.FailureOutputs):
		record.State, record.Failure, record.Reason, record.Error = StateFailed, a.Failure, "", a.Error
	case record.CancelRequested:
		// Reason stays: the controller's reason of the cancellation
		// (cancelRequest), or none for the owner's.
		record.State = StateCancelled
	case a.Outcome == StateCancelled && !a.Overdue.IsZero():
		// The controller cancelled the attempt at its bound.
		record.State, record.Failure, record.Reason, record.Error, record.Retryable = StateFailed, buildrun.FailureInfrastructure, buildrun.ReasonDeadline, "the attempt ran past its deadline and was cancelled", true
	case retryable(a) && a.Overdue.IsZero() && len(record.Attempts) < c.config.MaxAttempts:
		// An attempt with Overdue ran past its bound and was cancelled there.
		// It gets no other attempt: its build may still run.
		// The other attempt prepares the source again, on a machine that
		// neither prepared it nor ran an attempt first (the same digest).
		record.State = StateQueued
		if err := c.moveSource(record, "the attempt's machine failed; preparing the source again"); err != nil {
			return err
		}
	default:
		record.State, record.Failure, record.Reason, record.Error, record.Retryable = StateFailed, buildrun.FailureInfrastructure, a.Reason, a.Error, retryable(a)
	}
	if record.Terminal() {
		record.Ended = c.Now().UTC()
		if err := c.releaseSource(record); err != nil {
			return err
		}
	}
	c.log.Info("attempt ended", "attempt", a.Name, "outcome", a.Outcome, "failure", a.Failure, "reason", a.Reason, "request_state", record.State)
	return c.store.Save(*record)
}

// moveToIdleHead gives up the source of a waiting request whose prepared
// machine answers but cannot start it, and prepares it again on a machine
// that could be its head now and waits for nothing: no attempt place taken,
// nothing prepared or held there, and no earlier preparation or attempt of
// the request. Only the prepared machine can be the head (place), so a
// request prepared on a busy head waits behind that head's queue while
// another head is idle; a new preparation takes seconds. The move starts the
// new preparation itself, so the request goes to that machine. It costs no
// preparation try, and a request moves once for each attempt it has had,
// plus once. A session's request stays on its session's head. queued counts
// the new preparation, so one step moves one source to a machine.
func (c *Controller) moveToIdleHead(record *Record, statuses map[string]*MachineStatus, load, queued map[string]int, tried map[string]bool, canExecute func(string) bool) error {
	if record.Request.Session != "" || statuses[record.Source.Machine] == nil {
		return nil
	}
	used := maps.Clone(tried)
	moves := 0
	for _, p := range record.Preparations {
		used[p.Machine] = true
		if p.Moved {
			moves++
		}
	}
	if moves > len(record.Attempts) {
		return nil
	}
	project := c.config.Projects[record.Request.Project]
	environment := c.config.Toolchains[record.Toolchain]
	for _, m := range c.machineNames() {
		s := statuses[m]
		if used[m] || s == nil || !s.Head || s.Draining || s.Unfit != "" || !s.supports(record.Toolchain, environment) ||
			s.SourceFormat != project.SourceFormat || s.FreeBytes < s.MinFreeBytes || s.MaxPreparations < 1 || s.Preparations > 0 ||
			queued[m] > 0 || load[m] >= s.MaxRunningAttempts || !canExecute(m) {
			continue
		}
		from := record.Source.Machine
		for i := range record.Preparations {
			if record.Preparations[i].Name == record.Source.Preparation {
				record.Preparations[i].Moved = true
			}
		}
		if err := c.moveSource(record, ""); err != nil {
			return err
		}
		queued[m]++
		record.Preparations = append(record.Preparations, Preparation{Name: fmt.Sprintf("%s-p%d", record.Request.RequestID, len(record.Preparations)+1), Machine: m, Placed: c.Now().UTC()})
		record.State = StatePreparing
		c.log.Info("source moved to an idle head", "request", record.Request.RequestID, "from", from, "to", m)
		return c.store.Save(*record)
	}
	return nil
}

// place starts an attempt of a waiting request when a machine fits. When the
// prepared machine cannot start it and another head is idle, it moves the
// source there (moveToIdleHead).
func (c *Controller) place(ctx context.Context, name string, statuses map[string]*MachineStatus, load map[string]int, free map[string]*capacity, queued map[string]int, occupied map[[2]string]bool) error {
	defer c.lock(name)()
	record, err := c.store.Load(name)
	if err != nil || record.Terminal() || record.Current() != nil {
		return err
	}
	if record.CancelRequested {
		record.State, record.Ended, record.BlockedReason = StateCancelled, c.Now().UTC(), ""
		return c.end(&record)
	}
	if record.Source == nil {
		return nil
	}
	r := record.Request
	if !c.stillAllowed(record) {
		return c.revoke(&record)
	}
	project := c.config.Projects[r.Project]
	environment, ok := c.config.Toolchains[record.Toolchain]
	if !ok || environment.CacheKey != record.CacheKey || environment.SHA256 != record.ToolchainSHA256 {
		record.State, record.Failure, record.Reason, record.Retryable, record.Ended = StateFailed, buildrun.FailureInfrastructure, buildrun.ReasonSetup, true, c.Now().UTC()
		record.Error = "the project has no build environment for the request's toolchain any more"
		return c.end(&record)
	}
	// A draining machine keeps the source until another machine can prepare
	// it; that move costs no preparation try.
	if s := statuses[record.Source.Machine]; s != nil && s.Draining {
		if c.preparationMachine(record, statuses, map[string]int{}, nil) == "" {
			return nil
		}
		for i := range record.Preparations {
			if record.Preparations[i].Name == record.Source.Preparation {
				record.Preparations[i].Drained = true
			}
		}
		if err := c.moveSource(&record, "the prepared machine drains; preparing the source again"); err != nil {
			return err
		}
		return c.store.Save(record)
	}
	// A prepared machine that is unfit, unreachable for longer than
	// unreachableAfter, or out of the configuration cannot be the head; the
	// source is prepared again elsewhere, within MaxPreparationTries.
	if s := statuses[record.Source.Machine]; s != nil && s.Unfit != "" || s == nil && (c.unreachableLonger(record.Source.Machine) || c.machine(record.Source.Machine) == nil) {
		if err := c.moveSource(&record, "the prepared machine is not available; preparing the source again"); err != nil {
			return err
		}
		return c.store.Save(record)
	}
	// fits reports whether a machine can be the head: it has the build
	// environment and the source format, and is neither short of free space
	// nor unfit.
	// Only the machine that prepared the source can be the head.
	fits := func(machine string) bool {
		s := statuses[machine]
		return machine == record.Source.Machine && s != nil && s.Unfit == "" && s.supports(record.Toolchain, environment) && s.SourceFormat == project.SourceFormat && s.FreeBytes >= s.MinFreeBytes
	}
	tried := map[string]bool{}
	for _, a := range record.Attempts {
		tried[a.Machine] = true
	}
	// Check execution capacity before choosing the head. Otherwise a busy
	// remote fleet can consume an attempt on a head that cannot compile.
	// A build refuses a worker host of another Cuenca revision, so a head
	// takes worker hosts of its own revision only.
	workerHosts := func(head string) []string {
		var hosts []string
		for _, machine := range c.machineNames() {
			s := statuses[machine]
			if machine == head || s == nil || s.Unfit != "" || !s.supports(record.Toolchain, environment) || s.SourceFormat != project.SourceFormat || s.MaxWorkers < 1 || s.MaxSlots < 1 || s.FreeBytes < s.MinFreeBytes ||
				s.CuencaRevision != statuses[head].CuencaRevision || !statuses[head].Roster.Connected(s.Roster) {
				continue
			}
			hosts = append(hosts, machine)
		}
		return hosts
	}
	workerSlotLimit := project.WorkerSlots
	if workerSlotLimit == 0 {
		workerSlotLimit = 1024
	}
	workerSlots := func(machine string) int {
		return min(workerSlotLimit, statuses[machine].MaxSlots)
	}
	canExecute := func(head string) bool {
		if project.NativeCache && occupied[[2]string{head, record.CacheKey}] {
			return false
		}
		if slots := statuses[head].HeadWorkerSlots; slots != nil && *slots > 0 {
			return true
		}
		if project.MaxRemoteWorkers == 0 {
			return false
		}
		for _, machine := range workerHosts(head) {
			if free[machine].workers >= 1 && free[machine].slots >= workerSlots(machine) {
				return true
			}
		}
		return false
	}
	head := ""
	// A machine that an earlier attempt used comes after the others. Among
	// those, the least loaded comes first.
	for _, fresh := range []bool{true, false} {
		for _, machine := range c.machineNames() {
			if !fits(machine) || !statuses[machine].Head || tried[machine] == fresh || load[machine] >= statuses[machine].MaxRunningAttempts || !canExecute(machine) {
				continue
			}
			if head == "" || load[machine] < load[head] {
				head = machine
			}
		}
		if head != "" {
			break
		}
	}
	if head == "" {
		return c.moveToIdleHead(&record, statuses, load, queued, tried, canExecute)
	}
	// The machine must still hold the prepared source; a lost one is
	// prepared again (prepare checks that the digest stays the same).
	if held, err := hasSource(ctx, c.machine(head), record.SourceSHA256); err != nil {
		c.log.Warn("ask the machine for the prepared source", "request", name, "machine", head, "error", err)
		return nil
	} else if !held {
		// The host may still keep the preparation's record; it is released.
		if err := c.moveSource(&record, "the prepared source was lost; preparing it again"); err != nil {
			return err
		}
		return c.store.Save(record)
	}
	a := Attempt{NativeCache: project.NativeCache, Publish: project.publishes(record.Request), Name: fmt.Sprintf("%s-a%d", name, len(record.Attempts)+1), Machine: head, CacheKey: record.CacheKey, ToolchainSHA256: record.ToolchainSHA256,
		DeadlineSeconds: project.DeadlineSeconds, Placed: c.Now().UTC()}
	if slots := statuses[head].HeadWorkerSlots; slots != nil {
		value := *slots
		a.HeadWorkerSlots = &value
		// The next placement of this step sees the head worker's slots taken.
		if r := free[head]; r != nil {
			r.slots -= value
		}
	}
	// A worker host has the environment, is not short of free space and is
	// not unfit.
	hosts := workerHosts(head)
	wish := project.MaxRemoteWorkers
	if wish > 0 && len(hosts) > 0 {
		// The machine with the fewest attempts first, then the one with
		// the most free slots. A machine without capacity for one more
		// worker would refuse it, and the attempt would be abandoned.
		sort.SliceStable(hosts, func(i, j int) bool {
			if load[hosts[i]] != load[hosts[j]] {
				return load[hosts[i]] < load[hosts[j]]
			}
			return free[hosts[i]].slots > free[hosts[j]].slots
		})
		slotsByHost := make(map[string]int)
		for _, machine := range hosts {
			slots := workerSlots(machine)
			if len(a.Workers) < wish && free[machine].workers >= 1 && free[machine].slots >= slots {
				a.Workers = append(a.Workers, machine)
				slotsByHost[machine] = slots
				free[machine].take(slots)
			}
		}
		// The record lists the worker hosts in a fixed order.
		sort.Strings(a.Workers)
		if len(a.Workers) > 0 {
			a.WorkerSlots = slotsByHost[a.Workers[0]]
			for _, slots := range slotsByHost {
				if slots != a.WorkerSlots {
					a.WorkerSlots, a.WorkerSlotsByHost = 0, slotsByHost
					break
				}
			}
		}
	}
	a.WorkerCache = project.WorkerCache
	// Lake ranks the current import graph; the head sizes the slots.
	a.CriticalPath = true
	// The workers that the placement did not find may join while it runs.
	lateCeiling(&a, project, wish)
	// An infrastructure retry of a publishing request pins the retry map of
	// the attempt before it (retry.go), before the first send.
	a.RetryMapSHA256 = c.retryMapFor(ctx, record, a)
	// The attempt is in the record before the machine hears of it. A
	// controller that stops here finds it and sends the start again.
	record.Attempts = append(record.Attempts, a)
	record.State, record.BlockedReason = StateRunning, ""
	load[head]++
	if err := c.store.Save(record); err != nil {
		return err
	}
	return c.send(ctx, &record)
}

// templateMachine is optional: a machine whose host can seal the head
// workspace of an attempt as a template before it releases the attempt. The
// answer is the outcome of the seal.
type templateMachine interface {
	ReleaseSealed(ctx context.Context, name string) (TemplateSeal, error)
}

// recordSeal writes the outcome of an attempt's seal into the attempt's
// record, so that the control plane knows which heads became templates
// without the host's log.
func (c *Controller) recordSeal(name string, seal TemplateSeal) error {
	i := strings.LastIndex(name, "-a")
	if i <= 0 {
		return nil
	}
	record, err := c.store.Load(name[:i])
	if errors.Is(err, os.ErrNotExist) {
		// The record is past its retention; the release still counts.
		return nil
	}
	if err != nil {
		return err
	}
	for j := range record.Attempts {
		if record.Attempts[j].Name == name {
			record.Attempts[j].TemplateSeal = &seal
			return c.store.Save(record)
		}
	}
	return nil
}

// sealsTemplate reports whether the release of an attempt on a machine
// first asks the machine to seal the attempt's head workspace as a template.
// The records of the request and its session decide it at each release, so a
// release that is sent again after the session ended asks for none. The
// controller decides only what it alone knows: the cache service accepted the
// publication of this attempt, or the attempt is a build of a session that is
// still open; and the machine is the attempt's head. The name of a session
// that ended can belong to another caller by the time that a machine is back,
// so the open session must list the request. The host decides the rest from
// its own record of the attempt (hostservice sealScope): the attempt publishes
// or belongs to a session, its build ran to its end (and succeeded, to
// publish), and a publishing build ran without --no-build and without a Lake
// option that changes its configuration.
// A seal never blocks the release.
func (c *Controller) sealsTemplate(name, machine string) bool {
	i := strings.LastIndex(name, "-a")
	if i <= 0 {
		return false
	}
	record, err := c.store.Load(name[:i])
	if err != nil {
		return false
	}
	session := c.sessionOf(record.Request)
	if record.Request.Session != "" && (session == nil || session.State != SessionOpen || !slices.Contains(session.Requests, name[:i])) {
		return false
	}
	if session == nil && (record.Cache == nil || record.Cache.State != "published" || record.Cache.Attempt != name) {
		return false
	}
	for _, a := range record.Attempts {
		if a.Name == name {
			return a.Machine == machine
		}
	}
	return false
}

// releasePending stops and releases every ended attempt that is still to
// release, on the machines that answer. A pending release stays recorded
// until its machine has released the attempt: a machine that is away, or out
// of the configuration for a time, releases it when it is back.
func (c *Controller) releasePending(ctx context.Context, statuses map[string]*MachineStatus) error {
	pending, err := c.store.PendingReleases()
	if err != nil {
		return err
	}
	for _, release := range pending {
		attempt, name := release.Attempt, release.Machine
		machine := c.machine(name)
		if machine == nil {
			c.log.Warn("pending release on a machine that is not configured", "attempt", attempt, "machine", name)
			continue
		}
		if statuses[name] == nil {
			continue
		}
		// A controller that stopped between the mark of a pending release and
		// the record of the attempt's end follows the attempt again; its
		// release is not due yet.
		if i := strings.LastIndex(attempt, "-a"); i > 0 {
			if record, err := c.store.Load(attempt[:i]); err == nil {
				if a := record.Current(); a != nil && a.Name == attempt {
					continue
				}
			}
		}
		// An attempt that has ended, or that the machine does not know (a
		// worker host), is released without a cancel. One that may still run
		// gets the cancel, and its release waits for its end. Each call has
		// its own limit.
		status, err := inspect(ctx, machine, attempt)
		if (err == nil && !status.Ended) || (err != nil && !errors.Is(err, os.ErrNotExist)) {
			if e := cancel(ctx, machine, attempt); e != nil && !errors.Is(e, os.ErrNotExist) {
				c.log.Warn("cancel an attempt before its release", "attempt", attempt, "machine", name, "error", e)
			}
			if err != nil {
				c.log.Warn("release an ended attempt", "attempt", attempt, "machine", name, "error", err)
			}
			continue
		}
		var seal *TemplateSeal
		limit, stop := context.WithTimeout(ctx, callLimit)
		if sealer, ok := machine.(templateMachine); ok && c.sealsTemplate(attempt, name) {
			var outcome TemplateSeal
			if outcome, err = sealer.ReleaseSealed(limit, attempt); err == nil {
				seal = &outcome
			}
		} else {
			err = machine.Release(limit, attempt)
		}
		stop()
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			c.log.Warn("release an ended attempt", "attempt", attempt, "machine", name, "error", err)
			continue
		}
		if seal != nil {
			c.log.Info("template seal", "attempt", attempt, "machine", name, "sealed", seal.Template != nil, "reason", seal.Reason)
			// The pending release stays until the outcome is recorded; the
			// host answers a repeated release with the same template.
			if err := c.recordSeal(attempt, *seal); err != nil {
				return err
			}
		}
		if err := c.store.RemovePendingRelease(release); err != nil {
			return err
		}
	}
	return nil
}
