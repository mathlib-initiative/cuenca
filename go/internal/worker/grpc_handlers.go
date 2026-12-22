package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mathlib-initiative/cuenca/go/internal/artifactio"
	"github.com/mathlib-initiative/cuenca/go/internal/attemptid"
	"github.com/mathlib-initiative/cuenca/go/internal/closure"
	"github.com/mathlib-initiative/cuenca/go/internal/execution"
	"github.com/mathlib-initiative/cuenca/go/internal/inputcache"
	"github.com/mathlib-initiative/cuenca/go/internal/missing"
	"github.com/mathlib-initiative/cuenca/go/internal/pathmap"
	"github.com/mathlib-initiative/cuenca/go/internal/setupjson"
	"github.com/mathlib-initiative/cuenca/go/internal/zstdpool"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

// Healthz is the liveness probe. Always replies "ok".
func (s *Server) Healthz(_ context.Context, _ *pb.HealthzReq) (*pb.HealthzResp, error) {
	return &pb.HealthzResp{Status: "ok"}, nil
}

// GetMetrics returns this worker's accumulated counters + timings.
func (s *Server) GetMetrics(_ context.Context, _ *pb.GetMetricsReq) (*pb.WorkerMetricsSnapshot, error) {
	s.tComputeMu.Lock()
	tc := s.tComputeS
	s.tComputeMu.Unlock()
	return &pb.WorkerMetricsSnapshot{
		BytesUploadedIn:    s.bytesUploadedIn.Load(),
		BytesOutputsOut:    s.bytesOutputsOut.Load(),
		BytesArtifactsOut:  s.bytesArtifactsOut.Load(),
		BytesPeerFetchedIn: s.bytesPeerFetchedIn.Load(),
		JobsRun:            int32(s.jobsRun.Load()),
		ArtifactsServed:    int32(s.artifactsServed.Load()),
		TComputeS:          tc,
		UptimeS:            time.Since(s.startedAt).Seconds(),
		ClosureCacheNodes:  s.closureCacheNodes.Load(),
		ClosureCacheBytes:  s.closureCacheBytes.Load(),
	}, nil
}

// Precheck reports which paths this worker lacks (or has with zero size) and
// which closure nodes it does not hold.
func (s *Server) Precheck(ctx context.Context, req *pb.PrecheckReq) (out *pb.PrecheckResp, err error) {
	defer func() {
		if out != nil && s.inputCache != nil {
			out.InputCacheVersion = 1
		}
	}()
	if err := s.checkAttempt(req.GetHeadRoots().GetAttemptId()); err != nil {
		return nil, err
	}
	if req.InventoryVersion != missing.VerifiedVersion || req.Closure == "" {
		return nil, status.Error(codes.InvalidArgument, "verified inventory and closure required")
	}
	return s.precheckSchema2(ctx, req)
}

// precheckSchema2 verifies the job node against its digest, expands the
// closure from the nodes on its own disk, and reports the missing paths of
// the expansion and of the job's own inputs plus the nodes it does not hold.
func (s *Server) precheckSchema2(ctx context.Context, req *pb.PrecheckReq) (*pb.PrecheckResp, error) {
	if !closure.ValidPath(req.Closure, req.GetHeadRoots().GetLakeHome()) {
		return nil, status.Error(codes.InvalidArgument, "closure node path outside lake_dir or contains traversal")
	}
	tr := s.translatorFor(req.HeadRoots)
	cache := s.closureCacheMgr.getOrCreateCache(req.HeadRoots, s)
	pathCache := s.pathCache(req.HeadRoots)

	// The stub uploads the job node before the first Precheck. A missing one
	// is reported as unknown, so that the stub uploads it.
	closureBytes, err := s.readArtifact(tr.TranslateString(req.Closure))
	if err != nil {
		return &pb.PrecheckResp{InventoryVersion: req.InventoryVersion, UnknownClosures: []string{req.Closure}}, nil
	}
	// The digest check runs before the node enters the cache, so a mismatch
	// leaves no cache entry.
	if digest := closure.Digest(closureBytes); digest != req.ClosureDigest {
		return nil, status.Error(codes.FailedPrecondition,
			fmt.Sprintf("closure digest mismatch: got %s want %s", digest, req.ClosureDigest))
	}

	if err := cache.ValidateDigest(req.Closure, req.ClosureDigest); err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}

	expand := cache.Expand
	expansion, err := expand(req.Closure)
	if err != nil {
		return nil, status.Error(codes.Internal, fmt.Sprintf("expand closure: %v", err))
	}

	// Resolve unknown ancestor nodes from peers here, level by level, so that
	// the stub sees only the nodes that no peer holds. Each level is one
	// Locate and the peer pulls of that level.
	levels := 0
	for !expansion.Complete() && levels < maxPeerResolveLevels {
		n := s.resolveNodesFromPeers(ctx, req.HeadRoots, tr, expansion.Unknown)
		if n == 0 {
			break
		}
		levels++
		if expansion, err = expand(req.Closure); err != nil {
			return nil, status.Error(codes.Internal, fmt.Sprintf("expand closure: %v", err))
		}
	}

	s.closureCacheNodes.Store(cache.Nodes())
	s.closureCacheBytes.Store(cache.Bytes())
	return s.missingPage(ctx, req, expansion, pathCache, tr)
}

// maxPeerResolveLevels bounds the ancestor levels one Precheck resolves from
// peers; the FLT import graph is at most 411 levels deep.
const maxPeerResolveLevels = 512

// resolveNodesFromPeers asks the coordinator which peers hold the unknown
// closure nodes and pulls each from one of them, in parallel, then announces
// the nodes it wrote. It returns the number of nodes written; nodes no peer
// holds stay unknown for the stub to upload from the head.
func (s *Server) resolveNodesFromPeers(ctx context.Context, headRoots *pb.HeadRoots, tr *pathmap.PathTranslator, unknown []string) int {
	cli, release := s.coordinatorClient()
	if cli == nil {
		return 0
	}
	defer release()
	end, batchErr := missing.BatchEnd(unknown, 0)
	if batchErr != nil {
		s.log.Warn("closure node batch", "error", batchErr)
		return 0
	}
	unknown = unknown[:end]
	loc, err := cli.Locate(ctx, &pb.LocateReq{Paths: unknown, AttemptId: s.cfg.AttemptID, MaxPeers: 4, ExcludeWorkerId: s.workerID.Load()})
	if err != nil {
		s.log.Warn("locate closure nodes", "error", err)
		return 0
	}
	self := s.workerID.Load()
	lakeDir := strings.TrimRight(headRoots.GetLakeHome(), "/")
	type pull struct {
		headPath, url string
	}
	var pulls []pull
	for _, p := range unknown {
		list := loc.PeersByPath[p]
		if list == nil || !closure.ValidPath(p, lakeDir) {
			continue
		}
		for _, pl := range list.Peers {
			if pl.WorkerId != self && pl.Url != "" {
				pulls = append(pulls, pull{p, strings.TrimRight(pl.Url, "/") + "/artifact/" + url.PathEscape(p[len(lakeDir)+1:])})
				break
			}
		}
	}
	if len(pulls) == 0 {
		return 0
	}
	var mu sync.Mutex
	var fetched []string
	var bytes int64
	jobs := make(chan pull, len(pulls))
	var wg sync.WaitGroup
	for range s.cfg.PeerFetchConcurrency {
		wg.Go(func() {
			for it := range jobs {
				n, err := s.pullOnce(ctx, it.url, tr.TranslateString(it.headPath))
				if err != nil {
					s.log.Warn("peer pull of closure node failed", "path", it.headPath, "error", err)
					continue
				}
				mu.Lock()
				fetched = append(fetched, it.headPath)
				bytes += n
				mu.Unlock()
			}
		})
	}
	for _, it := range pulls {
		jobs <- it
	}
	close(jobs)
	wg.Wait()
	if len(fetched) > 0 {
		s.bytesPeerFetchedIn.Add(bytes)
		s.announce(ctx, fetched)
	}
	return len(fetched)
}

// PeerFetch pulls a batch of files from peer workers in parallel via their
// HTTP/2 cleartext /artifact endpoints. Each pull negotiates zstd.
func (s *Server) PeerFetch(ctx context.Context, req *pb.PeerFetchReq) (*pb.PeerFetchResp, error) {
	if err := s.checkAttempt(req.GetHeadRoots().GetAttemptId()); err != nil {
		return nil, err
	}
	t0 := time.Now()
	tr := s.translatorFor(req.HeadRoots)

	jobs := make(chan *pb.PeerFetchItem, len(req.Items))
	type result struct {
		path string
		n    int64
		err  error
	}
	results := make(chan result, len(req.Items))

	var wg sync.WaitGroup
	for range s.cfg.PeerFetchConcurrency {
		wg.Go(func() {
			for it := range jobs {
				headLake := strings.TrimRight(req.GetHeadRoots().GetLakeHome(), "/")
				if !closure.ValidPath(it.HeadPath, headLake) {
					results <- result{it.HeadPath, 0, fmt.Errorf("not under lake_dir")}
					continue
				}
				rel := it.HeadPath[len(headLake)+1:]
				url := strings.TrimRight(it.PeerBlobUrl, "/") + "/artifact/" + url.PathEscape(rel)
				var descriptor *inputcache.Descriptor
				if it.Sha256 != "" {
					d := inputcache.Descriptor{Path: rel, SHA256: it.Sha256, Size: it.Size}
					if err := d.Validate(); err != nil {
						results <- result{it.HeadPath, 0, err}
						continue
					}
					descriptor = &d
				}
				dst := tr.TranslateString(it.HeadPath)
				if descriptor != nil {
					var err error
					dst, err = resolveUnderLakeDir(s.cfg.LakeDir, rel)
					if err != nil {
						results <- result{it.HeadPath, 0, err}
						continue
					}
				}
				n, err := s.pullOnceVerified(ctx, url, dst, descriptor)
				results <- result{it.HeadPath, n, err}
			}
		})
	}
	for _, it := range req.Items {
		jobs <- it
	}
	close(jobs)
	wg.Wait()
	close(results)

	var fetched int32
	var totalBytes int64
	failed := []*pb.PeerFetchFailure{}
	var fetchedNodes []string
	for r := range results {
		if r.err != nil {
			failed = append(failed, &pb.PeerFetchFailure{Path: r.path, Error: r.err.Error()})
			continue
		}
		fetched++
		totalBytes += r.n
		if closure.IsNodePath(r.path) {
			fetchedNodes = append(fetchedNodes, r.path)
		}
	}
	s.bytesPeerFetchedIn.Add(totalBytes)
	// Announce fetched ancestor nodes after writing them.
	if len(fetchedNodes) > 0 {
		s.announce(ctx, fetchedNodes)
	}
	s.log.Info("peer-fetch",
		"items", len(req.Items),
		"fetched", fetched,
		"failed", len(failed),
		"bytes", totalBytes,
		"t_s", time.Since(t0).Seconds())
	return &pb.PeerFetchResp{Fetched: fetched, Failed: failed, Bytes: totalBytes}, nil
}

// pull is one transfer in progress. The requests that need the same file at
// the same time share it (see shareTransfer).
type pull struct {
	done chan struct{}
	err  error
}

// pullOnce pulls a file from a peer once for all the jobs that miss it at the
// same time. The first caller transfers the file and the others wait for that
// transfer: the jobs that start together on a worker with no files all miss
// the same import closure. A caller whose shared transfer failed pulls again,
// because the first caller's job can have ended. A caller that waited reports
// no bytes. A pull with a descriptor goes through installInput, which also
// shares it with head uploads and lookups of the same input.
func (s *Server) pullOnce(ctx context.Context, peerURL, workerDst string) (int64, error) {
	return s.pullOnceVerified(ctx, peerURL, workerDst, nil)
}
func (s *Server) pullOnceVerified(ctx context.Context, peerURL, workerDst string, d *inputcache.Descriptor) (int64, error) {
	if d != nil {
		n, _, err := s.installInput(ctx, *d, func(ctx context.Context) (io.Reader, func(), error) {
			return s.openPeer(ctx, peerURL, false)
		})
		return n, err
	}
	if inputcache.Eligible(workerDst) {
		n, _, err := s.receiveAccepted(ctx, workerDst, func(ctx context.Context) (io.Reader, func(), error) { return s.openPeer(ctx, peerURL, true) })
		return n, err
	}
	n, _, err := s.shareTransfer(ctx, transferKey{dst: workerDst}, 0, func() (int64, error) {
		return s.pullFromPeer(ctx, peerURL, workerDst)
	})
	return n, err
}

// pullFromPeer GETs a single file from a peer and streams it to disk.
func (s *Server) pullFromPeer(ctx context.Context, peerURL, workerDst string) (int64, error) {
	body, release, err := s.openPeer(ctx, peerURL, false)
	if err != nil {
		return 0, err
	}
	defer release()

	rel, err := filepath.Rel(s.cfg.LakeDir, workerDst)
	if err != nil {
		return 0, err
	}
	return inputcache.InstallIn(ctx, s.artifactRoot, rel, body)
}

// openPeer GETs a file from a peer, decoding zstd on the wire if the peer
// chose to compress. The reader is bounded by the artifact size limit.
func (s *Server) openPeer(ctx context.Context, peerURL string, accepted bool) (io.Reader, func(), error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, peerURL, nil)
	if err != nil {
		return nil, nil, err
	}
	if accepted {
		req.Header.Set(artifactio.AcceptedHeader, "1")
	}
	req.Header.Set("Accept-Encoding", "zstd")
	req.Header.Set(attemptid.Header, s.cfg.AttemptID)
	r, err := s.httpClient.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("get %s: %w", peerURL, err)
	}
	if r.StatusCode/100 != 2 {
		r.Body.Close()
		return nil, nil, fmt.Errorf("get %s: status %d", peerURL, r.StatusCode)
	}
	var body io.Reader = r.Body
	release := func() { r.Body.Close() }
	if hasZstdEncoding(r.Header.Get("Content-Encoding")) {
		dec, err := zstdpool.GetDecoder(r.Body)
		if err != nil {
			r.Body.Close()
			return nil, nil, fmt.Errorf("zstd reader: %w", err)
		}
		body = dec
		release = func() { zstdpool.PutDecoder(dec); r.Body.Close() }
	}
	if accepted {
		if r.Header.Get(artifactio.AcceptedHeader) != "1" {
			release()
			return nil, nil, errors.New("peer lacks accepted output")
		}
		body, err = artifactio.ExactReader(body, r.Header.Get(artifactio.RawSizeHeader))
		if err != nil {
			release()
			return nil, nil, err
		}
	}
	return artifactio.LimitReader(body, artifactio.MaxSize), release, nil
}

// Run executes the manifest's command, captures stdout and stderr, and
// returns the outputs that the command produced with a tentative output
// ticket. With fill_setup, it fills the importArts of the setup files first.
func (s *Server) Run(ctx context.Context, req *pb.RunReq) (reply *pb.RunResp, runErr error) {
	if err := s.checkAttempt(req.GetManifest().GetAttemptId()); err != nil {
		return nil, err
	}
	if req.Manifest == nil || req.Manifest.Cmd == "" {
		return nil, status.Error(codes.InvalidArgument, "manifest cmd is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	select {
	case s.runSlots <- struct{}{}:
		defer func() { <-s.runSlots }()
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	m := req.Manifest
	if m.Schema < 0 || m.Schema > 2 {
		return nil, status.Error(codes.InvalidArgument, "unsupported or incomplete manifest schema")
	}
	tr := s.translatorFor(&pb.HeadRoots{
		Workspace:     m.Workspace,
		LakeHome:      m.LakeHome,
		Toolchain:     m.Toolchain,
		ToolchainRoot: m.ToolchainRoot,
	})

	// For schema 2 with fill_setup, prepare and fill the setup file before running.
	if m.FillSetup && m.Closure != "" {
		if err := s.fillSetupFile(ctx, m, tr); err != nil {
			return nil, err
		}
	}

	directory := ""
	if m.Cwd != nil {
		directory = tr.TranslateString(*m.Cwd)
	}
	outputs := make([]string, len(m.Outputs))
	for i, path := range m.Outputs {
		outputs[i] = tr.TranslateString(path)
	}
	batch, err := s.inventory.begin(outputs)
	if err != nil {
		return nil, err
	}
	defer func() { s.inventory.finish(batch, m, reply) }()
	pc := s.pathCache(&pb.HeadRoots{Workspace: m.Workspace, LakeHome: m.LakeHome, Toolchain: m.Toolchain, ToolchainRoot: m.ToolchainRoot})
	for _, p := range outputs {

		pc.forget(p)
	}
	// The head's estimate is reserved among the jobs of every build on this
	// host; an unknown job reserves nothing.
	slot, err := s.hostSlots.AcquireBudget(ctx, s.cfg.HostSlotsDir, s.cfg.HostSlots, s.memory.Low, s.memoryBudget(req.MemoryEstimateBytes))
	if err != nil {
		return nil, status.FromContextError(err).Err()
	}
	defer slot.Close()
	s.log.Info("run", "job_id", m.JobId, "argc", len(m.Args), "cwd", s.execution.ResolveDirectory(directory), "outputs", len(outputs))
	result, tries, err := s.runCompiler(ctx, slot, m.JobId, execution.Command{
		Path: tr.TranslateString(m.Cmd), Args: tr.TranslateArgs(m.Args),
		Env: tr.TranslateEnv(m.Env), Directory: directory, Outputs: outputs,
	})
	response := &pb.RunResp{
		ExitCode: result.ExitCode, Signal: result.Signal, CoreDumped: result.CoreDumped,
		Stdout: result.Stdout, Stderr: result.Stderr,
		StdoutTruncated: result.StdoutTruncated, StderrTruncated: result.StderrTruncated,
		TComputeS: result.Duration.Seconds(), PeakRssBytes: result.PeakRSSBytes,
		Tries: tries,
	}
	if err != nil {
		s.log.Info("run failed", "job_id", m.JobId, "compute_s", result.Duration.Seconds(),
			"peak_rss_bytes", result.PeakRSSBytes, "tries", len(tries), "memory_peak_bytes", maxMemoryPeak(tries), "error", err)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, status.FromContextError(err).Err()
		}
		response.ExecutorError = err.Error()
		return response, nil
	}
	exit, dt, totalOutBytes := result.ExitCode, result.Duration.Seconds(), result.OutputBytes
	var produced []string
	if exit == 0 {
		// Preservation is separate from command success. A controller requires
		// the durable receipt before it can advertise a cache mapping; storage
		// failures must not cause a successful compiler to run again.
		if receipt, err := s.preserveCachePack(ctx, m, tr.TranslateString(m.Cmd), outputs); err != nil {
			s.log.Error("cache_outbox_failed", "job_id", m.JobId, "attempt_id", s.cfg.AttemptID, "error", err)
		} else if receipt != nil {
			s.log.Info("cache_outbox_preserved", "job_id", m.JobId, "attempt_id", s.cfg.AttemptID,
				"sha256", receipt.SHA256, "bytes", receipt.Size, "path", receipt.Path)
		}
		produced = m.Outputs
	}

	s.jobsRun.Add(1)
	s.tComputeMu.Lock()
	s.tComputeS += dt
	s.tComputeMu.Unlock()
	s.bytesOutputsOut.Add(totalOutBytes)

	s.log.Info("run done", "job_id", m.JobId, "exit", exit, "signal", result.Signal, "core_dumped", result.CoreDumped, "compute_s", dt,
		"out_files", len(produced), "out_bytes", totalOutBytes, "peak_rss_bytes", result.PeakRSSBytes,
		"tries", len(tries), "memory_peak_bytes", maxMemoryPeak(tries))

	response.Outputs = produced
	return response, nil
}

// fillSetupFile fills the importArts of the job's setup files from the
// closure expansion before Run. Run reuses the expansion Precheck kept when
// it is still cached and expands again otherwise. A partial expansion, an
// empty fill for a non-empty expansion, or any FillSetup guard fails the job
// with FailedPrecondition; Lean must never resolve the imports of such a job
// through LEAN_PATH.
func (s *Server) fillSetupFile(ctx context.Context, m *pb.Manifest, tr *pathmap.PathTranslator) error {
	var setupPaths []string
	for _, inputPath := range m.Inputs {
		if setupjson.IsSetupJSON(inputPath) {
			setupPaths = append(setupPaths, inputPath)
		}
	}
	if len(setupPaths) == 0 {
		return status.Error(codes.FailedPrecondition, "setup fill: manifest has fill_setup but no setup file input")
	}
	headRoots := &pb.HeadRoots{
		Workspace:     m.Workspace,
		LakeHome:      m.LakeHome,
		Toolchain:     m.Toolchain,
		ToolchainRoot: m.ToolchainRoot,
	}
	if !closure.ValidPath(m.Closure, m.LakeHome) {
		return status.Error(codes.InvalidArgument, "closure node path outside lake_dir or contains traversal")
	}
	cache := s.closureCacheMgr.getOrCreateCache(headRoots, s)
	expansion, err := cache.Expand(m.Closure)
	if err != nil {
		return status.Error(codes.Internal, fmt.Sprintf("expand closure for fill: %v", err))
	}
	if !expansion.Complete() {
		return status.Error(codes.FailedPrecondition,
			fmt.Sprintf("setup fill: %d closure nodes unknown on this worker", len(expansion.Unknown)))
	}
	if expansion.Edges > 0 && len(expansion.Arts) == 0 {
		return status.Error(codes.FailedPrecondition, "setup fill: non-empty expansion produced an empty importArts map")
	}
	arts := expansion.Arts

	for _, setupPath := range setupPaths {
		if err := s.fillSetup(ctx, tr.TranslateString(setupPath), arts); err != nil {
			s.log.Info("setup fill failed", "job_id", m.JobId, "path", setupPath, "error", err)
			return status.Error(codes.FailedPrecondition, fmt.Sprintf("setup fill: %v", err))
		}
	}
	s.log.Info("setup filled", "job_id", m.JobId, "files", len(setupPaths), "modules", len(arts), "nodes", expansion.Nodes)
	return nil
}

// fillSetup replaces one setup file with its filled form.
func (s *Server) fillSetup(ctx context.Context, workerPath string, arts map[string][][]string) error {
	rel, err := s.artifactRel(workerPath)
	if err != nil {
		return err
	}
	data, err := s.readArtifact(workerPath)
	if err != nil {
		return fmt.Errorf("read setup file: %w", err)
	}
	_, err = inputcache.WriteIn(ctx, s.artifactRoot, rel, func(w io.Writer) error { return closure.FillSetup(w, data, arts) })
	return err
}
