package worker_test

import (
	"context"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/mathlib-initiative/cuenca/go/internal/attemptid"
	"github.com/mathlib-initiative/cuenca/go/internal/coord"
	"github.com/mathlib-initiative/cuenca/go/internal/grpcutil"
	"github.com/mathlib-initiative/cuenca/go/internal/h2cutil"
	"github.com/mathlib-initiative/cuenca/go/internal/worker"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

// runtimeBuild is one build's coordinator and worker on loopback, each
// with the build's capability, as buildrun starts them.
type runtimeBuild struct {
	id, token   string
	coordinator *coord.Server
	address     string
}

func startRuntimeBuild(t *testing.T, id, token string) runtimeBuild {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := coord.NewWithOptions(nil, coord.Options{BuildToken: token})
	served := make(chan struct{})
	go func() { _ = c.ServeListener(ctx, lis); close(served) }()
	ws := t.TempDir()
	w, err := worker.New(worker.Config{GRPCAddr: "127.0.0.1:0", BlobAddr: "127.0.0.1:0", Workspace: ws, LakeDir: filepath.Join(ws, ".lake"), AttemptID: id,
		Toolchain: "/bin", ToolchainRoot: "/", Slots: 1, CoordinatorAddr: lis.Addr().String(), BuildToken: token, HeartbeatInterval: 100 * time.Millisecond}, nil)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	workerDone := make(chan struct{})
	go func() { _ = w.Serve(ctx); close(workerDone) }()
	t.Cleanup(func() {
		cancel()
		<-workerDone
		<-served
	})
	// The worker registers only if the coordinator accepts its capability.
	deadline := time.Now().Add(10 * time.Second)
	for {
		s, err := c.Status(t.Context(), &pb.StatusReq{})
		if err == nil && len(s.Workers) == 1 && s.Workers[0].AttemptId == id {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("build %s: the worker did not register: %v %v", id, s, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	return runtimeBuild{id: id, token: token, coordinator: c, address: lis.Addr().String()}
}

func dialWith(t *testing.T, address string, options ...grpc.DialOption) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient(address, append([]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}, options...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func unauthenticated(t *testing.T, what string, err error) {
	t.Helper()
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("%s: got %v, want Unauthenticated", what, err)
	}
}

// One build's stubs cannot submit to, alter or read another build's
// coordinator, worker or blob endpoints. The build's own calls work.
func TestBuildCapabilityRefusesAnotherBuild(t *testing.T) {
	a := startRuntimeBuild(t, "build-a", strings.Repeat("a1", 32))
	b := startRuntimeBuild(t, "build-b", strings.Repeat("b2", 32))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	// B's stub credentials, and none, against A's coordinator.
	for name, option := range map[string]grpc.DialOption{"other build": grpcutil.BuildCredentials(b.token), "none": grpc.EmptyDialOption{}} {
		foreign := pb.NewCoordinatorServiceClient(dialWith(t, a.address, option))
		_, err := foreign.RegisterWorker(ctx, &pb.RegisterReq{AttemptId: a.id, InstanceId: "rogue", GrpcAddress: "127.0.0.1:1", BlobAddress: "http://127.0.0.1:1", Slots: 8})
		unauthenticated(t, name+" RegisterWorker", err)
		_, err = foreign.Assign(ctx, &pb.AssignReq{AttemptId: a.id})
		unauthenticated(t, name+" Assign", err)
		_, err = foreign.Report(ctx, &pb.JobReport{})
		unauthenticated(t, name+" Report", err)
		_, err = foreign.Status(ctx, &pb.StatusReq{})
		unauthenticated(t, name+" Status", err)
	}

	// A's own stub is assigned A's worker.
	own := pb.NewCoordinatorServiceClient(dialWith(t, a.address, grpcutil.BuildCredentials(a.token)))
	assignment, err := own.Assign(ctx, &pb.AssignReq{AttemptId: a.id})
	if err != nil {
		t.Fatal(err)
	}

	// B's credentials against A's worker.
	foreignWorker := pb.NewWorkerServiceClient(dialWith(t, assignment.GrpcAddress, grpcutil.BuildCredentials(b.token)))
	cwd := "/head"
	job := &pb.RunReq{Manifest: &pb.Manifest{AttemptId: a.id, Cmd: "/usr/bin/env", Workspace: "/head", LakeHome: "/head/.lake", Toolchain: "/bin", ToolchainRoot: "/", Cwd: &cwd,
		Env: map[string]string{"LAKE_DIST_TOKEN": a.token, "CUENCA_BUILD_TOKEN": a.token, "KEPT": "yes"}}}
	_, err = foreignWorker.Run(ctx, job)
	unauthenticated(t, "other build Run", err)
	_, err = foreignWorker.GetMetrics(ctx, &pb.GetMetricsReq{})
	unauthenticated(t, "other build GetMetrics", err)

	// A's own job runs, and the compiler's environment has no capability, also
	// when the build's manifest names one.
	ownWorker := pb.NewWorkerServiceClient(dialWith(t, assignment.GrpcAddress, grpcutil.BuildCredentials(a.token)))
	result, err := ownWorker.Run(ctx, job)
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("own job: %v %v", result, err)
	}
	if out := string(result.Stdout); strings.Contains(out, a.token) || strings.Contains(out, "LAKE_DIST_TOKEN=") || strings.Contains(out, "CUENCA_BUILD_TOKEN=") || !strings.Contains(out, "KEPT=yes") {
		t.Fatalf("compiler environment: %s", out)
	}

	// Blob routes: 401 without A's capability; /healthz stays open.
	put := func(client *http.Client) int {
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, assignment.BlobAddress+"/artifact/build/Foo.olean", strings.NewReader("forged"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(attemptid.Header, a.id)
		r, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		return r.StatusCode
	}
	for name, client := range map[string]*http.Client{"other build": h2cutil.Authorize(h2cClient(), b.token), "none": h2cClient()} {
		if code := put(client); code != http.StatusUnauthorized {
			t.Fatalf("%s PUT /artifact: %d", name, code)
		}
		for _, path := range []string{"/input-cache", "/artifact/build/Foo.olean"} {
			r, err := client.Get(assignment.BlobAddress + path)
			if err != nil {
				t.Fatal(err)
			}
			r.Body.Close()
			if r.StatusCode != http.StatusUnauthorized {
				t.Fatalf("%s GET %s: %d", name, path, r.StatusCode)
			}
		}
	}
	if r, err := h2cClient().Get(assignment.BlobAddress + "/healthz"); err != nil || r.StatusCode != http.StatusOK {
		t.Fatalf("healthz: %v %v", r, err)
	} else {
		r.Body.Close()
	}
	if code := put(h2cutil.Authorize(h2cClient(), a.token)); code/100 != 2 {
		t.Fatalf("own PUT /artifact: %d", code)
	}
	if _, err := own.Release(ctx, &pb.ReleaseReq{AttemptId: a.id, WorkerId: assignment.WorkerId, AssignmentId: assignment.AssignmentId}); err != nil {
		t.Fatal(err)
	}

	// The metrics fan-out carries the capability to the build's workers.
	metrics, err := a.coordinator.Metrics(ctx, &pb.MetricsReq{})
	if err != nil {
		t.Fatal(err)
	}
	if len(metrics.WorkerMetrics) != 1 {
		t.Fatalf("worker metrics: %v", metrics.WorkerMetrics)
	}
	for id, snapshot := range metrics.WorkerMetrics {
		if snapshot == nil || snapshot.UptimeS <= 0 {
			t.Fatalf("worker %s metrics did not arrive: %v", id, snapshot)
		}
	}
	// B's own build is unaffected.
	if _, err := pb.NewCoordinatorServiceClient(dialWith(t, b.address, grpcutil.BuildCredentials(b.token))).Status(ctx, &pb.StatusReq{}); err != nil {
		t.Fatalf("own status of build B: %v", err)
	}
}
