// Package coord implements the gRPC CoordinatorService.
//
// One coordinator tracks workers, assigns jobs and records artifact
// locations for an attempt. Workers register, refresh their registration
// and announce locations. The stub requests a slot and arranges transfers.
// Artifact bytes move directly between the head and the workers.
//
// Assign checks memory and slots before it applies the preferred worker
// and input locality rules. Waiters listen on the current freed channel.
// signalFreedLocked closes it and supplies a new one under the same mutex.
package coord

import (
	"context"
	"crypto/rand"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/mathlib-initiative/cuenca/go/internal/attemptid"
	"github.com/mathlib-initiative/cuenca/go/internal/grpcutil"
	"github.com/mathlib-initiative/cuenca/go/internal/missing"
	"github.com/mathlib-initiative/cuenca/go/internal/peer"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

// maxReports bounds the report history for Metrics. Report updates
// participant totals and memory estimates before trimming this buffer.
const maxReports = 100_000

// maxParticipants bounds the participant sums. Reports of further
// participants sum under "".
const maxParticipants = 1024

// Retain unreleased identities after slot expiry so late completion stays
// idempotent. Refuse more assignments instead of discarding accounting evidence.
const maxUnreleasedAssignments = 100_000

// sweepInterval is how often Serve scans for dead workers and leaked slots.
// EvictAfter and AssignTTL are much longer and decide liveness, so this
// interval can be coarse.
//
// Timing invariant (each constant is defined with its owner):
//
//	worker heartbeatInterval (10s) + one sweepInterval (5s) < EvictAfter (30s)
//
// so a healthy worker can miss one heartbeat and survive. Stubs renew an
// assignment every AssignTTL / 3 during a try. Retries exclude failed workers
// without waiting for heartbeat eviction.
const sweepInterval = 5 * time.Second

// Defaults for Options; see the field docs there.
const (
	DefaultEvictAfter = 30 * time.Second
	DefaultAssignTTL  = 30 * time.Minute
)

// workerEntry is the coordinator's record of one worker. Server.mu guards
// every change.
//
// `capacity` is the worker's concurrent-job slot count (from
// RegisterReq.Slots); `assigned` holds one record per outstanding Assign, in
// creation order, so len(assigned) is the in-use count. The sweep expires
// slots that the stub did not renew or release. A worker is "free" when
// inUse() < capacity.
type workerEntry struct {
	attemptID, instanceID string
	participant           string
	id                    int32
	grpcAddr              string
	blobAddr              string
	capacity              int32
	assigned              []assignment
	unreleased            map[string]struct{}
	jobsDone              int32
	lastSeen              time.Time
	// memLimit is the registered memory of the worker's jobs; zero is
	// unknown. claim is the job that waits for memory here (memory.go).
	memLimit int64
	claim    *memoryClaim
}

type assignment struct {
	id string
	at time.Time
	// memory is the job's reserved memory estimate; zero is unknown.
	memory int64
}

func (w *workerEntry) inUse() int32 { return int32(len(w.assigned)) }

// Server implements pb.CoordinatorServiceServer.
type Server struct {
	pb.UnimplementedCoordinatorServiceServer

	log *slog.Logger
	// token is the build capability that ServeListener requires.
	token string
	// dialOpts apply to every outbound gRPC client (the GetMetrics fan-out).
	dialOpts []grpc.DialOption

	// Liveness windows; see Options.
	evictAfter    time.Duration
	assignTTL     time.Duration
	emptyPoolWait time.Duration

	mu sync.Mutex
	// freed is closed and replaced when a slot can have become free, such as
	// at a registration, a release or an expiry (signalFreedLocked). A
	// waiting Assign selects on the channel that it read under mu, and on
	// ctx.Done.
	freed chan struct{}
	// waiting counts the Assign calls that wait for a worker slot.
	waiting  atomic.Int64
	workers  map[int32]*workerEntry
	byAddr   map[string]*workerEntry // grpcAddr → entry; RegisterWorker upsert key
	nextID   int32
	reports  []*pb.JobReport
	artifact map[string]map[int32]struct{} // head-path → worker ids
	rosters  map[string]peer.Roster        // installed network at participant admission
	// participantOf keeps the participant of every worker ID, also after
	// the worker's eviction; IDs are never reused. byParticipant sums every
	// job report by the participant of its worker, without the cap of
	// reports. A worker without a participant sums under "".
	participantOf map[int32]string
	byParticipant map[string]*pb.MetricsTotals
	startedAt     time.Time

	// chooser picks a worker from the free pool in Assign (affinity.go). Set
	// once at construction.
	chooser  Chooser
	affinity affinityMetrics
	// memory estimates the jobs' peak memory (memory.go). Never nil.
	memory *MemoryHistory
}

// Options tunes a coordinator. The zero value gives the defaults.
type Options struct {
	// EmptyPoolWait bounds waiting for this build's workers to register.
	// Busy eligible workers do not consume the timeout; negative disables it.
	EmptyPoolWait time.Duration
	// EvictAfter drops a worker whose last RegisterWorker heartbeat is
	// older than this, freeing its state and artifact-map entries.
	// 0 → DefaultEvictAfter; negative → never evict.
	EvictAfter time.Duration
	// Prefer is the gRPC address of a worker that takes every job while it
	// has a free slot, before the chooser looks at the others. A build
	// sets it to the worker that shares the head's files, where a job needs
	// no transfer.
	Prefer string
	// AssignTTL reclaims a slot whose Release never arrived (stub killed
	// mid-job) once its last renewal is older than this. A stub renews its
	// reservation at a third of this TTL.
	// 0 → DefaultAssignTTL; negative → never reclaim.
	AssignTTL time.Duration
	// DialOpts are appended to the standard options when the coordinator
	// dials workers (Metrics fan-out).
	DialOpts []grpc.DialOption
	// BuildToken is the build capability. When it is set, every call to
	// the coordinator must carry it, and the coordinator sends it to the
	// workers. Empty checks nothing (in-process tests only).
	BuildToken string
	// MemoryHistory estimates the memory of jobs from earlier builds. Nil
	// starts empty; the build still learns from its own job reports.
	MemoryHistory *MemoryHistory
}

// New returns an unstarted coordinator with the default options.
// dialOpts may be nil; the standard grpcutil options always apply.
func New(log *slog.Logger, dialOpts ...grpc.DialOption) *Server {
	return NewWithOptions(log, Options{DialOpts: dialOpts})
}

// NewWithOptions returns an unstarted coordinator with explicit tuning.
func NewWithOptions(log *slog.Logger, opts Options) *Server {
	if log == nil {
		log = slog.Default()
	}
	if opts.EvictAfter == 0 {
		opts.EvictAfter = DefaultEvictAfter
	}
	if opts.AssignTTL == 0 {
		opts.AssignTTL = DefaultAssignTTL
	}
	if opts.EmptyPoolWait == 0 {
		opts.EmptyPoolWait = 30 * time.Second
	}
	chooser := Chooser(OverlapAwareChooser)
	if opts.Prefer != "" {
		inner, prefer := chooser, opts.Prefer
		chooser = func(free []*workerEntry, inputs []string, artifact map[string]map[int32]struct{}) *workerEntry {
			for _, w := range free {
				if w.grpcAddr == prefer {
					return w
				}
			}
			return inner(free, inputs, artifact)
		}
	}
	if opts.MemoryHistory == nil {
		opts.MemoryHistory = NewMemoryHistory()
	}
	return &Server{
		memory:        opts.MemoryHistory,
		emptyPoolWait: opts.EmptyPoolWait,
		log:           log,
		token:         opts.BuildToken,
		dialOpts:      append(slices.Clone(opts.DialOpts), grpcutil.BuildCredentials(opts.BuildToken)),
		evictAfter:    opts.EvictAfter,
		assignTTL:     opts.AssignTTL,
		freed:         make(chan struct{}),
		workers:       map[int32]*workerEntry{},
		byAddr:        map[string]*workerEntry{},
		nextID:        1,
		artifact:      map[string]map[int32]struct{}{},
		rosters:       make(map[string]peer.Roster),
		participantOf: map[int32]string{},
		byParticipant: map[string]*pb.MetricsTotals{},
		startedAt:     time.Now(),
		chooser:       chooser,
		affinity:      affinityMetrics{chooserName: "overlap"},
	}
}

// signalFreedLocked wakes every Assign waiter. The caller must hold s.mu. A
// waiter reads s.freed under s.mu in the same critical section in which it
// finds no free worker, so it cannot miss a wakeup.
func (s *Server) signalFreedLocked() {
	old := s.freed
	s.freed = make(chan struct{})
	close(old)
}

// Register adds the CoordinatorService of s to grpcServer. ServeListener and
// in-process tests use it.
func (s *Server) Register(grpcServer *grpc.Server) {
	pb.RegisterCoordinatorServiceServer(grpcServer, s)
}

// ServeListener accepts a bound listener, including an OS-assigned local port.
// It owns the listener and runs the expiry loop until ctx is cancelled.
// Returns ctx.Err() on graceful shutdown, or the server error otherwise.
func (s *Server) ServeListener(ctx context.Context, lis net.Listener) error {
	grpcServer := grpc.NewServer(grpcutil.ServerOptions(s.token)...)
	defer grpcutil.StopServer(grpcServer, 3*time.Second)
	s.Register(grpcServer)
	errCh := make(chan error, 1)
	go func() { errCh <- grpcServer.Serve(lis) }()
	go s.sweepLoop(ctx)
	s.log.Info("coordinator listening", "addr", lis.Addr().String())
	select {
	case <-ctx.Done():
		s.logShutdownSummary()
		return ctx.Err()
	case err := <-errCh:
		return err
	}
}

// sweepLoop runs Sweep every sweepInterval until ctx is cancelled.
func (s *Server) sweepLoop(ctx context.Context) {
	t := time.NewTicker(sweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			s.Sweep(now)
		}
	}
}

// Sweep enforces the two liveness windows:
//
//   - It drops a worker whose last heartbeat or Announce is older than
//     evictAfter, with its state and its artifact-map entries. Its outstanding
//     assignments end with it. A stub in a job on such a worker fails its next
//     RPC and retries elsewhere.
//   - It reclaims an assignment whose last renewal is older than assignTTL. A
//     stub that was killed during a job sends no Release, so without the sweep
//     its slot would stay occupied for the coordinator's lifetime.
//
// sweepLoop calls it. It is exported so that tests, and programs that embed
// the coordinator, can run a pass at a chosen instant.
func (s *Server) Sweep(now time.Time) {
	// The records are logged after the lock: a slow log must not hold up
	// heartbeats and assignments.
	var records []func()
	defer func() {
		for _, record := range records {
			record()
		}
	}()
	s.mu.Lock()
	defer s.mu.Unlock()
	freed := false
	if s.evictAfter > 0 {
		for id, w := range s.workers {
			if now.Sub(w.lastSeen) > s.evictAfter {
				delete(s.workers, id)
				delete(s.byAddr, w.grpcAddr)
				s.dropWorkerArtifactsLocked(id)
				freed = true // Wake assignments whose last eligible worker disappeared.
				id, addr, silent, inUse := id, w.grpcAddr, now.Sub(w.lastSeen).Seconds(), w.inUse()
				records = append(records, func() {
					s.log.Warn("evicted worker: missed heartbeats", "worker_id", id, "grpc", addr, "silent_s", silent, "in_use", inUse)
				})
			}
		}
	}
	if s.assignTTL > 0 {
		for _, w := range s.workers {
			n := 0
			w.assigned = slices.DeleteFunc(w.assigned, func(a assignment) bool {
				expired := now.Sub(a.at) > s.assignTTL
				if expired {
					n++
				}
				return expired
			})
			if n > 0 {
				freed = true
				id := w.id
				records = append(records, func() {
					s.log.Warn("reclaimed leaked slots: no Release within TTL", "worker_id", id, "slots", n)
				})
			}
		}
	}
	if freed {
		s.signalFreedLocked()
	}
}

// dropWorkerArtifactsLocked removes every artifact-map edge pointing at
// worker id. Caller must hold s.mu.
func (s *Server) dropWorkerArtifactsLocked(id int32) {
	for p, set := range s.artifact {
		if _, ok := set[id]; ok {
			delete(set, id)
			if len(set) == 0 {
				delete(s.artifact, p)
			}
		}
	}
}

// logShutdownSummary logs one INFO line with the totals of this coordinator's
// lifetime.
func (s *Server) logShutdownSummary() {
	s.mu.Lock()
	workers := len(s.workers)
	reports := len(s.reports)
	artifacts := len(s.artifact)
	s.mu.Unlock()
	s.log.Info("shutting down",
		"workers", workers,
		"jobs_reported", reports,
		"artifact_paths", artifacts,
		"uptime_s", time.Since(s.startedAt).Seconds())
}

// CoordinatorService implementation.

// RegisterWorker is idempotent for an address, build and process instance.
// The first call from an address creates the worker. Workers send heartbeats
// as repeated calls, which refresh the liveness, update the blob address, the
// capacity and the memory limit in place, and return the same ID. After a
// restart of a worker or of the coordinator, the next heartbeat registers the
// worker again.
func (s *Server) RegisterWorker(_ context.Context, req *pb.RegisterReq) (*pb.RegisterResp, error) {
	if err := attemptid.Validate(req.AttemptId); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if req.AttemptId != "" && req.InstanceId == "" {
		return nil, status.Error(codes.InvalidArgument, "build workers require an instance ID")
	}
	if req.ParticipantId != "" {
		if err := attemptid.Validate(req.ParticipantId); err != nil {
			return nil, status.Error(codes.InvalidArgument, "participant_id: "+err.Error())
		}
	}
	grpcAddr := strings.TrimSpace(req.GrpcAddress)
	blobAddr := strings.TrimRight(strings.TrimSpace(req.BlobAddress), "/")
	if grpcAddr == "" {
		return nil, status.Error(codes.InvalidArgument, "grpc_address is required")
	}
	if blobAddr == "" {
		return nil, status.Error(codes.InvalidArgument, "blob_address is required")
	}
	slots := max(req.Slots, 1) // default to 1 slot if not specified
	memLimit := max(req.MemoryLimitBytes, 0)
	if memLimit > maxPlausibleBytes {
		memLimit = 0
	}
	now := time.Now()

	s.mu.Lock()
	if w := s.byAddr[grpcAddr]; w != nil && (w.attemptID != req.AttemptId || w.instanceID != req.InstanceId || w.participant != req.ParticipantId) {
		// A new process cannot inherit reservations or artifact locations.
		delete(s.workers, w.id)
		delete(s.byAddr, grpcAddr)
		s.dropWorkerArtifactsLocked(w.id)
	}
	if w, ok := s.byAddr[grpcAddr]; ok {
		grew := slots > w.capacity || memLimit != w.memLimit
		w.blobAddr = blobAddr
		w.capacity = slots
		w.memLimit = memLimit
		w.lastSeen = now
		if grew {
			s.signalFreedLocked()
		}
		id := w.id
		s.mu.Unlock()
		s.log.Debug("worker heartbeat", "worker_id", id, "grpc", grpcAddr)
		return &pb.RegisterResp{WorkerId: id, AttemptId: req.AttemptId}, nil
	}
	id := s.nextID
	s.nextID++
	w := &workerEntry{
		attemptID: req.AttemptId, instanceID: req.InstanceId,
		participant: req.ParticipantId,
		id:          id,
		grpcAddr:    grpcAddr,
		blobAddr:    blobAddr,
		capacity:    slots,
		memLimit:    memLimit,
		lastSeen:    now,
	}
	s.workers[id] = w
	s.byAddr[grpcAddr] = w
	s.participantOf[id] = req.ParticipantId
	s.signalFreedLocked()
	s.mu.Unlock()
	s.log.Info("registered worker", "worker_id", id, "grpc", grpcAddr, "blob", blobAddr, "slots", slots, "memory_limit_bytes", memLimit)
	return &pb.RegisterResp{WorkerId: id, AttemptId: req.AttemptId}, nil
}

func (s *Server) Assign(ctx context.Context, req *pb.AssignReq) (*pb.AssignResp, error) {
	var emptySince time.Time
	if err := attemptid.Validate(req.AttemptId); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	inputs := make([]string, len(req.InputPaths))
	for i, p := range req.InputPaths {
		inputs[i] = artifactKey(req.AttemptId, p)
	}
	excluded := make(map[string]bool, len(req.ExcludedGrpcAddresses))
	for _, address := range req.ExcludedGrpcAddresses {
		excluded[address] = true
	}
	// A job that waits for memory claims it on one worker (memory.go). The
	// claim ends with the call, whatever its end.
	own := &memoryClaim{}
	var claimed *workerEntry
	defer func() {
		if claimed != nil {
			s.mu.Lock()
			if claimed.claim == own {
				claimed.claim = nil
				s.signalFreedLocked()
			}
			s.mu.Unlock()
		}
	}()
	for {
		s.mu.Lock()
		if err := ctx.Err(); err != nil {
			s.mu.Unlock()
			return nil, status.FromContextError(err).Err()
		}
		eligible := make(map[int32]*workerEntry, len(s.workers))
		matching := 0
		for id, worker := range s.workers {
			if worker.attemptID == req.AttemptId {
				matching++
			}
			if !excluded[worker.grpcAddr] && worker.attemptID == req.AttemptId {
				eligible[id] = worker
			}
		}
		if len(excluded) > 0 && len(eligible) == 0 {
			// Every worker of the build failed this job once. A
			// failure can be passing (a stalled launcher, a lost
			// connection), so the job tries them again; the stub
			// bounds its tries.
			for id, worker := range s.workers {
				if worker.attemptID == req.AttemptId {
					eligible[id] = worker
				}
			}
		}
		if len(excluded) > 0 && len(eligible) == 0 {
			s.mu.Unlock()
			return nil, status.Error(codes.Unavailable, "no workers remain for this job")
		}
		if matching == 0 && s.emptyPoolWait > 0 {
			if emptySince.IsZero() {
				emptySince = time.Now()
			}
			remaining := s.emptyPoolWait - time.Since(emptySince)
			if remaining <= 0 {
				s.mu.Unlock()
				return nil, status.Error(codes.Unavailable, "build worker pool remained empty")
			}
			wait := s.freed
			s.mu.Unlock()
			timer := time.NewTimer(remaining)
			s.waiting.Add(1)
			select {
			case <-ctx.Done():
				s.waiting.Add(-1)
				timer.Stop()
				return nil, status.FromContextError(ctx.Err()).Err()
			case <-wait:
				timer.Stop()
			case <-timer.C:
			}
			s.waiting.Add(-1)
			continue
		}
		emptySince = time.Time{}
		// Memory first, then the usual preference among the workers that
		// have room. Without an estimate every free worker has room.
		est, failedLimit := s.memory.estimate(req.JobId)
		targets := make([]*workerEntry, 0, len(eligible))
		for _, w := range eligible {
			targets = append(targets, w)
		}
		targets = memoryTargets(targets, est, failedLimit)
		free := make([]*workerEntry, 0, len(targets))
		for _, w := range targets {
			if w.fits(w.need(est), own) {
				free = append(free, w)
			}
		}
		if failedLimit > 0 {
			// Killed alone before: prefer the most memory that has room.
			free = largest(free)
		}
		if len(free) == 0 {
			// Claim memory on the best target, so that later jobs leave
			// this one room there. Keep a claim on a worker that remains a
			// target.
			if claimed != nil && (claimed.claim != own || !slices.Contains(targets, claimed)) {
				if claimed.claim == own {
					claimed.claim = nil
					s.signalFreedLocked()
				}
				claimed = nil
			}
			if claimed == nil {
				if w := claimTarget(targets, own); w != nil {
					own.need = w.need(est)
					w.claim, claimed = own, w
				}
			}
		}
		var pick *workerEntry
		if len(free) > 0 {
			t0 := time.Now()
			pick = s.chooser(free, inputs, s.artifact)
			ns := time.Since(t0).Nanoseconds()
			s.affinity.calls++
			s.affinity.totalNs += ns
			if len(req.InputPaths) > 0 {
				s.affinity.hintedCalls++
			}
			for {
				cur := s.affinity.maxNs.Load()
				if ns <= cur || s.affinity.maxNs.CompareAndSwap(cur, ns) {
					break
				}
			}
		}
		if pick != nil {
			if len(pick.unreleased) >= maxUnreleasedAssignments {
				s.mu.Unlock()
				return nil, status.Error(codes.ResourceExhausted, "worker has too many unreleased assignments")
			}
			if pick.unreleased == nil {
				pick.unreleased = make(map[string]struct{})
			}
			id := rand.Text()
			pick.unreleased[id] = struct{}{}
			pick.assigned = append(pick.assigned, assignment{id: id, at: time.Now(), memory: pick.need(est)})
			if claimed != nil && claimed.claim == own {
				// The claim's room is now this job's reservation.
				claimed.claim = nil
				if claimed != pick {
					s.signalFreedLocked()
				}
			}
			claimed = nil
			resp := &pb.AssignResp{
				LeaseTtlNs:          max(int64(s.assignTTL), 0),
				AttemptId:           pick.attemptID,
				AssignmentId:        id,
				WorkerId:            pick.id,
				GrpcAddress:         pick.grpcAddr,
				BlobAddress:         pick.blobAddr,
				MemoryEstimateBytes: est,
			}
			s.mu.Unlock()
			return resp, nil
		}
		wait := s.freed
		s.mu.Unlock()
		s.waiting.Add(1)
		select {
		case <-ctx.Done():
			s.waiting.Add(-1)
			return nil, ctx.Err()
		case <-wait:
		}
		s.waiting.Add(-1)
	}
}

// Waiting is the number of Assign calls that wait for a worker slot: the
// jobs that the build's workers cannot take now.
func (s *Server) Waiting() int { return int(s.waiting.Load()) }

func (s *Server) Release(_ context.Context, req *pb.ReleaseReq) (*pb.ReleaseResp, error) {
	if req.AssignmentId == "" {
		return nil, status.Error(codes.InvalidArgument, "release requires an assignment ID")
	}
	s.mu.Lock()
	w, ok := s.workers[req.WorkerId]
	if !ok {
		s.mu.Unlock()
		return &pb.ReleaseResp{Ok: true}, nil
	}
	if w.attemptID != req.AttemptId {
		s.mu.Unlock()
		return nil, status.Error(codes.FailedPrecondition, "worker belongs to another build")
	}
	id := req.AssignmentId
	if index := slices.IndexFunc(w.assigned, func(a assignment) bool { return a.id == id }); index >= 0 {
		w.assigned = slices.Delete(w.assigned, index, index+1)
		s.signalFreedLocked()
	}
	// Expiry reclaims capacity, not completion identity. A late release must
	// count once without touching a newer reservation on the same worker.
	if _, pending := w.unreleased[id]; pending {
		delete(w.unreleased, id)
		w.jobsDone++
	}
	s.mu.Unlock()
	return &pb.ReleaseResp{Ok: true}, nil
}

// Renew extends a live reservation. It refuses an expired or released
// assignment and does not change another reservation.
func (s *Server) Renew(_ context.Context, req *pb.ReleaseReq) (*pb.ReleaseResp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.workers[req.WorkerId]
	if w == nil || w.attemptID != req.AttemptId || req.AssignmentId == "" {
		return nil, status.Error(codes.FailedPrecondition, "assignment is not owned by this build")
	}
	index := slices.IndexFunc(w.assigned, func(a assignment) bool { return a.id == req.AssignmentId })
	if index < 0 || (s.assignTTL > 0 && time.Since(w.assigned[index].at) > s.assignTTL) {
		return nil, status.Error(codes.FailedPrecondition, "assignment has expired or ended")
	}
	w.assigned[index].at = time.Now()
	return &pb.ReleaseResp{Ok: true}, nil
}

func (s *Server) Announce(_ context.Context, req *pb.AnnounceReq) (*pb.AnnounceResp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, ok := s.workers[req.WorkerId]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "unknown worker %d", req.WorkerId)
	}
	if w.attemptID != req.AttemptId {
		return nil, status.Error(codes.FailedPrecondition, "worker belongs to another build")
	}
	// An Announce shows that the worker is alive: refreshing lastSeen here
	// keeps a busy worker from eviction when a heartbeat is late.
	w.lastSeen = time.Now()
	added := int32(0)
	workerLocal := make(map[string]bool, len(req.WorkerLocalPaths))
	for _, p := range req.WorkerLocalPaths {
		workerLocal[p] = true
	}
	for _, p := range req.Paths {
		key := artifactKey(req.AttemptId, p)
		if workerLocal[p] {
			delete(s.artifact[key], req.WorkerId)
			if len(s.artifact[key]) == 0 {
				delete(s.artifact, key)
			}
			continue
		}
		p = key
		set, ok := s.artifact[p]
		if !ok {
			set = map[int32]struct{}{}
			s.artifact[p] = set
		}
		if _, exists := set[req.WorkerId]; !exists {
			set[req.WorkerId] = struct{}{}
			added++
		}
	}
	return &pb.AnnounceResp{Ok: true, Registered: added}, nil
}

// SetRoster records the network of a build participant before its worker
// starts. The participant name survives a worker process restart.
func (s *Server) SetRoster(participant string, roster peer.Roster) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rosters[participant] = roster
}

func (s *Server) Locate(_ context.Context, req *pb.LocateReq) (*pb.LocateResp, error) {
	out := map[string]*pb.PeerList{}
	responseBytes := 0
	s.mu.Lock()
	defer s.mu.Unlock()
	// Both the stub and the closure resolver exclude the worker that
	// will fetch the bytes. Filter before counting peers or response bytes.
	var receiver peer.Roster
	if req.ExcludeWorkerId != 0 {
		w := s.workers[req.ExcludeWorkerId]
		if w == nil || w.attemptID != req.AttemptId {
			return &pb.LocateResp{PeersByPath: out}, nil
		}
		receiver = s.rosters[w.participant]
	}
	for _, p := range req.Paths {
		ids, ok := s.artifact[artifactKey(req.AttemptId, p)]
		if !ok {
			continue
		}
		capacity := len(ids)
		if req.MaxPeers > 0 {
			capacity = min(capacity, int(req.MaxPeers))
		}
		list := make([]*pb.PeerLoc, 0, capacity)
		entryBytes := len(p) + 32
		for id := range ids {
			if we, ok := s.workers[id]; ok && we.attemptID == req.AttemptId && id != req.ExcludeWorkerId {
				if !receiver.Connected(s.rosters[we.participant]) {
					continue
				}
				peerBytes := len(we.blobAddr) + 32
				if req.MaxPeers > 0 && responseBytes+entryBytes+peerBytes > 4*missing.MaxBytes {
					break
				}
				entryBytes += peerBytes
				list = append(list, &pb.PeerLoc{WorkerId: we.id, Url: we.blobAddr})
				if req.MaxPeers > 0 && len(list) >= int(req.MaxPeers) {
					break
				}
			}
		}
		if len(list) > 0 {
			out[p] = &pb.PeerList{Peers: list}
			responseBytes += entryBytes
		}
	}
	return &pb.LocateResp{PeersByPath: out}, nil
}

func (s *Server) Report(_ context.Context, req *pb.JobReport) (*pb.ReportResp, error) {
	s.mu.Lock()
	// An unknown worker ID sums under "" with the workers that name no participant.
	participant := s.participantOf[req.WorkerId]
	totals := s.byParticipant[participant]
	if totals == nil && len(s.byParticipant) >= maxParticipants {
		participant = ""
		totals = s.byParticipant[participant]
	}
	if totals == nil {
		totals = &pb.MetricsTotals{}
		s.byParticipant[participant] = totals
	}
	addToTotals(totals, req)
	// Later assignments of the job, also in this build, use its measured
	// memory (memory.go). Only the build's end saves it, and only when the
	// build is trusted.
	s.memory.observe(req.JobId, req.Tries, time.Now())
	s.reports = append(s.reports, req)
	if len(s.reports) > maxReports {
		// Drop the oldest tenth in one copy. Trimming one entry per call
		// would make every Report after the cap an O(maxReports) memmove.
		drop := maxReports / 10
		s.reports = append(s.reports[:0], s.reports[drop:]...)
	}
	s.mu.Unlock()
	return &pb.ReportResp{Ok: true}, nil
}

func (s *Server) Status(_ context.Context, _ *pb.StatusReq) (*pb.StatusResp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*pb.WorkerStatus, 0, len(s.workers))
	for _, w := range s.workers {
		out = append(out, &pb.WorkerStatus{
			AttemptId:           w.attemptID,
			Id:                  w.id,
			GrpcAddr:            w.grpcAddr,
			BlobAddr:            w.blobAddr,
			Capacity:            w.capacity,
			InUse:               w.inUse(),
			JobsDone:            w.jobsDone,
			ParticipantId:       w.participant,
			MemoryLimitBytes:    w.memLimit,
			MemoryReservedBytes: w.reserved(),
		})
	}
	return &pb.StatusResp{
		Workers:      out,
		JobsReported: int32(len(s.reports)),
		UptimeS:      time.Since(s.startedAt).Seconds(),
	}, nil
}

func (s *Server) Metrics(ctx context.Context, _ *pb.MetricsReq) (*pb.MetricsResp, error) {
	s.mu.Lock()
	reports := append([]*pb.JobReport{}, s.reports...)
	addrs := make(map[int32]string, len(s.workers))
	for id, w := range s.workers {
		addrs[id] = w.grpcAddr
	}
	uptime := time.Since(s.startedAt).Seconds()
	affinity := &pb.AffinityStats{
		ChooserName: s.affinity.chooserName,
		Calls:       s.affinity.calls,
		TotalNs:     s.affinity.totalNs,
		MaxNs:       s.affinity.maxNs.Load(),
		HintedCalls: s.affinity.hintedCalls,
	}
	s.mu.Unlock()

	totals, byWorker := aggregateReports(reports)
	wms := pullWorkerMetrics(ctx, s.dialOpts, addrs)
	return &pb.MetricsResp{
		Totals:        totals,
		ByWorker:      byWorker,
		WorkerMetrics: wms,
		UptimeS:       uptime,
		Affinity:      affinity,
	}, nil
}

// ParticipantTotals returns a copy of the job report sums by participant.
// The key "" holds the reports of workers that named no participant.
func (s *Server) ParticipantTotals() map[string]*pb.MetricsTotals {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]*pb.MetricsTotals, len(s.byParticipant))
	for participant, totals := range s.byParticipant {
		out[participant] = proto.Clone(totals).(*pb.MetricsTotals)
	}
	return out
}

// Shared helpers.

func aggregateReports(reports []*pb.JobReport) (*pb.MetricsTotals, map[string]*pb.MetricsTotals) {
	totals := &pb.MetricsTotals{}
	byWorker := map[string]*pb.MetricsTotals{}
	for _, r := range reports {
		addToTotals(totals, r)
		key := strconv.Itoa(int(r.WorkerId))
		m := byWorker[key]
		if m == nil {
			m = &pb.MetricsTotals{}
		}
		addToTotals(m, r)
		byWorker[key] = m
	}
	return totals, byWorker
}

func addToTotals(t *pb.MetricsTotals, r *pb.JobReport) {
	t.Jobs++
	t.BytesUploaded += r.BytesUploaded
	t.BytesPeerFetched += r.BytesPeerFetched
	t.BytesDownloaded += r.BytesDownloaded
	t.TAssignS += r.TAssignS
	t.TUploadS += r.TUploadS
	t.TPeerFetchS += r.TPeerFetchS
	t.TRunS += r.TRunS
	t.TDownloadS += r.TDownloadS
	t.TTotalS += r.TTotalS
	t.InputCount += r.InputCount
	t.MissingCount += r.MissingCount
	t.PeerFetchedCount += r.PeerFetchedCount
}

// artifactKey is the path alone for an unscoped pool (an empty attempt ID).
// Builds have disjoint namespaces.
func artifactKey(attemptID, path string) string {
	if attemptID == "" {
		return path
	}
	return attemptID + "\x00" + path
}
