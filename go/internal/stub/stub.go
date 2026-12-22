// Package stub implements the client that Lake runs for each `lean`
// invocation, as $LAKE_WRAPPED_EXEC.
//
// It uses two protocols:
//
//   - gRPC for control: Assign, Renew, Locate, Report and Release on the
//     coordinator; Precheck, PeerFetch, Run and AcceptOutputs on the worker.
//   - HTTP/2 cleartext with zstd for file transfer to and from the worker's
//     /artifact endpoint. Files stream from and to disk, so no file is held in
//     memory whole.
//
// One job runs in these steps:
//
//  1. Read the manifest, a JSON file that Lake wrote.
//  2. Assign on the coordinator. When the returned worker is the head worker, the
//     job runs on the head's own files, without a transfer.
//  3. PUT the job's closure node and setup files, then Precheck on the assigned
//     worker, which returns the missing inputs in pages.
//  4. Locate on the coordinator for the missing inputs that are not setup files.
//  5. PeerFetch: the worker pulls inputs from its peers. The stub sends each input
//     that no peer supplies from the head's disk with PUT /artifact.
//  6. Run: the worker runs the command and returns its stdout, its stderr and the
//     outputs that it produced.
//  7. GET /artifact for each output, and write it to the head's disk.
//  8. Report and Release.
//  9. Forward the diagnostics, accept the outputs of a successful job, and exit
//     with the command's status.
//
// An infrastructure failure in steps 2–7 ends the try. The stub then assigns
// the job again, up to maxTries, and fails with ExitExecutorError when no try
// is left. It does not retry a job whose Run answer from the head worker was
// lost: the command can still be running on the head's files.
//
// Lake deletes the manifest file after the stub exits; the stub MUST NOT
// delete it.
package stub

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc"

	"github.com/mathlib-initiative/cuenca/go/internal/attemptid"
	"github.com/mathlib-initiative/cuenca/go/internal/execution"
	"github.com/mathlib-initiative/cuenca/go/internal/grpcutil"
	"github.com/mathlib-initiative/cuenca/go/internal/h2cutil"
	"github.com/mathlib-initiative/cuenca/go/internal/inputcache"
	"github.com/mathlib-initiative/cuenca/go/internal/missing"
	"github.com/mathlib-initiative/cuenca/go/internal/setupjson"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

// Limits of the stub's requests.
const (
	// blobHTTPTimeout bounds one PUT or GET on a worker's /artifact endpoint.
	// It leaves time for a large file on a slow link. The context of the
	// caller can end the request earlier.
	blobHTTPTimeout = 10 * time.Minute
	// blobContinueTimeout bounds the wait for 100 Continue on a verified
	// upload. It exceeds blobHTTPTimeout, so the request ends first.
	blobContinueTimeout = blobHTTPTimeout + time.Minute
	// transferConcurrency bounds parallel PUT/GET transfers per job. The
	// h2c client multiplexes them as streams on one connection, so this
	// costs no extra sockets.
	transferConcurrency = 8
	// maxTries bounds distributed tries. Retries exclude worker
	// addresses that failed an earlier try for this job.
	maxTries = 3
	// retryBackoff is the wait between tries after an infrastructure failure.
	retryBackoff = 2 * time.Second
	// cleanupRPCTimeout bounds Release, Report and AcceptOutputs, so that a
	// lost coordinator or worker does not hang the stub. Release and Report
	// run on context.Background, so a cancelled job still sends them.
	cleanupRPCTimeout = 10 * time.Second
)

// Config holds the parameters that the stub reads from its environment.
type Config struct {
	AttemptID          string
	CoordinatorAddr    string // gRPC host:port, for example "127.0.0.1:18000"
	HeadWorkerAddr     string // the head worker; its jobs need no artifact transfers
	ProducedLog        string // all outputs written on the head (see produced.go)
	FaultLog           string // record of jobs that ended with an executor error (see produced.go)
	PackLog            string // optional best-effort hints of finished native packs (see packlog.go)
	DropSetup          bool   // delete a job's setup files on the head once it succeeded
	Workspace, LakeDir string
	Execution          *execution.Context
	// BuildToken is the build capability ($LAKE_DIST_TOKEN). The stub
	// sends it with every coordinator, worker and blob call, and never logs
	// it. Empty sends nothing (an unauthenticated test build).
	BuildToken string
}

// Clients optionally supplies RPC clients to a job. Tests use it to put
// in-process servers behind a job. The stub command passes nil and Run
// dials per call.
type Clients struct {
	// Coord is the coordinator gRPC client.
	Coord pb.CoordinatorServiceClient
	// GetWorker returns the worker client for the given gRPC address.
	GetWorker func(grpcAddr string) (pb.WorkerServiceClient, error)
	// HTTP is the http.Client used for blob PUT/GET. It must speak
	// HTTP/2 cleartext (see h2cutil.NewClient).
	HTTP *http.Client
}

// ExitExecutorError is the exit status of a job that an error of the executor
// ended (EX_OSERR in sysexits.h). A compiler can return the same status, so
// the build reads the fault log (RecordFault) and not the status.
const ExitExecutorError = 71

// TokenVariable is the environment variable that gives the stubs of a
// build its runtime capability (Config.BuildToken).
const TokenVariable = execution.StubTokenVariable

// ErrCoordinatorUnset is returned by FromEnv when $LAKE_DIST_COORDINATOR
// is missing.
var ErrCoordinatorUnset = errors.New("$LAKE_DIST_COORDINATOR is unset")

// FromEnv reads the stub's configuration from the environment.
// $LAKE_DIST_COORDINATOR is a host:port gRPC address; FromEnv removes a
// leading "http://" or "grpc://". $LAKE_DIST_SCHEMA, when set, must be
// ManifestSchema.
func FromEnv() (Config, error) {
	addr := strings.TrimSpace(os.Getenv("LAKE_DIST_COORDINATOR"))
	addr = strings.TrimPrefix(addr, "http://")
	addr = strings.TrimPrefix(addr, "grpc://")
	addr = strings.TrimRight(addr, "/")
	if addr == "" {
		return Config{}, ErrCoordinatorUnset
	}
	headWorker := strings.TrimSpace(os.Getenv("LAKE_DIST_HEAD_WORKER"))
	headWorker = strings.TrimPrefix(headWorker, "http://")
	headWorker = strings.TrimPrefix(headWorker, "grpc://")
	headWorker = strings.TrimRight(headWorker, "/")
	id := os.Getenv("LAKE_DIST_ATTEMPT")
	if err := attemptid.Validate(id); err != nil {
		return Config{}, err
	}
	if s := strings.TrimSpace(os.Getenv("LAKE_DIST_SCHEMA")); s != "" && s != fmt.Sprint(ManifestSchema) {
		return Config{}, fmt.Errorf("unsupported LAKE_DIST_SCHEMA %q (must be %d)", s, ManifestSchema)
	}
	return ResolveConfig(Config{

		ProducedLog:     os.Getenv("LAKE_DIST_PRODUCED_LOG"),
		FaultLog:        os.Getenv("LAKE_DIST_FAULT_LOG"),
		PackLog:         os.Getenv("LAKE_DIST_PACK_LOG"),
		DropSetup:       os.Getenv("LAKE_DIST_DROP_SETUP") == "1",
		CoordinatorAddr: addr,
		HeadWorkerAddr:  headWorker,
		AttemptID:       id,
		BuildToken:      os.Getenv(TokenVariable),
	})
}

// Run executes one stub invocation.
//
// `stdout` and `stderr` receive the output of lean unchanged, because Lake's
// parser reads them.
//
// `clients`, when non-nil, supplies the gRPC clients. When nil, Run dials its
// own.
//
// executorFault is true when the exit status is not the compiler's own: an
// error of the executor or a cancellation ended the job.
func Run(ctx context.Context, cfg Config, clients *Clients, log *slog.Logger,
	manifestPath string, stdout, stderr io.Writer) (code int, executorFault bool) {
	if log == nil {
		log = slog.Default()
	}
	code, compilerOutcome := runJob(ctx, cfg, clients, log, manifestPath, stdout, stderr)
	executorFault = code != 0 && !compilerOutcome
	if executorFault && ctx.Err() == nil {
		// Lake sees a failed job either way. The record lets the build
		// tell an executor error from a compiler's outcome.
		if err := RecordFault(cfg.FaultLog, manifestPath, code); err != nil {
			log.Error("record the executor fault", "error", err)
		}
	}
	return code, executorFault
}

// runJob returns the job's exit status and whether that status is the
// compiler's own. A status other than zero that is not the compiler's own is
// an error of the executor: the job did not run to its end, or its outputs did
// not reach the head.
func runJob(ctx context.Context, cfg Config, clients *Clients, log *slog.Logger,
	manifestPath string, stdout, stderr io.Writer) (int, bool) {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	cfg, err := ResolveConfig(cfg)
	if err != nil {
		log.Error("execution context", "error", err)
		return 2, false
	}
	m, node, err := loadManifest(manifestPath, cfg)
	if err != nil {
		log.Error("load manifest", "error", err)
		return 71, false // Infrastructure error.
	}
	m.AttemptId = cfg.AttemptID

	// Record the manifest and setup file sizes for the job report.
	manifestBytes := int64(0)
	if info, err := os.Stat(manifestPath); err == nil {
		manifestBytes = info.Size()
	}

	j := &job{
		ctx:           ctx,
		cfg:           cfg,
		clients:       clients,
		log:           log,
		m:             m,
		stdout:        stdout,
		stderr:        stderr,
		started:       time.Now(),
		manifestBytes: manifestBytes,
	}
	if node != nil {
		j.closureNode = m.Closure
		j.closureDigest = node.digest
		j.nodeHints = node.hints
		j.setupFiles = node.setupFiles
		for _, sf := range node.setupFiles {
			if info, err := os.Stat(sf); err == nil {
				j.setupBytes += info.Size()
			}
		}
	}
	return j.run()
}

// job holds the state of one stub invocation. run fills the fields step by
// step; later steps read what earlier steps set.
type job struct {
	inputDescriptors map[string]inputcache.Descriptor
	verifyExisting   map[string]bool
	inputCacheHits   int
	inputCacheBytes  int64
	tInputCache      float64
	// Verified uploads the worker answered without the body (see uploadTotals).
	uploads uploadTotals
	ctx     context.Context
	cfg     Config
	clients *Clients
	log     *slog.Logger
	m       *pb.Manifest
	stdout  io.Writer
	stderr  io.Writer

	// Resolved transports.
	coord      pb.CoordinatorServiceClient
	worker     pb.WorkerServiceClient
	blobClient *http.Client

	// Assignment.
	assign          *pb.AssignResp
	excludedWorkers []string

	// Materialization outcomes.
	headRoots        *pb.HeadRoots
	preMissing       []string
	bytesPeer        int64
	peerCount        int32
	bytesUp          int64
	bytesDown        int64
	runResp          *pb.RunResp
	headRunUncertain bool
	// tries collects the command tries of every RunResp over all of the
	// job's tries, also failed ones; tryOnWorker does not reset it.
	tries []*pb.ExecutionTry

	// Closure state. closureNode is the head-absolute path of the job's
	// closure node. closureDigest is the SHA-256 hex digest of the node
	// bytes. nodeHints lists the direct imports' node paths that Assign
	// carries. setupFiles lists the head-absolute paths of setup.json files
	// to upload. expandedInputs is the expanded closure size from the final
	// Precheck. closureRounds counts the Precheck calls. closureFetched
	// counts the nodes that peers supplied in those rounds.
	// closureFetchedBytes counts the bytes of those nodes.
	closureNode         string
	closureDigest       string
	nodeHints           []string
	setupFiles          []string
	expandedInputs      int32
	closureRounds       int32
	closureFetched      int32
	closureFetchedBytes int64
	missingPages        int
	missingPackedBytes  int
	missingPaths        int32

	// Observability.
	manifestBytes int64
	setupBytes    int64

	// Timings (seconds).
	started   time.Time
	tAssign   float64
	tPrecheck float64
	tLocate   float64
	tPeer     float64
	tUpload   float64
	tRun      float64
	tDownload float64

	// Closers of the connections that the job opened.
	closers []func()
}

// addCloser registers fn to run after the job completes.
func (j *job) addCloser(fn func()) { j.closers = append(j.closers, fn) }

// closeAll runs all registered closers in LIFO order.
func (j *job) closeAll() {
	for _, v := range slices.Backward(j.closers) {
		v()
	}
}

// Lake saves both streams in the module trace. Only the last try can
// contribute diagnostics, even if an earlier command ran to completion.
func (j *job) run() (int, bool) {
	defer j.closeAll()
	code, done := j.runTries()
	if j.runResp == nil {
		return code, done
	}
	if err := j.forwardOutput(); err != nil {
		j.log.Error("deliver compiler diagnostics", "error", err)
		removeHeadOutputs(j.m.Outputs)
		return ExitExecutorError, false
	}
	if done && code == 0 {
		j.dropSetup()
		j.cfg.recordPack(j.log, j.m, j.runResp.Outputs)
		// This is the only commit point, after output installation, journaling,
		// and diagnostic delivery have succeeded. A lost acknowledgement can
		// cost locality but cannot reopen the job or trigger a second producer.
		if ticket := j.runResp.OutputTicket; ticket != "" {
			ctx, cancel := context.WithTimeout(j.ctx, cleanupRPCTimeout)
			defer cancel()
			if _, err := j.worker.AcceptOutputs(ctx, &pb.AcceptOutputsReq{AttemptId: j.cfg.AttemptID, OutputTicket: ticket}); err != nil {
				j.log.Warn("worker did not confirm output acceptance", "job_id", j.m.JobId, "error", err)
			}
		}
	}
	return code, done
}

// runTries retries infrastructure failures up to maxTries. A compiler
// exit, including a nonzero exit, ends the job.
func (j *job) runTries() (int, bool) {
	if code, ok := j.dialCoord(); !ok {
		return code, false
	}
	// A retry can fail before execution. Keep the assignment and metrics of
	// the last worker that returned tries.
	var pending *pb.JobReport
	defer func() {
		if pending != nil {
			j.report(pending)
		}
	}()
	for try := 1; ; try++ {
		code, done := j.tryOnWorker()
		if done {
			pending = nil // tryOnWorker already reported the definitive outcome.
			return code, true
		}
		if len(j.runResp.GetTries()) > 0 {
			pending = j.jobReport()
		}
		if j.headRunUncertain || try == maxTries || j.ctx.Err() != nil {
			return code, done
		}
		if j.assign != nil {
			j.excludedWorkers = append(j.excludedWorkers, j.assign.GrpcAddress)
		}
		j.log.Warn("try failed; will retry on a fresh assignment",
			"job_id", j.m.JobId, "try", try, "max_tries", maxTries)
		select {
		case <-j.ctx.Done():
			return code, false
		case <-time.After(retryBackoff):
		}
	}
}

// tryOnWorker runs one full distributed try. The bool result is true when the
// outcome is definitive: the command ran, and its exit code, zero or not, is
// the job's result. False means an infrastructure failure that the caller may
// retry.
func (j *job) tryOnWorker() (int, bool) {
	j.inputDescriptors, j.inputCacheHits, j.inputCacheBytes, j.tInputCache = nil, 0, 0, 0
	j.uploads = uploadTotals{}
	// Reset the per-try state, so that this try's report has no numbers of a
	// failed try.
	j.assign, j.worker, j.blobClient, j.runResp = nil, nil, nil, nil
	j.preMissing, j.bytesPeer, j.peerCount, j.bytesUp, j.bytesDown = nil, 0, 0, 0, 0
	j.tPrecheck, j.tLocate = 0, 0
	j.tPeer, j.tUpload, j.tRun, j.tDownload = 0, 0, 0, 0
	j.missingPages, j.missingPackedBytes, j.missingPaths = 0, 0, 0
	j.expandedInputs = 0
	j.closureRounds = 0
	j.closureFetched = 0
	j.closureFetchedBytes = 0

	if code, ok := j.doAssign(); !ok {
		return code, false
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), cleanupRPCTimeout)
		defer cancel()
		_, _ = j.coord.Release(ctx, &pb.ReleaseReq{WorkerId: j.assign.WorkerId, AssignmentId: j.assign.AssignmentId, AttemptId: j.cfg.AttemptID})
	}()
	// The try owns its renewal lifetime. Cancel and join the renewer
	// before release, then restore the parent context for any later retry.
	parent := j.ctx
	tryCtx, cancelTry := context.WithCancelCause(parent)
	j.ctx = tryCtx
	stopRenewal := renewAssignment(tryCtx, j.coord, j.assign, cancelTry)
	defer func() {
		cancelTry(nil)
		stopRenewal()
		j.ctx = parent
	}()
	if code, ok := j.dialWorker(); !ok {
		return code, false
	}
	if j.cfg.HeadWorkerAddr != "" && j.assign.GrpcAddress == j.cfg.HeadWorkerAddr {
		return j.runOnHeadWorker()
	}

	// Lake writes the trace after compilation and before a native pack job.
	// It is not a compiler output, so refresh it directly rather than treating
	// a trace restored from the pinned cache as the current pack input.
	if paths := nativePackTraces(j.m); len(paths) > 0 {
		t0 := time.Now()
		n, err := uploadFromHead(j.ctx, j.blobClient, j.assign.BlobAddress, j.headRoots, paths)
		j.bytesUp += n
		j.tUpload += time.Since(t0).Seconds()
		if err != nil {
			j.log.Error("refresh native pack trace", "error", err)
			return 71, false
		}
	}
	// Every manifest names a closure node (loadManifest), so the worker
	// answers with the missing list of the closure.
	if code, ok := j.handleMissingList(); !ok {
		return code, false
	}

	if code, ok := j.materializeInputs(); !ok {
		return code, false
	}
	if code, ok := j.execRemote(); !ok {
		return code, false
	}
	if code, ok := j.downloadOutputs(); !ok {
		removeHeadOutputs(j.runResp.Outputs)
		return code, false
	}
	if j.runResp.ExitCode == 0 {
		if err := j.cfg.recordOutputs(j.runResp.Outputs); err != nil {
			j.log.Error("record produced outputs", "error", err)
			removeHeadOutputs(j.runResp.Outputs)
			return 71, false
		}
	}
	j.report(j.jobReport())
	j.log.Info("job complete",
		"input_cache_hits", j.inputCacheHits, "input_cache_hit_bytes", j.inputCacheBytes, "t_input_cache_s", j.tInputCache,
		"upload_restored", j.uploads.restored, "upload_restored_bytes", j.uploads.restoredBytes,
		"upload_shared", j.uploads.shared, "upload_shared_bytes", j.uploads.sharedBytes,
		"job_id", j.m.JobId,
		"exit", j.runResp.ExitCode,
		"worker_id", j.assign.WorkerId,
		"bytes_up", j.bytesUp,
		"bytes_peer", j.bytesPeer,
		"bytes_down", j.bytesDown,
		"t_assign_s", j.tAssign,
		"t_precheck_s", j.tPrecheck,
		"t_locate_s", j.tLocate,
		"t_upload_s", j.tUpload,
		"t_peer_s", j.tPeer,
		"t_run_s", j.tRun,
		"t_download_s", j.tDownload,
		"t_total_s", time.Since(j.started).Seconds(),
		"schema", ManifestSchema,
		"manifest_bytes", j.manifestBytes,
		"setup_bytes", j.setupBytes,
		"expanded_inputs", j.expandedInputs,
		"closure_rounds", j.closureRounds,
		"closure_fetched", j.closureFetched,
		"closure_fetched_bytes", j.closureFetchedBytes)
	return int(j.runResp.ExitCode), true
}

func (j *job) dialCoord() (int, bool) {
	coord, owned, err := resolveCoord(j.cfg, j.clients)
	if err != nil {
		j.log.Error("dial coordinator", "error", err)
		return 71, false
	}
	if owned != nil {
		j.addCloser(func() { _ = owned.Close() })
	}
	j.coord = coord
	return 0, true
}

func (j *job) doAssign() (int, bool) {
	t0 := time.Now()
	// The hints are the node paths of the job's direct imports, at most
	// assignHintLimit.
	resp, err := j.coord.Assign(j.ctx, &pb.AssignReq{
		InputPaths: j.nodeHints, ExcludedGrpcAddresses: j.excludedWorkers, AttemptId: j.cfg.AttemptID,
		// The coordinator places the job by its measured memory.
		JobId: j.m.JobId,
	})
	if err != nil {
		j.log.Error("assign", "error", err)
		return 71, false
	}
	j.tAssign = time.Since(t0).Seconds()
	j.assign = resp
	if resp.AttemptId != j.cfg.AttemptID {
		j.log.Error("coordinator returned a different or unsupported build")
		ctx, cancel := context.WithTimeout(context.Background(), cleanupRPCTimeout)
		defer cancel()
		_, _ = j.coord.Release(ctx, &pb.ReleaseReq{WorkerId: resp.WorkerId, AssignmentId: resp.AssignmentId, AttemptId: resp.AttemptId})
		return 71, false
	}
	j.log.Info("assigned", "job_id", j.m.JobId, "worker_id", resp.WorkerId,
		"grpc", resp.GrpcAddress, "t_assign_s", j.tAssign)
	return 0, true
}

func (j *job) dialWorker() (int, bool) {
	worker, owned, err := resolveWorker(j.assign.GrpcAddress, j.cfg.BuildToken, j.clients)
	if err != nil {
		j.log.Error("dial worker", "error", err)
		return 71, false
	}
	if owned != nil {
		j.addCloser(func() { _ = owned.Close() })
	}
	j.worker = worker
	j.blobClient = resolveHTTPClient(j.cfg.BuildToken, j.clients)
	if j.clients == nil || j.clients.HTTP == nil {
		j.addCloser(j.blobClient.CloseIdleConnections)
	}
	j.headRoots = manifestHeadRoots(j.m)
	return 0, true
}

func (j *job) materializeInputs() (int, bool) {
	if err := j.reuseInputs(); err != nil {
		if j.ctx.Err() != nil || errors.Is(err, errInputIdentity) {
			j.log.Error("resolve worker inputs", "error", err)
			return 71, false
		}
		// The cache is advisory. No hit is accepted from a failed lookup;
		// retain head identities and verify the ordinary transfer instead.
		j.log.Warn("input cache lookup unavailable; transferring verified inputs", "error", err)
	}
	t0 := time.Now()
	peerItems, headUploads, err := plan(j.ctx, j.coord, j.assign.WorkerId, j.preMissing, j.cfg.AttemptID)
	j.tLocate += time.Since(t0).Seconds()
	if err != nil {
		j.log.Error("plan", "error", err)
		return 71, false
	}
	for _, it := range peerItems {
		if d, ok := j.inputDescriptors[it.HeadPath]; ok {
			it.Sha256 = d.SHA256
			it.Size = d.Size
		}
	}
	t0 = time.Now()
	if len(peerItems) > 0 {
		pf, err := j.peerFetchBatched(peerItems)
		if err != nil {
			j.log.Warn("peer-fetch failed; falling back to head-upload", "error", err)
			for _, it := range peerItems {
				headUploads = append(headUploads, it.HeadPath)
			}
		} else {
			// Closure rounds may already have fetched nodes; add to them.
			j.bytesPeer += pf.Bytes
			j.peerCount += pf.Fetched
			for _, f := range pf.Failed {
				headUploads = append(headUploads, f.Path)
			}
		}
	}
	j.tPeer += time.Since(t0).Seconds()

	t0 = time.Now()
	uploads, err := uploadFromHeadVerified(j.ctx, j.blobClient, j.assign.BlobAddress, j.headRoots, headUploads, j.inputDescriptors)
	bytesUp := uploads.sent
	j.uploads.restored += uploads.restored
	j.uploads.restoredBytes += uploads.restoredBytes
	j.uploads.shared += uploads.shared
	j.uploads.sharedBytes += uploads.sharedBytes
	if err != nil {
		j.log.Error("upload", "error", err)
		// An infrastructure failure (ExitExecutorError). A lean compile
		// failure returns lean's own non-zero status.
		return 71, false
	}
	j.tUpload += time.Since(t0).Seconds()
	j.bytesUp += bytesUp
	j.log.Info("materialized inputs", "job_id", j.m.JobId,
		"peer_count", j.peerCount, "peer_bytes", j.bytesPeer,
		"upload_count", len(headUploads), "upload_bytes", bytesUp,
		"upload_restored", uploads.restored, "upload_restored_bytes", uploads.restoredBytes,
		"upload_shared", uploads.shared, "upload_shared_bytes", uploads.sharedBytes,
		"t_peer_s", j.tPeer, "t_upload_s", j.tUpload)
	return 0, true
}

func (j *job) execRemote() (int, bool) {
	t0 := time.Now()
	run, err := j.worker.Run(j.ctx, &pb.RunReq{Manifest: j.m, MemoryEstimateBytes: j.assign.GetMemoryEstimateBytes()})
	if err != nil {
		j.log.Error("run rpc", "error", err)
		return 71, false
	}
	j.tRun = time.Since(t0).Seconds()
	if run == nil || run.ExitCode < 0 || run.ExitCode > 255 || run.Signal < 0 || run.Signal > 127 ||
		(run.Signal != 0 && run.ExitCode != 128+run.Signal) ||
		((run.ExitCode != 0 || run.ExecutorError != "") && len(run.Outputs) != 0) {
		j.log.Error("invalid worker run result")
		return 71, false
	}
	if run.ExitCode == 0 && run.ExecutorError == "" && (!slices.Equal(run.Outputs, j.m.Outputs) || (len(run.Outputs) > 0 && run.OutputTicket == "")) {
		j.log.Error("incomplete worker output set or missing output ticket")
		return 71, false
	}
	j.runResp = run
	// Keep the tries also when this run is an executor failure.
	var memoryPeak int64
	for i, try := range run.Tries {
		// The worker can re-register while the command runs.
		if try != nil {
			try.WorkerId = j.assign.WorkerId
		}
		memoryPeak = max(memoryPeak, try.GetMemoryPeakBytes())
		j.log.Info("run try", "job_id", j.m.JobId, "worker_id", try.GetWorkerId(), "try", len(j.tries)+i+1,
			"exclusive", try.GetExclusive(), "exit", try.GetExitCode(), "signal", try.GetSignal(),
			"own_cgroup", try.GetOwnCgroup(), "memory_peak_bytes", try.GetMemoryPeakBytes(),
			"oom_kills", try.GetOomKills(), "oom_killed", try.GetOomKilled(),
			"memory_limit_bytes", try.GetMemoryLimitBytes(), "peak_rss_bytes", try.GetPeakRssBytes())
	}
	j.tries = append(j.tries, run.Tries...)
	j.log.Info("run done", "job_id", j.m.JobId, "exit", run.ExitCode,
		"signal", run.Signal, "core_dumped", run.CoreDumped, "peak_rss_bytes", run.PeakRssBytes,
		"tries", len(run.Tries), "memory_peak_bytes", memoryPeak,
		"t_run_s", j.tRun, "worker_compute_s", run.TComputeS)
	if run.ExecutorError != "" || run.StdoutTruncated || run.StderrTruncated {
		j.log.Error("worker executor failure", "job_id", j.m.JobId, "error", run.ExecutorError)
		return 71, false
	}
	return 0, true
}

func (j *job) downloadOutputs() (int, bool) {
	t0 := time.Now()
	n, err := downloadOutputs(j.ctx, j.blobClient, j.assign.BlobAddress, j.m.LakeHome, j.runResp.Outputs, j.cfg.AttemptID)
	j.tDownload = time.Since(t0).Seconds()
	j.bytesDown = n
	if err != nil {
		j.log.Error("download outputs", "error", err)
		return 71, false
	}
	return 0, true
}

func (j *job) forwardOutput() error {
	write := func(w io.Writer, data []byte) error {
		if len(data) == 0 {
			return nil
		}
		n, err := w.Write(data)
		if err == nil && n != len(data) {
			err = io.ErrShortWrite
		}
		return err
	}
	r := j.runResp
	var annotation string
	if r.ExecutorError != "" || r.StdoutTruncated || r.StderrTruncated {
		annotation = fmt.Sprintf("cuenca: job %s on worker %d: executor failure: %s (stdout truncated=%t, stderr truncated=%t)\n",
			j.m.JobId, j.assign.WorkerId, r.ExecutorError, r.StdoutTruncated, r.StderrTruncated)
	}
	if r.Signal != 0 {
		annotation += fmt.Sprintf("cuenca: job %s terminated by signal %d (exit %d, core dump reported=%t)\n",
			j.m.JobId, r.Signal, r.ExitCode, r.CoreDumped)
	}
	// A truncated JSON record would break Lake's parser. Write that partial
	// output to stderr with an annotation, not to the compiler's stdout.
	errs := []error{write(j.stderr, []byte(annotation))}
	if r.StdoutTruncated {
		errs = append(errs, write(j.stderr, []byte("cuenca: truncated compiler stdout follows:\n")),
			write(j.stderr, r.Stdout), write(j.stderr, []byte("\n")))
	} else {
		errs = append(errs, write(j.stdout, r.Stdout))
	}
	// Try stderr even when stdout delivery failed.
	errs = append(errs, write(j.stderr, r.Stderr))
	return errors.Join(errs...)
}

func (j *job) report(report *pb.JobReport) {
	// The request context can already be cancelled here. A bounded Background
	// context still sends the report, as for the deferred Release in
	// tryOnWorker.
	ctx, cancel := context.WithTimeout(context.Background(), cleanupRPCTimeout)
	defer cancel()
	report.TTotalS = time.Since(j.started).Seconds()
	_, _ = j.coord.Report(ctx, report)
}

func (j *job) jobReport() *pb.JobReport {
	return &pb.JobReport{
		JobId:               j.m.JobId,
		AttemptId:           j.cfg.AttemptID,
		WorkerId:            j.assign.GetWorkerId(),
		Tries:               j.tries,
		BytesUploaded:       j.bytesUp,
		BytesPeerFetched:    j.bytesPeer,
		BytesDownloaded:     j.bytesDown,
		TAssignS:            j.tAssign,
		TUploadS:            j.tUpload,
		TPeerFetchS:         j.tPeer,
		TRunS:               j.tRun,
		TDownloadS:          j.tDownload,
		InputCount:          int32(len(j.m.Inputs)),
		MissingCount:        int32(len(j.preMissing)) + j.missingPaths,
		PeerFetchedCount:    j.peerCount,
		Schema:              ManifestSchema,
		ManifestBytes:       j.manifestBytes,
		SetupBytes:          j.setupBytes,
		ExpandedInputs:      j.expandedInputs,
		ClosureRounds:       j.closureRounds,
		ClosureFetched:      j.closureFetched,
		ClosureFetchedBytes: j.closureFetchedBytes,
		TPrecheckS:          j.tPrecheck,
		TLocateS:            j.tLocate,
	}
}

// runOnHeadWorker runs the job on the head worker, which works on the head's
// own files, so the job needs no transfers. Run still enforces worker slots,
// cancellation and output validation.
func (j *job) runOnHeadWorker() (int, bool) {
	cleanup, err := j.headWorkerSetupCopy()
	if err != nil {
		j.log.Error("copy the setup recipe for the head worker", "error", err)
		return 71, false
	}
	defer cleanup()
	j.log.Info("head worker", "job_id", j.m.JobId, "worker_id", j.assign.WorkerId)
	if code, ok := j.execRemote(); !ok {
		// Losing the head RPC gives us no proof that the command stopped.
		// A retry could race its cleanup on the same filesystem.
		j.headRunUncertain = j.runResp == nil
		// The worker writes on the head's own files; a run whose answer
		// was lost may have left outputs there.
		removeHeadOutputs(j.m.Outputs)
		return code, false
	}
	if j.runResp.ExitCode == 0 {
		if err := j.cfg.recordOutputs(j.runResp.Outputs); err != nil {
			j.log.Error("record produced outputs", "error", err)
			removeHeadOutputs(j.runResp.Outputs)
			return 71, false
		}
	} else if err := j.cfg.recordOutputs(j.m.Outputs); err != nil {
		// A failed compile on the head's own files can leave partial
		// outputs. Include these paths in the head audit.
		j.log.Error("record the outputs of a failed job", "error", err)
		return 71, false
	}
	j.report(j.jobReport())
	return int(j.runResp.ExitCode), true
}

func dialGRPC(addr, token string) (*grpc.ClientConn, error) {
	return grpcutil.Dial(addr, grpcutil.BuildCredentials(token))
}

// resolveCoord returns the coordinator client. With `clients.Coord`, the
// returned *grpc.ClientConn is nil and the caller closes nothing. Otherwise
// resolveCoord dials and returns the connection for the caller to close.
func resolveCoord(cfg Config, clients *Clients) (pb.CoordinatorServiceClient, *grpc.ClientConn, error) {
	if clients != nil && clients.Coord != nil {
		return clients.Coord, nil, nil
	}
	conn, err := dialGRPC(cfg.CoordinatorAddr, cfg.BuildToken)
	if err != nil {
		return nil, nil, err
	}
	return pb.NewCoordinatorServiceClient(conn), conn, nil
}

// resolveWorker returns the worker client for the given gRPC address, from
// `clients.GetWorker` if supplied. Otherwise it dials and returns the
// connection for the caller to close.
func resolveWorker(addr, token string, clients *Clients) (pb.WorkerServiceClient, *grpc.ClientConn, error) {
	if clients != nil && clients.GetWorker != nil {
		c, err := clients.GetWorker(addr)
		return c, nil, err
	}
	conn, err := dialGRPC(addr, token)
	if err != nil {
		return nil, nil, err
	}
	return pb.NewWorkerServiceClient(conn), conn, nil
}

// resolveHTTPClient returns the HTTP client of `clients` if supplied, and
// otherwise a new one.
func resolveHTTPClient(token string, clients *Clients) *http.Client {
	if clients != nil && clients.HTTP != nil {
		return clients.HTTP
	}
	return newH2CClient(token)
}

// newH2CClient returns an HTTP/2 cleartext client for the blob endpoint. A
// verified upload sends Expect: 100-continue and waits for the worker to ask
// for the body. The wait exceeds the request timeout, so the client never
// sends a body the worker did not request. A non-empty token goes with every
// request.
func newH2CClient(token string) *http.Client {
	client := h2cutil.NewClient(blobHTTPTimeout)
	client.Transport.(*http.Transport).ExpectContinueTimeout = blobContinueTimeout
	return h2cutil.Authorize(client, token)
}

func manifestHeadRoots(m *pb.Manifest) *pb.HeadRoots {
	return &pb.HeadRoots{
		AttemptId:     m.AttemptId,
		Workspace:     m.Workspace,
		LakeHome:      m.LakeHome,
		Toolchain:     m.Toolchain,
		ToolchainRoot: m.ToolchainRoot,
	}
}

// plan splits the missing inputs into peer-fetch items and head-upload paths.
// Setup files always come from the head: each worker translates their content
// for its own paths, so a peer's copy is not valid elsewhere.
func plan(ctx context.Context, coord pb.CoordinatorServiceClient,
	selfID int32, paths []string, attemptID string) (peer []*pb.PeerFetchItem, head []string, err error) {

	if len(paths) == 0 {
		return nil, nil, nil
	}
	nonSetup := make([]string, 0, len(paths))
	for _, p := range paths {
		if setupjson.IsSetupJSON(p) {
			head = append(head, p)
		} else {
			nonSetup = append(nonSetup, p)
		}
	}
	if len(nonSetup) == 0 {
		return nil, head, nil
	}
	for start := 0; start < len(nonSetup); {
		end, err := missing.BatchEnd(nonSetup, start)
		if err != nil {
			return nil, nil, err
		}
		loc, err := coord.Locate(ctx, &pb.LocateReq{Paths: nonSetup[start:end], AttemptId: attemptID, MaxPeers: 4, ExcludeWorkerId: selfID})
		if err != nil {
			return nil, nil, fmt.Errorf("locate: %w", err)
		}
		for _, p := range nonSetup[start:end] {
			var chosen string
			if list, ok := loc.PeersByPath[p]; ok {
				for _, pl := range list.Peers {
					if pl.WorkerId != selfID && pl.Url != "" {
						chosen = strings.TrimRight(pl.Url, "/")
						break
					}
				}
			}
			if chosen != "" {
				peer = append(peer, &pb.PeerFetchItem{HeadPath: p, PeerBlobUrl: chosen})
			} else {
				head = append(head, p)
			}
		}
		start = end
	}
	return peer, head, nil
}
