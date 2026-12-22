// Package worker implements a build worker.
//
// A worker speaks two protocols on two ports:
//
//   - gRPC (control plane): Healthz, GetMetrics, Precheck, PeerFetch, Run,
//     AcceptOutputs.
//   - HTTP/2 cleartext (data plane): GET /artifact/<rel>, PUT /artifact/<rel>.
//     File transfers stream, so no file is held in memory whole. Both directions
//     support the zstd content encoding, which typically halves the wire size of
//     .olean files.
//
// The ports are separate because a gRPC server and a net/http server cannot
// easily share one listener.
package worker

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/execution"
	"github.com/mathlib-initiative/cuenca/go/internal/grpcutil"
	"github.com/mathlib-initiative/cuenca/go/internal/h2cutil"
	"github.com/mathlib-initiative/cuenca/go/internal/hostslots"
	"github.com/mathlib-initiative/cuenca/go/internal/inputcache"
	"github.com/mathlib-initiative/cuenca/go/internal/missing"
	"github.com/mathlib-initiative/cuenca/go/internal/pathmap"
	"github.com/mathlib-initiative/cuenca/go/internal/setupjson"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

// Limits and intervals of the worker.
const (
	// peerFetchHTTPTimeout bounds one peer pull, and thus the time that a
	// stuck peer can stall a job. It equals the stub's blobHTTPTimeout.
	peerFetchHTTPTimeout = 10 * time.Minute
	// heartbeatInterval is how often a registered worker sends RegisterWorker
	// again, so that the coordinator sees it as alive. It must be well below
	// the coordinator's EvictAfter window.
	heartbeatInterval = 10 * time.Second
	// registerRetryInterval is the shorter interval between tries while the
	// worker is not registered, for example before the coordinator starts.
	registerRetryInterval = time.Second
	// registerRPCTimeout bounds one RegisterWorker try.
	registerRPCTimeout = 5 * time.Second
	// shutdownGrace bounds how long Serve waits for in-flight requests before
	// it returns.
	shutdownGrace = 3 * time.Second
	// maxConcurrentStreams bounds the simultaneous HTTP/2 streams on the blob
	// listener. It leaves headroom over the parallel transfers of many jobs
	// (stub transferConcurrency × slots).
	maxConcurrentStreams = 256
	// maxReadFrameSize raises the maximum HTTP/2 frame from the 16 KiB
	// default, so that a multi-MiB .olean upload needs fewer frames and
	// syscalls.
	maxReadFrameSize = 1 << 20 // 1 MiB
	// maxRecvWindow sizes the flow-control windows for PUT bodies. It is the
	// standard library's maximum, just below 4 MiB. The 1 MiB default slows a
	// client that sends many .olean files over one connection.
	maxRecvWindow = 4<<20 - 1
	// blobReadHeaderTimeout limits clients that send their headers slowly
	// (slowloris).
	blobReadHeaderTimeout = 10 * time.Second
)

// BuildTokenVariable is the environment variable that gives a worker
// process its build capability (Config.BuildToken).
const BuildTokenVariable = execution.WorkerTokenVariable

// Config holds the startup parameters of a worker.
type Config struct {
	InputCacheDir          string
	InputCacheMaxBytes     int64
	InputCacheMaxEntries   int
	InputCacheMinFreeBytes int64
	Executor               execution.Profile
	// CacheOutboxDir preserves native pack outputs for a host-side uploader.
	// It is separate from build workspaces and contains no upload credentials.
	CacheOutboxDir string
	// DescriptionFile names the workspace description of a prepared workspace.
	// Every deployed worker has one. Without it, the configuration names the
	// roots directly (tests); explicit fields that conflict with the
	// description are rejected.
	DescriptionFile string
	// BaseEnv is captured at construction when nil. An empty slice supplies
	// no inherited variables.
	BaseEnv []string
	// AttemptID binds this process to one pre-synced source snapshot.
	AttemptID string
	// ParticipantID is the workspace participant ("head", "worker-N") from
	// the workspace description. The coordinator sums job reports by it.
	ParticipantID string
	// HeadWorker marks the head worker: it runs on the head's own workspace
	// beside the head's Lake process. Lake holds the claim on the roots,
	// so this worker does not take it.
	HeadWorker bool
	// HostSlotsDir and HostSlots bound the compilers that run at once on
	// this machine across every worker that names the same directory.
	HostSlotsDir string
	HostSlots    int
	// gRPC and blob server addresses on this host.
	GRPCAddr string // e.g. "0.0.0.0:18100"
	BlobAddr string // e.g. "0.0.0.0:18101"

	// Worker-side roots.
	Workspace     string
	LakeDir       string
	Toolchain     string
	ToolchainRoot string

	// When non-empty, the worker self-registers with the coordinator on
	// startup and announces outputs only after head acceptance.
	CoordinatorAddr string // gRPC address of the coordinator

	// URLs that other processes use to reach this worker: the service name in
	// a Docker bridge network, or 127.0.0.1:<port> on one machine.
	ExternalGRPCAddr string
	ExternalBlobURL  string // e.g. "http://worker1:18101"
	AdvertiseHost    string // host name for the actual bound listener ports

	// Slots is the concurrent-job capacity this worker advertises to the
	// coordinator on Register. <=0 uses runtime.NumCPU(), the process's logical
	// CPU count. Set Slots explicitly to match a container CPU quota.
	Slots int

	// PeerFetchConcurrency caps the parallelism of PeerFetch pulls.
	PeerFetchConcurrency int

	// HeartbeatInterval overrides the interval of the registration heartbeat.
	// <=0 means the default. Only tests change it.
	HeartbeatInterval time.Duration

	// BuildToken is the build capability. When it is set, every gRPC
	// call and every blob request except /healthz must carry it, and the
	// worker sends it to the coordinator and to peer workers. Empty checks
	// nothing (in-process tests only). It never reaches a compiler.
	BuildToken string
}

// Server holds all mutable worker state. Construct with New; serve with Serve.
type Server struct {
	inputCache         *inputcache.Store
	inputCacheHits     atomic.Int64
	inputCacheHitBytes atomic.Int64
	inputCacheStores   atomic.Int64
	instanceID         string
	ownership          *attemptOwnership
	useLock            *os.File
	// artifactRoot pins the GET boundary even if a build renames LakeDir.
	artifactRoot *os.Root
	pb.UnimplementedWorkerServiceServer

	cfg       Config
	execution *execution.Context
	log       *slog.Logger

	// httpClient pulls files from peers. All pulls share it, so connections
	// are pooled.
	httpClient *http.Client

	// The transfers in progress: transfers without a digest by destination
	// path, verified inputs by destination, digest and size (see inputs.go).
	pullsMu sync.Mutex
	pulls   map[transferKey]*pull
	// How many times a request waited for the transfer of another request.
	pullsShared atomic.Int64
	// Verified inputs by origin, and the wait limit for a shared transfer
	// (zero means inputShareWait).
	inputs         inputCounters
	inputShareWait time.Duration

	mu       sync.RWMutex
	workerID atomic.Int32

	// Long-lived coordinator client, which every Announce and Locate reuses.
	// maintainRegistration sets it before the first RegisterWorker, and
	// closeCoordConn clears it. Nil when CoordinatorAddr is unset (tests).
	coordConn *grpc.ClientConn
	coordCli  pb.CoordinatorServiceClient

	// Atomic counters; readable concurrently with writes.
	bytesUploadedIn    atomic.Int64
	bytesOutputsOut    atomic.Int64
	bytesArtifactsOut  atomic.Int64
	bytesPeerFetchedIn atomic.Int64
	jobsRun            atomic.Int64
	artifactsServed    atomic.Int64

	// Total execution time of all Run calls, guarded by tComputeMu.
	tComputeMu sync.Mutex
	tComputeS  float64

	startedAt time.Time
	// Enforce capacity even if the coordinator restarts or loses a Release.
	runSlots  chan struct{}
	memory    hostslots.Memory
	hostSlots hostslots.Worker

	// The closure caches and positive path caches, by head roots.
	closureCacheMgr *closureCache
	inventory       inventory

	// Atomic counters for closure metrics.
	closureCacheNodes atomic.Int64
	closureCacheBytes atomic.Int64
}

// New constructs a worker. It returns an error when the workspace or the Lake
// directory is empty. With an attempt ID it also claims these roots, except
// on the head worker.
func New(cfg Config, log *slog.Logger) (server *Server, err error) {
	var useLock *os.File
	var description buildcontext.Description
	if err := cfg.Executor.Validate(); err != nil {
		return nil, err
	}
	if cfg.Executor.Mode == "offline" && cfg.DescriptionFile == "" {
		return nil, fmt.Errorf("offline execution requires a trusted workspace description")
	}
	defer func() {
		if server == nil && useLock != nil {
			useLock.Close()
		}
	}()
	if cfg.DescriptionFile != "" {
		var c buildcontext.Description
		c, useLock, err = buildcontext.Acquire(cfg.DescriptionFile)
		if err != nil {
			return nil, fmt.Errorf("worker workspace description: %w", err)
		}
		description = c
		if cfg.BaseEnv == nil {
			cfg.BaseEnv = os.Environ()
		}
		envDescription := c
		if cfg.Executor.Mode == "offline" {
			envDescription.ToolchainRoot = execution.SandboxToolchainRoot
		}
		cfg.BaseEnv = envDescription.Environment(cfg.BaseEnv)
		for _, pair := range []struct {
			name  string
			field *string
			value string
		}{
			{"attempt-id", &cfg.AttemptID, c.AttemptID},
			{"workspace", &cfg.Workspace, c.Workspace},
			{"lake-dir", &cfg.LakeDir, c.LakeDir},
			{"toolchain", &cfg.Toolchain, filepath.Join(c.ToolchainRoot, "bin")},
			{"toolchain-root", &cfg.ToolchainRoot, c.ToolchainRoot},
		} {
			if *pair.field != "" && *pair.field != pair.value {
				return nil, fmt.Errorf("worker: the configured %s differs from the workspace description", pair.name)
			}
			*pair.field = pair.value
		}
		cfg.ParticipantID = c.ParticipantID
	}
	if log == nil {
		log = slog.Default()
	}
	if cfg.PeerFetchConcurrency <= 0 {
		cfg.PeerFetchConcurrency = 8
	}
	if cfg.Slots <= 0 {
		cfg.Slots = runtime.NumCPU()
	}
	if cfg.LakeDir == "" {
		return nil, fmt.Errorf("worker: the configuration names no Lake directory")
	}
	if cfg.Workspace == "" {
		return nil, fmt.Errorf("worker: the configuration names no workspace")
	}
	if err := prepareCacheOutbox(&cfg); err != nil {
		return nil, fmt.Errorf("worker cache outbox: %w", err)
	}
	// The capability authorizes this build's runtime calls only; the
	// compilers never inherit it (see also execution.WithoutSecrets).
	if cfg.BaseEnv == nil {
		cfg.BaseEnv = os.Environ()
	}
	cfg.BaseEnv = execution.WithoutSecrets(cfg.BaseEnv)
	s := &Server{
		useLock:         useLock,
		instanceID:      rand.Text(),
		cfg:             cfg,
		log:             log,
		httpClient:      h2cutil.Authorize(peerClient(5*time.Second), cfg.BuildToken),
		startedAt:       time.Now(),
		runSlots:        make(chan struct{}, cfg.Slots),
		memory:          hostslots.CurrentMemory(),
		hostSlots:       hostslots.Worker{Log: log},
		closureCacheMgr: newClosureCache(),
	}
	if cfg.HeadWorker {
		// The head's Lake owns the roots for the whole build.
		s.ownership = &attemptOwnership{}
	} else if err := s.claimAttempt(); err != nil {
		s.Close()
		return nil, err
	}
	// Roots given without a description can name a Lake directory that does
	// not exist yet. Make it before pinning the artifact boundary.
	if err = os.MkdirAll(s.cfg.LakeDir, 0755); err != nil {
		s.Close()
		return nil, fmt.Errorf("worker artifact directory: %w", err)
	}
	s.artifactRoot, err = os.OpenRoot(s.cfg.LakeDir)
	if err != nil {
		s.Close()
		return nil, fmt.Errorf("worker artifact root: %w", err)
	}
	inherited := s.ownership.Files()
	if useLock != nil {
		inherited = append(inherited, useLock)
	}
	execContext, err := execution.NewContext(s.cfg.Workspace, s.cfg.BaseEnv, inherited...)
	if err != nil {
		s.Close()
		return nil, err
	}
	if err := execContext.SetOffline(cfg.Executor, description.ToolchainRoot, description.BuildDirectories); err != nil {
		s.Close()
		return nil, err
	}
	// A delegated native unit gives each compiler try its own cgroup. Without
	// delegation (tests, containers, standalone builds) tries share the
	// worker's cgroup and report no memory.peak of their own.
	if parent := hostslots.JobCgroups(); parent != "" {
		if err := execContext.SetJobCgroups(parent); err != nil {
			log.Warn("job cgroups unavailable; tries share the worker cgroup", "parent", parent, "error", err)
		} else {
			log.Info("job cgroups", "parent", parent)
		}
	}
	s.execution = execContext
	if err := s.openInputCache(description); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// SetWorkerIDForTest sets the coordinator-side ID without the RegisterWorker
// RPC. Only tests of other packages call it, to connect workers in-process.
func (s *Server) SetWorkerIDForTest(id int32) { s.workerID.Store(id) }

// WorkerRoots returns the worker's four roots in pathmap shape.
func (s *Server) WorkerRoots() pathmap.WorkerRoots {
	roots := pathmap.WorkerRoots{
		Workspace:     s.cfg.Workspace,
		LakeDir:       s.cfg.LakeDir,
		Toolchain:     s.cfg.Toolchain,
		ToolchainRoot: s.cfg.ToolchainRoot,
	}
	if s.cfg.Executor.Mode == "offline" {
		roots.ToolchainRoot = execution.SandboxToolchainRoot
		roots.Toolchain = filepath.Join(roots.ToolchainRoot, "bin")
	}
	return roots
}

// hostPath resolves a sandbox toolchain input for trusted host-side reads.
// Command arguments and file content retain the sandbox path.
func (s *Server) hostPath(path string) string {
	if s.cfg.Executor.Mode == "offline" {
		if path == execution.SandboxToolchainRoot {
			return s.cfg.ToolchainRoot
		}
		if rest, ok := strings.CutPrefix(path, execution.SandboxToolchainRoot+"/"); ok {
			return filepath.Join(s.cfg.ToolchainRoot, rest)
		}
	}
	return path
}

// BlobMux returns the HTTP routes /artifact, /input-cache and /healthz, so
// that tests can serve them on their own listener. The server must accept
// HTTP/2 cleartext, as BlobServer does. With a build capability, every route
// but /healthz requires it.
func (s *Server) BlobMux() *http.ServeMux {
	build := http.NewServeMux()
	build.HandleFunc("/artifact/", s.handleArtifact)
	build.HandleFunc("/input-cache", s.handleInputCache)
	mux := http.NewServeMux()
	mux.Handle("/", h2cutil.RequireBearer(s.cfg.BuildToken, build))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok"))
	})
	return mux
}

// BlobServer returns the data-plane http.Server: the BlobMux routes over
// HTTP/2 cleartext and HTTP/1 (for example, curl on /healthz), with the frame
// and flow-control sizes above. Serve and the tests bind it to their
// listeners.
func (s *Server) BlobServer() *http.Server {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	return &http.Server{
		Handler:           s.BlobMux(),
		ReadHeaderTimeout: blobReadHeaderTimeout,
		Protocols:         protocols,
		HTTP2: &http.HTTP2Config{
			MaxConcurrentStreams:          maxConcurrentStreams,
			MaxReadFrameSize:              maxReadFrameSize,
			MaxReceiveBufferPerConnection: maxRecvWindow,
			MaxReceiveBufferPerStream:     maxRecvWindow,
		},
	}
}

// translatorFor returns a translator for the given head roots. A nil h, from
// an RPC without HeadRoots, gives a translator that changes nothing.
func (s *Server) translatorFor(h *pb.HeadRoots) *pathmap.PathTranslator {
	if h == nil {
		return pathmap.New("", "", "", "", s.WorkerRoots())
	}
	return pathmap.New(h.Workspace, h.LakeHome, h.Toolchain, h.ToolchainRoot, s.WorkerRoots())
}

// Serve binds both listeners (gRPC and blob HTTP/2 cleartext) and serves
// until ctx is cancelled. It returns ctx.Err() on a graceful shutdown.
//
// If CoordinatorAddr is set, the worker registers in the background, so
// registration does not block Serve.
//
// The name is Serve because Run is an RPC method of the worker's gRPC
// service.
func (s *Server) Serve(ctx context.Context) error {
	defer s.Close()
	grpcLis, err := net.Listen("tcp", s.cfg.GRPCAddr)
	if err != nil {
		return fmt.Errorf("listen grpc: %w", err)
	}
	blobLis, err := net.Listen("tcp", s.cfg.BlobAddr)
	if err != nil {
		grpcLis.Close()
		return fmt.Errorf("listen blob: %w", err)
	}

	grpcServer := grpc.NewServer(append(grpcutil.ServerOptions(s.cfg.BuildToken), grpc.WaitForHandlers(true))...)
	defer grpcutil.StopServer(grpcServer, shutdownGrace)
	pb.RegisterWorkerServiceServer(grpcServer, s)
	if s.cfg.AdvertiseHost != "" {
		s.cfg.ExternalGRPCAddr = net.JoinHostPort(s.cfg.AdvertiseHost, fmt.Sprint(grpcLis.Addr().(*net.TCPAddr).Port))
		s.cfg.ExternalBlobURL = "http://" + net.JoinHostPort(s.cfg.AdvertiseHost, fmt.Sprint(blobLis.Addr().(*net.TCPAddr).Port))
	}
	// A local supervisor can request OS-assigned ports without a bind/close race.
	if s.cfg.ExternalGRPCAddr == "" && grpcLis.Addr().(*net.TCPAddr).IP.IsLoopback() {
		s.cfg.ExternalGRPCAddr = grpcLis.Addr().String()
	}
	if s.cfg.ExternalBlobURL == "" && blobLis.Addr().(*net.TCPAddr).IP.IsLoopback() {
		s.cfg.ExternalBlobURL = "http://" + blobLis.Addr().String()
	}

	blobSrv := s.BlobServer()
	defer blobSrv.Close()

	if s.cfg.CoordinatorAddr != "" {
		go s.maintainRegistration(ctx)
	}
	defer s.closeCoordConn()

	errCh := make(chan error, 2)
	go func() { errCh <- grpcServer.Serve(grpcLis) }()
	go func() { errCh <- blobSrv.Serve(blobLis) }()

	s.log.Info("worker listening",
		"grpc", s.cfg.GRPCAddr, "blob", s.cfg.BlobAddr,
		"lake_dir", s.cfg.LakeDir)

	select {
	case <-ctx.Done():
		s.logShutdownSummary()
		shutCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancel()
		_ = blobSrv.Shutdown(shutCtx)
		return ctx.Err()
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

// logShutdownSummary logs one INFO line with this worker's cumulative
// counters.
func (s *Server) logShutdownSummary() {
	s.tComputeMu.Lock()
	tc := s.tComputeS
	s.tComputeMu.Unlock()
	s.log.Info("shutting down",
		"jobs_run", s.jobsRun.Load(),
		"input_cache_hits", s.inputCacheHits.Load(), "input_cache_hit_bytes", s.inputCacheHitBytes.Load(), "input_cache_stores", s.inputCacheStores.Load(),
		"inputs_received", s.inputs.received.Load(), "inputs_received_bytes", s.inputs.receivedBytes.Load(),
		"inputs_restored", s.inputs.restored.Load(), "inputs_restored_bytes", s.inputs.restoredBytes.Load(),
		"inputs_shared", s.inputs.shared.Load(), "inputs_shared_bytes", s.inputs.sharedBytes.Load(),
		"bytes_uploaded_in", s.bytesUploadedIn.Load(),
		"bytes_outputs_out", s.bytesOutputsOut.Load(),
		"bytes_artifacts_out", s.bytesArtifactsOut.Load(),
		"bytes_peer_fetched_in", s.bytesPeerFetchedIn.Load(),
		"artifacts_served", s.artifactsServed.Load(),
		"compute_s", tc,
		"uptime_s", time.Since(s.startedAt).Seconds())
}

// closeCoordConn closes the long-lived coordinator connection, if there is
// one. It is safe to call more than once.
func (s *Server) closeCoordConn() {
	s.mu.Lock()
	conn := s.coordConn
	s.coordConn = nil
	s.coordCli = nil
	s.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

// maintainRegistration keeps this worker registered with the coordinator
// until ctx ends. RegisterWorker is idempotent, so one call serves three
// purposes:
//
//   - the first registration, tried again every registerRetryInterval until it
//     succeeds;
//   - the periodic heartbeat, without which the coordinator evicts the worker;
//   - recovery after a coordinator restart or an eviction: the next heartbeat
//     registers the worker again, and the worker takes the ID that it returns.
func (s *Server) maintainRegistration(ctx context.Context) {
	if s.cfg.ExternalGRPCAddr == "" || s.cfg.ExternalBlobURL == "" {
		s.log.Error("CoordinatorAddr set but ExternalGRPCAddr or ExternalBlobURL missing")
		return
	}
	conn, err := grpcutil.Dial(s.cfg.CoordinatorAddr, grpcutil.BuildCredentials(s.cfg.BuildToken))
	if err != nil {
		// grpc.NewClient fails only on unusable target syntax; there is
		// nothing to retry.
		s.log.Error("coordinator address invalid", "addr", s.cfg.CoordinatorAddr, "error", err)
		return
	}
	cli := pb.NewCoordinatorServiceClient(conn)
	// Announce and Locate calls use this connection, and Serve closes it on
	// shutdown. gRPC reconnects it across coordinator restarts.
	s.mu.Lock()
	s.coordConn = conn
	s.coordCli = cli
	s.mu.Unlock()

	slots := int32(s.cfg.Slots)
	if slots <= 0 {
		slots = int32(runtime.NumCPU())
	}
	interval := s.cfg.HeartbeatInterval
	if interval <= 0 {
		interval = heartbeatInterval
	}

	registered := false
	failures := 0
	for {
		rctx, cancel := context.WithTimeout(ctx, registerRPCTimeout)
		r, err := cli.RegisterWorker(rctx, &pb.RegisterReq{
			AttemptId: s.cfg.AttemptID, InstanceId: s.instanceID,
			ParticipantId:    s.cfg.ParticipantID,
			GrpcAddress:      s.cfg.ExternalGRPCAddr,
			BlobAddress:      s.cfg.ExternalBlobURL,
			Slots:            slots,
			MemoryLimitBytes: s.memory.UsableBytes(), // the coordinator reserves job estimates against it
		})
		cancel()
		if err == nil && r.AttemptId != s.cfg.AttemptID {
			err = fmt.Errorf("coordinator does not support this build")
		}
		if err != nil {
			failures++
			registered = false
			// Log the first failure at WARN and the rest at DEBUG, so that an
			// outage gives one line and not one line per interval.
			if failures == 1 {
				s.log.Warn("coordinator registration failed; retrying", "error", err)
			} else {
				s.log.Debug("coordinator registration retry failed", "error", err, "tries", failures)
			}
		} else {
			failures = 0
			old := s.workerID.Swap(r.WorkerId)
			if !registered || old != r.WorkerId {
				s.log.Info("registered with coordinator",
					"worker_id", r.WorkerId,
					"grpc", s.cfg.ExternalGRPCAddr,
					"blob", s.cfg.ExternalBlobURL)
			}
			registered = true
		}
		wait := interval
		if !registered {
			wait = registerRetryInterval
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// announce sends a list of head-side paths to the coordinator after output
// acceptance or input materialization. A failure is logged and is not fatal.
// Concurrent calls are safe: gRPC multiplexes them over one connection.
func (s *Server) announce(ctx context.Context, headPaths []string) {
	id := s.workerID.Load()
	if id == 0 || len(headPaths) == 0 {
		return
	}
	cli, release := s.coordinatorClient()
	if cli == nil {
		return
	}
	defer release()
	for start := 0; start < len(headPaths); {
		end, err := missing.BatchEnd(headPaths, start)
		if err != nil {
			s.log.Warn("announce batch", "error", err)
			return
		}
		batch := headPaths[start:end]
		if _, err := cli.Announce(ctx, &pb.AnnounceReq{
			AttemptId: s.cfg.AttemptID,
			WorkerId:  id, Paths: batch,
			WorkerLocalPaths: setupjson.WorkerLocalPaths(batch),
		}); err != nil {
			s.log.Warn("announce failed", "error", err)
		}
		start = end
	}
}

// coordinatorClient returns the long-lived coordinator client and a release
// function. The client is nil when no coordinator is configured or the worker
// is not registered. When the worker has an ID but no long-lived client,
// coordinatorClient dials a new connection, which release closes: in tests
// that use SetWorkerIDForTest, and after closeCoordConn.
func (s *Server) coordinatorClient() (pb.CoordinatorServiceClient, func()) {
	if s.workerID.Load() == 0 {
		return nil, func() {}
	}
	s.mu.RLock()
	cli := s.coordCli
	s.mu.RUnlock()
	if cli != nil {
		return cli, func() {}
	}
	if s.cfg.CoordinatorAddr == "" {
		return nil, func() {}
	}
	conn, err := grpcutil.Dial(s.cfg.CoordinatorAddr, grpcutil.BuildCredentials(s.cfg.BuildToken))
	if err != nil {
		s.log.Warn("coordinator dial failed", "error", err)
		return nil, func() {}
	}
	return pb.NewCoordinatorServiceClient(conn), func() { conn.Close() }
}

// hasZstdEncoding reports whether the values of an Accept-Encoding or
// Content-Encoding header name zstd.
func hasZstdEncoding(values ...string) bool {
	for _, v := range values {
		for token := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "zstd") {
				return true
			}
		}
	}
	return false
}

// peerClient bounds the dial and the wait for response headers by wait, apart
// from the time to stream a large artifact.
func peerClient(wait time.Duration) *http.Client {
	c := h2cutil.NewClient(peerFetchHTTPTimeout)
	tr := c.Transport.(*http.Transport)
	tr.DialContext = (&net.Dialer{Timeout: wait}).DialContext
	tr.ResponseHeaderTimeout = wait
	return c
}
