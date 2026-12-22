package stub_test

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/mathlib-initiative/cuenca/go/internal/coord"
	"github.com/mathlib-initiative/cuenca/go/internal/stub"
	"github.com/mathlib-initiative/cuenca/go/internal/worker"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

// TestEndToEnd_GRPC_StubCoordWorker starts a coordinator and one worker (gRPC
// and blob) in-process, then runs the stub on a manifest that produces a file
// with /bin/sh. It checks the wire format, Run, the /artifact download, and
// that the output is on the head's disk.
func TestEndToEnd_GRPC_StubCoordWorker(t *testing.T) {
	// Lake writes symlink-resolved paths in the manifest, and the stub
	// canonicalizes its deployment roots to match. The test must supply
	// canonical paths too (macOS TempDir lives under a symlink).
	headLake, _ := filepath.EvalSymlinks(t.TempDir())
	workerLake, _ := filepath.EvalSymlinks(t.TempDir())

	// 1) Start the coordinator.
	coordLis, _ := net.Listen("tcp", "127.0.0.1:0")
	c := coord.New(nil)
	coordSrv := grpc.NewServer()
	c.Register(coordSrv)
	go coordSrv.Serve(coordLis)
	defer coordSrv.GracefulStop()

	// 2) Start the worker.
	wcfg := worker.Config{
		AttemptID:       "stub-build",
		GRPCAddr:        "127.0.0.1:0",
		BlobAddr:        "127.0.0.1:0",
		Workspace:       headLake, // pretend a shared workspace
		LakeDir:         workerLake,
		Toolchain:       "/bin", // head toolchain derives from cmd: dirname(/bin/sh)
		ToolchainRoot:   "/",
		CoordinatorAddr: coordLis.Addr().String(),
		// The external addresses are not known until the listeners are up.
		// The test calls SetWorkerIDForTest below and skips registration.
	}
	w, err := worker.New(wcfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	wGRPCLis, _ := net.Listen("tcp", "127.0.0.1:0")
	wBlobLis, _ := net.Listen("tcp", "127.0.0.1:0")
	wGRPCSrv := grpc.NewServer()
	pb.RegisterWorkerServiceServer(wGRPCSrv, w)
	go wGRPCSrv.Serve(wGRPCLis)
	defer wGRPCSrv.GracefulStop()
	blobHS := w.BlobServer()
	go blobHS.Serve(wBlobLis)
	defer func() {
		shut, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		blobHS.Shutdown(shut)
	}()

	// 3) Register the worker with the coordinator (via a real RPC call).
	coordConn, _ := grpc.NewClient(coordLis.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	defer coordConn.Close()
	coordCli := pb.NewCoordinatorServiceClient(coordConn)
	rr, err := coordCli.RegisterWorker(context.Background(), &pb.RegisterReq{
		AttemptId: "stub-build", InstanceId: "stub-test",
		GrpcAddress: wGRPCLis.Addr().String(),
		BlobAddress: "http://" + wBlobLis.Addr().String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	w.SetWorkerIDForTest(rr.WorkerId)

	// 4) Write a manifest that creates a file via /bin/sh. Head-side
	// deployment roots are read from the stub's deployment env.
	t.Setenv("LAKE_DIST_HEAD_WORKSPACE", headLake)
	t.Setenv("LAKE_DIST_HEAD_LAKE_DIR", headLake)
	outHead := filepath.Join(headLake, "out.txt")
	cwd := "/tmp"
	manifestPath := filepath.Join(t.TempDir(), "m.json")
	m := map[string]any{
		"job_id":  "it",
		"cmd":     "/bin/sh",
		"args":    []string{"-c", "echo hi > " + outHead},
		"env":     map[string]string{},
		"cwd":     cwd,
		"inputs":  []string{},
		"outputs": []string{outHead},
	}
	stub.WriteTestManifest(t, headLake, manifestPath, m)

	// 5) Run the stub.
	cfg := stub.Config{CoordinatorAddr: coordLis.Addr().String(), AttemptID: "stub-build"}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	exit, _ := stub.Run(ctx, cfg, nil, nil, manifestPath, os.Stdout, os.Stderr)
	if exit != 0 {
		t.Fatalf("stub exit=%d", exit)
	}
	if data, err := os.ReadFile(outHead); err != nil {
		t.Fatalf("output missing: %v", err)
	} else if string(data) != "hi\n" {
		t.Fatalf("output content: %q", string(data))
	}

	// 6) Locate finds the output on this worker.
	loc, err := coordCli.Locate(ctx, &pb.LocateReq{Paths: []string{outHead}, AttemptId: "stub-build"})
	if err != nil {
		t.Fatal(err)
	}
	if l := loc.PeersByPath[outHead]; l == nil || len(l.Peers) != 1 {
		t.Fatalf("expected 1 peer for %s, got %+v", outHead, loc.PeersByPath)
	}

	// 7) Metrics counts the job.
	mm, err := coordCli.Metrics(ctx, &pb.MetricsReq{})
	if err != nil {
		t.Fatal(err)
	}
	if mm.Totals.Jobs != 1 {
		t.Errorf("metrics jobs: %d want 1", mm.Totals.Jobs)
	}

	// Lake can rewrite a setup file at the same path. Refresh its worker
	// copy even though Precheck sees an existing nonempty file.
	setup := filepath.Join(headLake, "M.setup.json")
	m["inputs"] = []string{setup}
	m["args"] = []string{"-c", `cat "$1" > "$2"`, "sh", setup, outHead}
	stub.WriteTestManifest(t, headLake, manifestPath, m)
	for _, body := range []string{`{"options":{"version":1}}`, `{"options":{"version":2}}`} {
		if err := os.WriteFile(setup, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if exit, _ := stub.Run(ctx, cfg, nil, nil, manifestPath, os.Stdout, os.Stderr); exit != 0 {
			t.Fatalf("setup job exited %d", exit)
		}
		if got, err := os.ReadFile(outHead); err != nil || string(got) != body {
			t.Fatalf("stale setup reused: %q, %v; want %q", got, err, body)
		}
	}

	// A process crash crosses the real RPC boundary on both execution paths.
	// It is one completed assignment, never a lost-worker retry or valid output.
	for _, head := range []bool{false, true} {
		t.Run(map[bool]string{false: "remote signal", true: "head signal"}[head], func(t *testing.T) {
			before, _ := coordCli.Status(ctx, &pb.StatusReq{})
			os.Remove(outHead)
			m["inputs"] = []string{}
			m["args"] = []string{"-c", `ulimit -c 0; printf '{"severity":"error"}\n'; printf 'compiler panic\n' >&2; printf partial > "$1"; kill -ABRT $$`, "sh", outHead}
			stub.WriteTestManifest(t, headLake, manifestPath, m)
			cfg.HeadWorkerAddr = ""
			if head {
				cfg.HeadWorkerAddr = wGRPCLis.Addr().String()
			}
			cfg.FaultLog = filepath.Join(t.TempDir(), "faults.log")
			var stdout, stderr bytes.Buffer
			if code, _ := stub.Run(ctx, cfg, nil, nil, manifestPath, &stdout, &stderr); code != 134 {
				t.Fatalf("signal exit = %d, stderr %s", code, &stderr)
			}
			if stdout.String() != "{\"severity\":\"error\"}\n" || !strings.Contains(stderr.String(), "compiler panic\n") || !strings.Contains(stderr.String(), "terminated by signal 6") {
				t.Fatalf("lost diagnostics: stdout=%q stderr=%q", &stdout, &stderr)
			}
			after, _ := coordCli.Status(ctx, &pb.StatusReq{})
			if after.Workers[0].JobsDone != before.Workers[0].JobsDone+1 || after.Workers[0].InUse != 0 {
				t.Fatalf("signal retried or leaked assignment: %v -> %v", before, after)
			}
			for _, path := range []string{outHead, filepath.Join(workerLake, "out.txt"), cfg.FaultLog} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("failed job left %s: %v", path, err)
				}
			}
		})
	}
}
