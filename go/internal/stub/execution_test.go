package stub

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/closure"
	"github.com/mathlib-initiative/cuenca/go/internal/coord"
	"github.com/mathlib-initiative/cuenca/go/internal/worker"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
	"google.golang.org/grpc"
)

// These adapters exercise the real coordinator-facing job path and Worker.Run
// without HTTP endpoints. An assignment to the head worker must need no transfers.
type headWorkerClient struct {
	pb.WorkerServiceClient
	server *worker.Server
}

func (c headWorkerClient) Run(ctx context.Context, r *pb.RunReq, _ ...grpc.CallOption) (*pb.RunResp, error) {
	return c.server.Run(ctx, r)
}

func (c headWorkerClient) AcceptOutputs(ctx context.Context, r *pb.AcceptOutputsReq, _ ...grpc.CallOption) (*pb.AcceptOutputsResp, error) {
	return c.server.AcceptOutputs(ctx, r)
}

type localCoordinator struct {
	pb.CoordinatorServiceClient
	releases    int
	assignments int
}

func (c *localCoordinator) Assign(context.Context, *pb.AssignReq, ...grpc.CallOption) (*pb.AssignResp, error) {
	c.assignments++
	return &pb.AssignResp{WorkerId: 1, AssignmentId: "test-assignment", GrpcAddress: "local:1"}, nil
}

type brokenDiagnosticWriter struct{ short bool }

func TestTruncatedStdoutDoesNotCorruptLakeJSON(t *testing.T) {
	var stdout, stderr bytes.Buffer
	j := &job{stdout: &stdout, stderr: &stderr, m: &pb.Manifest{JobId: "truncated"}, assign: &pb.AssignResp{WorkerId: 1}, runResp: &pb.RunResp{
		Stdout: []byte(`{"severity":"error","message":"unfinished`), StdoutTruncated: true, ExecutorError: "capture limit",
	}}
	if err := j.forwardOutput(); err != nil {
		t.Fatal(err)
	}
	if stdout.Len() != 0 || !strings.Contains(stderr.String(), "truncated compiler stdout follows") || !strings.Contains(stderr.String(), "unfinished") {
		t.Fatalf("truncated diagnostics: stdout=%q stderr=%q", &stdout, &stderr)
	}
}

func (w brokenDiagnosticWriter) Write(p []byte) (int, error) {
	if w.short {
		return len(p) - 1, nil
	}
	return 0, errors.New("diagnostic sink closed")
}

func TestDiagnosticDeliveryFailureIsTerminalExecutorFault(t *testing.T) {
	for _, short := range []bool{false, true} {
		t.Run(map[bool]string{false: "write error", true: "short write"}[short], func(t *testing.T) {
			dir, _ := filepath.EvalSymlinks(t.TempDir())
			w, err := worker.New(worker.Config{Workspace: dir, LakeDir: dir, Toolchain: "/bin", ToolchainRoot: "/", Slots: 1}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			out := filepath.Join(dir, "out")
			manifest := filepath.Join(dir, "manifest.json")
			writeTestManifest(t, dir, manifest, map[string]any{"job_id": "broken-sink", "cmd": "/bin/sh", "args": []string{"-c", `printf diagnostic; printf 'stderr survives' >&2; printf output > out`}, "env": map[string]string{}, "cwd": dir, "inputs": []string{}, "outputs": []string{out}})
			cfg := Config{Workspace: dir, LakeDir: dir, HeadWorkerAddr: "local:1", FaultLog: filepath.Join(dir, "faults"), ProducedLog: filepath.Join(dir, "produced")}
			c := &localCoordinator{}
			clients := &Clients{Coord: c, GetWorker: func(string) (pb.WorkerServiceClient, error) { return headWorkerClient{server: w}, nil }}
			var stderr bytes.Buffer
			code, _ := Run(t.Context(), cfg, clients, slog.Default(), manifest, brokenDiagnosticWriter{short}, &stderr)
			if code != 71 || c.assignments != 1 || c.releases != 1 || stderr.String() != "stderr survives" {
				t.Fatalf("delivery failure: code=%d assignments=%d releases=%d stderr=%q", code, c.assignments, c.releases, &stderr)
			}
			if data, err := os.ReadFile(cfg.FaultLog); err != nil || string(data) != "71 "+manifest+"\n" {
				t.Fatalf("fault record: %q %v", data, err)
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Fatalf("failed delivery left an output: %v", err)
			}
			// The journal records writes, even when we later remove the file.
			if data, err := os.ReadFile(cfg.ProducedLog); err != nil || string(data) != "\n"+out+"\n" {
				t.Fatalf("produced log: %q %v", data, err)
			}
		})
	}
}
func (c *localCoordinator) Release(context.Context, *pb.ReleaseReq, ...grpc.CallOption) (*pb.ReleaseResp, error) {
	c.releases++
	return &pb.ReleaseResp{}, nil
}
func (c *localCoordinator) Report(context.Context, *pb.JobReport, ...grpc.CallOption) (*pb.ReportResp, error) {
	return &pb.ReportResp{}, nil
}

type reportingCoordinator struct {
	localCoordinator
	reports []*pb.JobReport
	cancel  context.CancelFunc
}

func (c *reportingCoordinator) Report(_ context.Context, r *pb.JobReport, _ ...grpc.CallOption) (*pb.ReportResp, error) {
	c.reports = append(c.reports, r)
	return &pb.ReportResp{}, nil
}

func (c *reportingCoordinator) Release(ctx context.Context, r *pb.ReleaseReq, o ...grpc.CallOption) (*pb.ReleaseResp, error) {
	if c.cancel != nil {
		c.cancel() // end the job after its first try
	}
	return c.localCoordinator.Release(ctx, r, o...)
}

type retryCoordinator struct {
	reportingCoordinator
	failAssign bool
}

func (c *retryCoordinator) Assign(ctx context.Context, req *pb.AssignReq, opts ...grpc.CallOption) (*pb.AssignResp, error) {
	if c.assignments == 0 {
		time.Sleep(time.Millisecond)
		return c.localCoordinator.Assign(ctx, req, opts...)
	}
	if c.failAssign {
		return nil, errors.New("assignment failed")
	}
	return &pb.AssignResp{WorkerId: 2, AssignmentId: "retry", GrpcAddress: "other:2"}, nil
}

type reregisteredWorker struct{ pb.WorkerServiceClient }

func (reregisteredWorker) Run(context.Context, *pb.RunReq, ...grpc.CallOption) (*pb.RunResp, error) {
	return &pb.RunResp{ExecutorError: "failed", Tries: []*pb.ExecutionTry{{WorkerId: 3, ExecutorFailed: true}}}, nil
}

func TestReportKeepsLastExecutionWhenRetryFailsBeforeRun(t *testing.T) {
	for _, failAssign := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			c := &retryCoordinator{failAssign: failAssign}
			clients := &Clients{Coord: c, GetWorker: func(addr string) (pb.WorkerServiceClient, error) {
				if addr != "local:1" {
					return nil, errors.New("dial failed")
				}
				return reregisteredWorker{}, nil
			}}
			j := &job{ctx: t.Context(), cfg: Config{HeadWorkerAddr: "local:1"}, clients: clients,
				log: slog.Default(), started: time.Now(), m: &pb.Manifest{JobId: "M"}}
			if _, done := j.runTries(); done || len(c.reports) != 1 {
				t.Fatalf("done=%t reports=%v", done, c.reports)
			}
			report := c.reports[0]
			if report.WorkerId != 1 || report.TAssignS != 0.001 || len(report.Tries) != 1 || report.Tries[0].WorkerId != 1 {
				t.Fatalf("failAssign=%t report=%v", failAssign, report)
			}
		})
	}
}

// The stub reports each worker try once per job, with its memory record,
// also when the job ends without a definitive outcome.
func TestReportCarriesWorkerTriesAlsoAfterExecutorFailure(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	w, err := worker.New(worker.Config{Workspace: dir, LakeDir: dir, Toolchain: "/bin", ToolchainRoot: "/", Slots: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	cfg, err := ResolveConfig(Config{Workspace: dir, LakeDir: dir, HeadWorkerAddr: "local:1"})
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out")
	for _, tc := range []struct {
		name, script string
		code         int
		done         bool
		exit         int32
	}{
		// The command exits 0 but leaves no output: an executor failure.
		{"executor failure", `true`, 71, false, 0},
		{"compiler failure", `exit 42`, 42, true, 42},
		{"success", `printf output > out`, 0, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c := &reportingCoordinator{}
			if !tc.done {
				c.cancel = cancel
			}
			clients := &Clients{Coord: c, GetWorker: func(string) (pb.WorkerServiceClient, error) { return headWorkerClient{server: w}, nil }}
			j := &job{ctx: ctx, cfg: cfg, clients: clients, log: slog.Default(), stdout: io.Discard, stderr: io.Discard, started: time.Now(),
				m: &pb.Manifest{JobId: "M", Cmd: "/bin/sh", Args: []string{"-c", tc.script}, Outputs: []string{out}}}
			applyHeadRoots(j.m, cfg)
			code, done := j.run()
			if code != tc.code || done != tc.done {
				t.Fatalf("got (%d,%v), want (%d,%v)", code, done, tc.code, tc.done)
			}
			if len(c.reports) != 1 || len(c.reports[0].Tries) != 1 {
				t.Fatalf("reports %v", c.reports)
			}
			try := c.reports[0].Tries[0]
			if try.ExitCode != tc.exit || try.OomKilled || try.Exclusive || try.WorkerId != c.reports[0].WorkerId {
				t.Fatalf("try %v", try)
			}
		})
	}
}

func TestHeadWorkerAssignmentUsesWorkerExecution(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	w, err := worker.New(worker.Config{Workspace: dir, LakeDir: dir, Toolchain: "/bin", ToolchainRoot: "/", Slots: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	cfg, err := ResolveConfig(Config{Workspace: dir, LakeDir: dir, HeadWorkerAddr: "local:1"})
	if err != nil {
		t.Fatal(err)
	}
	c := &localCoordinator{}
	clients := &Clients{Coord: c, GetWorker: func(string) (pb.WorkerServiceClient, error) { return headWorkerClient{server: w}, nil }}
	for _, tc := range []struct {
		name, script string
		code         int
		done         bool
	}{
		{"success", `cat asset > out`, 0, true},
		{"stale", `true`, 71, false},
		{"compiler failure", `printf partial > out; exit 42`, 42, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(dir, "out")
			if err := os.WriteFile(out, []byte("stale"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "asset"), []byte("captured"), 0o600); err != nil {
				t.Fatal(err)
			}
			j := &job{ctx: t.Context(), cfg: cfg, clients: clients, coord: c, log: slog.Default(), stdout: io.Discard, stderr: io.Discard, started: time.Now(), m: &pb.Manifest{Cmd: "/bin/sh", Args: []string{"-c", tc.script}, Outputs: []string{out}}}
			applyHeadRoots(j.m, cfg)
			code, done := j.tryOnWorker()
			if code != tc.code || done != tc.done {
				t.Fatalf("got (%d,%v), want (%d,%v)", code, done, tc.code, tc.done)
			}
			if tc.name == "success" {
				b, err := os.ReadFile(out)
				if err != nil || string(b) != "captured" {
					t.Fatalf("output %q: %v", b, err)
				}
			} else if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("invalid output remains: %v", err)
			}
		})
	}
	m, _ := w.GetMetrics(t.Context(), &pb.GetMetricsReq{})
	if m.JobsRun != 2 || c.releases != 3 {
		t.Fatalf("head worker path bypassed Run or release: jobs=%d, releases=%d", m.JobsRun, c.releases)
	}
}

// The ordinary execution path must keep a real coordinator reservation alive
// across several TTLs; a configuration tuned to one benchmark is insufficient.
type leasedCoordinator struct {
	pb.CoordinatorServiceClient
	server *coord.Server
}

func (c leasedCoordinator) Assign(ctx context.Context, r *pb.AssignReq, _ ...grpc.CallOption) (*pb.AssignResp, error) {
	return c.server.Assign(ctx, r)
}
func (c leasedCoordinator) Release(ctx context.Context, r *pb.ReleaseReq, _ ...grpc.CallOption) (*pb.ReleaseResp, error) {
	return c.server.Release(ctx, r)
}
func (c leasedCoordinator) Renew(ctx context.Context, r *pb.ReleaseReq, _ ...grpc.CallOption) (*pb.ReleaseResp, error) {
	return c.server.Renew(ctx, r)
}
func (c leasedCoordinator) Report(ctx context.Context, r *pb.JobReport, _ ...grpc.CallOption) (*pb.ReportResp, error) {
	return c.server.Report(ctx, r)
}

func TestLongJobRenewsRealCoordinatorAssignment(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	w, err := worker.New(worker.Config{Workspace: dir, LakeDir: dir, Toolchain: "/bin", ToolchainRoot: "/", Slots: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	coordinator := coord.NewWithOptions(nil, coord.Options{AssignTTL: 300 * time.Millisecond, EvictAfter: -1})
	_, err = coordinator.RegisterWorker(t.Context(), &pb.RegisterReq{GrpcAddress: "local:1", BlobAddress: "http://local:2", Slots: 1})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := ResolveConfig(Config{Workspace: dir, LakeDir: dir, HeadWorkerAddr: "local:1"})
	if err != nil {
		t.Fatal(err)
	}
	client := leasedCoordinator{server: coordinator}
	clients := &Clients{Coord: client, GetWorker: func(string) (pb.WorkerServiceClient, error) { return headWorkerClient{server: w}, nil }}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case now := <-ticker.C:
				coordinator.Sweep(now)
			case <-ctx.Done():
				return
			}
		}
	}()
	output := filepath.Join(dir, "out")
	j := &job{ctx: ctx, cfg: cfg, clients: clients, coord: client, log: slog.Default(), stdout: io.Discard, stderr: io.Discard, started: time.Now(), m: &pb.Manifest{Cmd: "/bin/sh", Args: []string{"-c", "sleep 1; printf complete > out"}, Outputs: []string{output}}}
	applyHeadRoots(j.m, cfg)
	code, done := j.tryOnWorker()
	cancel()
	<-stopped
	if code != 0 || !done {
		t.Fatalf("long job failed: code=%d done=%v", code, done)
	}
	status, err := coordinator.Status(t.Context(), &pb.StatusReq{})
	if err != nil || len(status.Workers) != 1 || status.Workers[0].JobsDone != 1 || status.Workers[0].InUse != 0 {
		t.Fatalf("completion: %+v %v", status, err)
	}
}

func TestCompilerJournalFailureDiscardsSuccessfulOutputs(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	w, err := worker.New(worker.Config{Workspace: dir, LakeDir: dir, Toolchain: "/bin", ToolchainRoot: "/", Slots: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	cfg, err := ResolveConfig(Config{Workspace: dir, LakeDir: dir, HeadWorkerAddr: "local:1", ProducedLog: dir})
	if err != nil {
		t.Fatal(err)
	}
	c := &localCoordinator{}
	clients := &Clients{Coord: c, GetWorker: func(string) (pb.WorkerServiceClient, error) { return headWorkerClient{server: w}, nil }}
	out := filepath.Join(dir, "out")
	j := &job{ctx: t.Context(), cfg: cfg, clients: clients, coord: c, log: slog.Default(), stdout: io.Discard, stderr: io.Discard, started: time.Now(), m: &pb.Manifest{Cmd: "/bin/sh", Args: []string{"-c", "printf output > out"}, Outputs: []string{out}}}
	applyHeadRoots(j.m, cfg)
	if code, done := j.tryOnWorker(); code != 71 || done {
		t.Fatalf("journal failure accepted compiler result: %d %v", code, done)
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unrecorded output retained: %v", err)
	}

}

type nativePackCoordinator struct {
	localCoordinator
	blob string
}

func (c *nativePackCoordinator) Assign(context.Context, *pb.AssignReq, ...grpc.CallOption) (*pb.AssignResp, error) {
	return &pb.AssignResp{WorkerId: 1, AssignmentId: "native-pack", AttemptId: "pack", GrpcAddress: "remote:1", BlobAddress: c.blob}, nil
}
func (c *nativePackCoordinator) Locate(context.Context, *pb.LocateReq, ...grpc.CallOption) (*pb.LocateResp, error) {
	return &pb.LocateResp{}, nil
}
func (c headWorkerClient) Precheck(ctx context.Context, r *pb.PrecheckReq, _ ...grpc.CallOption) (*pb.PrecheckResp, error) {
	return c.server.Precheck(ctx, r)
}

func TestNativePackRefreshesHeadGeneratedTrace(t *testing.T) {
	head, _ := filepath.EvalSymlinks(t.TempDir())
	remote, _ := filepath.EvalSymlinks(t.TempDir())
	tc, _ := filepath.EvalSymlinks(t.TempDir())
	if err := os.WriteFile(filepath.Join(tc, "leantar"), []byte("#!/bin/sh\ncat \"$1\" > \"$2\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	w, err := worker.New(worker.Config{Workspace: remote, LakeDir: remote, Toolchain: tc, ToolchainRoot: filepath.Dir(tc), Slots: 1, AttemptID: "pack"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	server := httptest.NewServer(w.BlobServer().Handler)
	defer server.Close()
	trace, out := filepath.Join(head, "M.trace"), filepath.Join(head, "M.ltar")
	if err := os.WriteFile(trace, []byte("new trace"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remote, "M.trace"), []byte("old restored trace"), 0600); err != nil {
		t.Fatal(err)
	}
	packLog := filepath.Join(head, "cache-packs.jsonl")
	cfg, err := ResolveConfig(Config{Workspace: head, LakeDir: head, AttemptID: "pack", ProducedLog: filepath.Join(head, "produced"), PackLog: packLog})
	if err != nil {
		t.Fatal(err)
	}
	// Lake writes the trace after compilation.
	if err := recordProduced(cfg.ProducedLog, []string{trace}); err != nil {
		t.Fatal(err)
	}
	c := &nativePackCoordinator{blob: server.URL}
	clients := &Clients{Coord: c, GetWorker: func(string) (pb.WorkerServiceClient, error) { return headWorkerClient{server: w}, nil }, HTTP: server.Client()}
	// Every manifest names a closure node; the pack job's node has no imports.
	node := filepath.Join(head, "M.json")
	nodeBytes := []byte(`{"schema":1,"imports":[]}`)
	if err := os.WriteFile(node, nodeBytes, 0600); err != nil {
		t.Fatal(err)
	}
	j := &job{ctx: t.Context(), cfg: cfg, clients: clients, coord: c, log: slog.Default(), stdout: io.Discard, stderr: io.Discard, started: time.Now(),
		closureNode: node, closureDigest: closure.Digest(nodeBytes),
		m: &pb.Manifest{Schema: ManifestSchema, Closure: node, JobId: "pkg_M:ltar", Cmd: filepath.Join(tc, "leantar"), Args: []string{trace, out}, Inputs: []string{trace}, Outputs: []string{out}}}
	applyHeadRoots(j.m, cfg)
	j.m.AttemptId = "pack"
	if code, done := j.run(); code != 0 || !done {
		t.Fatalf("pack result %d %v", code, done)
	}
	body, err := os.ReadFile(out)
	if err != nil || string(body) != "new trace" {
		t.Fatalf("packed stale trace: %q %v", body, err)
	}
	// The successful pack leaves exactly one hint naming Lake's hash and size.
	hash, _ := lakeArchiveHash(strings.NewReader("new trace"), 9)
	hints, err := os.ReadFile(packLog)
	if want := fmt.Sprintf("\n{\"h\":\"%016x\",\"n\":9}\n", hash); err != nil || string(hints) != want {
		t.Fatalf("pack hints %q %v, want %q", hints, err, want)
	}
}

type lostResponse struct {
	pb.WorkerServiceClient
	loseRun bool
	accepts int
}

func (w *lostResponse) Run(ctx context.Context, r *pb.RunReq, _ ...grpc.CallOption) (*pb.RunResp, error) {
	if w.loseRun {
		return nil, errors.New("unknown execution outcome")
	}
	return &pb.RunResp{Outputs: r.Manifest.Outputs, OutputTicket: "ticket"}, nil
}

func (w *lostResponse) AcceptOutputs(context.Context, *pb.AcceptOutputsReq, ...grpc.CallOption) (*pb.AcceptOutputsResp, error) {
	w.accepts++
	return nil, errors.New("lost acknowledgement")
}

func TestAmbiguousHeadRPCNeverStartsAnotherProducer(t *testing.T) {
	for _, loseRun := range []bool{true, false} {
		c := &localCoordinator{}
		w := &lostResponse{loseRun: loseRun}
		clients := &Clients{Coord: c, GetWorker: func(string) (pb.WorkerServiceClient, error) { return w, nil }}
		j := &job{ctx: t.Context(), cfg: Config{HeadWorkerAddr: "local:1"}, clients: clients, log: slog.Default(), started: time.Now(),
			stdout: io.Discard, stderr: io.Discard, m: &pb.Manifest{JobId: "M", Outputs: []string{filepath.Join(t.TempDir(), "M.olean")}}}
		code, done := j.run()
		if c.assignments != 1 || c.releases != 1 || (loseRun && (done || code != 71 || w.accepts != 0)) || (!loseRun && (!done || code != 0 || w.accepts != 1)) {
			t.Fatalf("loseRun=%t, code=%d done=%t assignments=%d releases=%d accepts=%d", loseRun, code, done, c.assignments, c.releases, w.accepts)
		}
	}
}
