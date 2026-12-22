package buildrun

import (
	"archive/tar"
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/buildinfo"
	"github.com/mathlib-initiative/cuenca/go/internal/hostexec"
	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	"github.com/mathlib-initiative/cuenca/go/internal/prep"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls/servicetlstest"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func remoteFixture(t *testing.T, cfg Config, ttl time.Duration, wrappers ...func(workspace.Materialize) workspace.Materialize) (hostservice.Endpoint, *hostservice.Client, *hostexec.Manager, *workspace.Local) {
	t.Helper()
	return remoteFixtureWithLimits(t, cfg, ttl, hostexec.Limits{Workers: 2, Slots: 2}, wrappers...)
}

func remoteFixtureWithLimits(t *testing.T, cfg Config, ttl time.Duration, limits hostexec.Limits, wrappers ...func(workspace.Materialize) workspace.Materialize) (hostservice.Endpoint, *hostservice.Client, *hostexec.Manager, *workspace.Local) {
	t.Helper()
	return remoteFixtureIn(t, t.TempDir(), cfg, ttl, limits, wrappers...)
}

// remoteFixtureIn serves a worker host with its state in dir. The host
// trusts the build's identity as the role head.
func remoteFixtureIn(t *testing.T, dir string, cfg Config, ttl time.Duration, limits hostexec.Limits, wrappers ...func(workspace.Materialize) workspace.Materialize) (hostservice.Endpoint, *hostservice.Client, *hostexec.Manager, *workspace.Local) {
	t.Helper()
	materialize, err := workspace.SelectMaterializer(cfg.Spec.Source.Format, filepath.Join(dir, "git-mirrors"), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, wrap := range wrappers {
		materialize = wrap(materialize)
	}
	workspaces, err := workspace.NewLocal(filepath.Join(dir, "workspaces"), materialize)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := hostexec.New(filepath.Join(dir, "execution"), cfg.WorkerBinary, "127.0.0.1", workspaces, ttl, limits)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { manager.Close() })
	id, receiver := hostReceiver(t, cfg)
	s := hostservice.Service{Workspaces: workspaces, Execution: manager, TopologyFile: filepath.Join(dir, "topology.json"), Sources: filepath.Join(dir, "sources"), Role: receiver.RequestRole, Info: hostservice.Info{Version: 1, SourceFormat: cfg.Spec.Source.Format, Toolchains: buildcontext.ToolchainTable{"test/lean:v1": {CacheKey: cfg.Spec.
		CacheKey, SHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",

		Directory: filepath.Dir(cfg.Spec.ToolchainRoot),
	}},
	}}
	handler, err := s.Handler()
	if err != nil {
		t.Fatal(err)
	}
	server := servicetlstest.Server(t, receiver, handler)
	e := hostservice.Endpoint{URL: server.URL, Certificate: id.PEM}
	client, err := hostservice.NewClient(cfg.Identity, e)
	if err != nil {
		t.Fatal(err)
	}
	return e, client, manager, workspaces
}

func TestRemoteWorkersRegisterAndRunWithDifferentSlotCounts(t *testing.T) {
	for _, mode := range []string{"direct", "cache"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			marker, finish := filepath.Join(dir, "coordinator"), filepath.Join(dir, "finish")
			build := stubRecord(marker) + `; while [ ! -f '` + finish + `' ]; do sleep 0.02; done`
			var cfg Config
			if mode == "cache" {
				cfg = asyncCacheConfig(t, build)
			} else {
				cfg, _ = setup(t, build)
			}
			cfg.CoordinatorHost = "127.0.0.1"
			for _, slots := range []int{8, 36} {
				endpoint, _, _, _ := remoteFixtureWithLimits(t, cfg, time.Minute, hostexec.Limits{Workers: 1, Slots: slots})
				cfg.RemoteWorkers = append(cfg.RemoteWorkers, endpoint)
				cfg.RemoteWorkerSlots = append(cfg.RemoteWorkerSlots, slots)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			done := make(chan asyncOutcome, 1)
			go func() { r, err := Run(ctx, cfg); done <- asyncOutcome{r, err} }()
			conn, credentials := dialAsStub(t, marker)
			client := pb.NewCoordinatorServiceClient(conn)
			var registered *pb.StatusResp
			wait(t, func() bool {
				registered, _ = client.Status(ctx, &pb.StatusReq{})
				return len(registered.GetWorkers()) == 2
			})
			first, second := registered.Workers[0], registered.Workers[1]
			if min(first.Capacity, second.Capacity) != 8 || max(first.Capacity, second.Capacity) != 36 {
				t.Fatalf("registered workers: %v", registered)
			}
			// Each worker registers the participant of its workspace, in the order of the hosts.
			for _, w := range registered.Workers {
				if want := map[int32]string{8: "worker-1", 36: "worker-2"}[w.Capacity]; w.ParticipantId != want {
					t.Fatalf("worker with %d slots registered participant %q, want %q", w.Capacity, w.ParticipantId, want)
				}
			}
			for _, excluded := range []string{first.GrpcAddr, second.GrpcAddr} {
				assignment, err := client.Assign(ctx, &pb.AssignReq{AttemptId: cfg.Spec.AttemptID, ExcludedGrpcAddresses: []string{excluded}})
				if err != nil {
					t.Fatal(err)
				}
				worker, err := grpc.NewClient(assignment.GrpcAddress, grpc.WithTransportCredentials(insecure.NewCredentials()), credentials)
				if err != nil {
					t.Fatal(err)
				}
				job, err := pb.NewWorkerServiceClient(worker).Run(ctx, &pb.RunReq{Manifest: &pb.Manifest{AttemptId: cfg.Spec.AttemptID, Cmd: "/bin/cat", Args: []string{"Main.lean"}}})
				worker.Close()
				if err != nil || job.GetExitCode() != 0 || job.GetExecutorError() != "" || string(job.GetStdout()) != "dirty source\n" {
					t.Fatalf("worker job: %v %v", job, err)
				}
				if _, err := client.Release(ctx, &pb.ReleaseReq{AttemptId: cfg.Spec.AttemptID, WorkerId: assignment.WorkerId, AssignmentId: assignment.AssignmentId}); err != nil {
					t.Fatal(err)
				}
				if _, err := client.Report(ctx, &pb.JobReport{AttemptId: cfg.Spec.AttemptID, WorkerId: assignment.WorkerId, BytesUploaded: 5, BytesDownloaded: 3, TUploadS: 0.25, TRunS: 1}); err != nil {
					t.Fatal(err)
				}
			}
			file(t, finish, "done")
			got := <-done
			if got.err != nil || got.result.State != "succeeded" || !got.result.Cleanup {
				t.Fatalf("build: %+v %v", got.result, got.err)
			}
			want := []HostStats{{Participant: "worker-1", Jobs: 1, BytesFromHead: 5, BytesToHead: 3, TransferMS: 250, RunMS: 1000},
				{Participant: "worker-2", Jobs: 1, BytesFromHead: 5, BytesToHead: 3, TransferMS: 250, RunMS: 1000}}
			if !reflect.DeepEqual(got.result.Hosts, want) {
				t.Fatalf("hosts = %+v, want %+v", got.result.Hosts, want)
			}
		})
	}
}

func TestRecipeRemoteHostsConcurrentBuilds(t *testing.T) {
	cfg, original := setup(t, "mkdir -p .lake/build; cat Main.lean > .lake/build/output; sleep 0.2")
	base := filepath.Dir(cfg.Spec.Source.Location)
	source := filepath.Join(base, "source")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", source}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git: %v: %s", err, out)
		}
	}
	git("init", "-q")
	git("add", ".")
	git("-c", "user.name=Recipe Test", "-c", "user.email=recipe@example.invalid", "commit", "-qm", "base")
	git("remote", "add", "origin", "file://"+source)
	workspaces, err := workspace.NewLocal(original.StateDirectory(), workspace.GitRecipe(filepath.Join(base, "git-mirrors")))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Workspaces = workspaces
	cfg.Spec.Source.Format = prep.RecipeFormat
	cfg.Spec.Source.Location = filepath.Join(base, "recipe-a.tar")
	file(t, filepath.Join(source, "Main.lean"), "first dirty snapshot\n")
	cfg.Spec.Source.SHA256, err = prep.CaptureRecipe(t.Context(), source, cfg.Spec.Source.Location)
	if err != nil {
		t.Fatal(err)
	}
	second := cfg
	second.Spec.AttemptID = "second-recipe"
	second.Directory += "-second"
	second.Spec.Source.Location = filepath.Join(base, "recipe-b.tar")
	file(t, filepath.Join(source, "Main.lean"), "second dirty snapshot\n")
	second.Spec.Source.SHA256, err = prep.CaptureRecipe(t.Context(), source, second.Spec.Source.Location)
	if err != nil {
		t.Fatal(err)
	}
	a, _, managerA, pa := remoteFixture(t, cfg, 30*time.Second)
	b, _, managerB, pb := remoteFixture(t, cfg, 30*time.Second)
	// A worker that ended leaves the host's memory; its record answers from disk.
	t.Cleanup(func() {
		if n := len(managerA.Active()) + len(managerB.Active()); n != 0 {
			t.Errorf("%d ended workers are still in the hosts' memory", n)
		}
	})
	cfg.RemoteWorkers = []hostservice.Endpoint{a, b}
	cfg.CoordinatorHost = "127.0.0.1"
	second.RemoteWorkers, second.CoordinatorHost = cfg.RemoteWorkers, cfg.CoordinatorHost
	type outcome struct {
		result Result
		err    error
	}
	done := make(chan outcome, 2)
	for _, config := range []Config{cfg, second} {
		go func() { r, err := Run(t.Context(), config); done <- outcome{r, err} }()
	}
	for range 2 {
		got := <-done
		if got.err != nil || !got.result.Cleanup || got.result.State != "succeeded" {
			t.Fatalf("recipe build: %+v %v", got.result, got.err)
		}
		want := "first dirty snapshot\n"
		if got.result.AttemptID == second.Spec.AttemptID {
			want = "second dirty snapshot\n"
		}
		archive, err := os.Open(got.result.Artifacts)
		if err != nil {
			t.Fatal(err)
		}
		tr := tar.NewReader(archive)
		found := false
		for {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				archive.Close()
				t.Fatal(err)
			}
			if h.Name == "build/output" {
				content, err := io.ReadAll(tr)
				found = err == nil && string(content) == want
			}
		}
		archive.Close()
		if !found {
			t.Fatal("concurrent recipe build used the wrong dirty sources")
		}
		for i, p := range []*workspace.Local{workspaces, pa, pb} {
			record, err := p.Inspect(t.Context(), got.result.Handles[i])
			if err != nil || record.State != "released" {
				t.Fatalf("recipe cleanup: %+v %v", record, err)
			}
		}
	}
}

func TestRemoteHostsConcurrentBuilds(t *testing.T) {
	cfg, _ := setup(t, "mkdir -p .lake/build; cat Main.lean > .lake/build/output; sleep 0.2")
	a, _, _, pa := remoteFixture(t, cfg, 30*time.Second)
	b, _, _, pb := remoteFixture(t, cfg, 30*time.Second)
	cfg.RemoteWorkers = []hostservice.Endpoint{a, b}
	cfg.CoordinatorHost = "127.0.0.1"
	second := cfg
	second.Spec.AttemptID = "another-build"
	second.Directory += "-second"
	type outcome struct {
		result Result
		err    error
	}
	results := make(chan outcome, 2)
	for _, config := range []Config{cfg, second} {
		go func() { r, e := Run(t.Context(), config); results <- outcome{r, e} }()
	}
	for range 2 {
		r := <-results
		if r.err != nil || !r.result.Cleanup || r.result.State != "succeeded" {
			t.Fatalf("%+v: %v", r.result, r.err)
		}
		for i, workspaces := range []*workspace.Local{pa, pb} {
			record, err := workspaces.Inspect(t.Context(), r.result.Handles[i+1])
			if err != nil || record.State != "released" {
				t.Fatalf("remote cleanup: %+v %v", record, err)
			}
		}
	}
}

func TestRemotePreparationAuthDigestLeaseAndRestart(t *testing.T) {
	cfg, _ := setup(t, "exit 0")
	dir := t.TempDir()
	e, client, manager, workspaces := remoteFixtureIn(t, dir, cfg, 600*time.Millisecond, hostexec.Limits{Workers: 2, Slots: 2})
	if r, err := http.Get(e.URL + "/v1/info"); err == nil {
		r.Body.Close()
		t.Fatal("unauthenticated request accepted")
	}
	if err := client.Upload(t.Context(), strings.Repeat("0", 64), cfg.Spec.Source.Location); err == nil {
		t.Fatal("bad digest accepted")
	}
	if err := client.Upload(t.Context(), cfg.Spec.Source.SHA256, cfg.Spec.Source.Location); err != nil {
		t.Fatal(err)
	}
	spec := cfg.Spec
	spec.Source.Location = "sha256:" + spec.Source.SHA256
	prepared, err := client.Prepare(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := client.Prepare(t.Context(), spec)
	if err != nil || retry.Record.DescriptionFile != prepared.Record.DescriptionFile {
		t.Fatal("prepare retry changed workspace", err)
	}
	changed := spec
	changed.CacheKey = strings.Repeat("b", 64)
	if _, err := client.Prepare(t.Context(), changed); err == nil {
		t.Fatal("runtime mismatch accepted")
	}
	handle := prepared.Record.Handle
	start := hostexec.Spec{Handle: handle, Coordinator: "127.0.0.1:1", Slots: 1}
	tooLarge := start
	tooLarge.Slots = 3
	token := newBuildToken()
	if _, err := client.Start(t.Context(), tooLarge, token); err == nil {
		t.Fatal("host capacity limit ignored")
	}
	// A host-launched worker always needs the build capability.
	if _, err := client.Start(t.Context(), start, ""); err == nil {
		t.Fatal("a worker started without the build capability")
	}
	if _, err := client.Start(t.Context(), start, token); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Start(t.Context(), start, token); err != nil {
		t.Fatal("start retry failed", err)
	}
	if _, err := client.Start(t.Context(), start, newBuildToken()); err == nil {
		t.Fatal("a start with another capability took the running worker")
	}
	// The host's status names the build of each worker and its slots: a
	// controller reads from it what the host still has room for.
	if status, err := client.Status(t.Context()); err != nil || len(status.Workers) != 1 || status.Workers[0].Attempt != cfg.Spec.AttemptID || status.Workers[0].Spec.Slots != 1 || status.MaxSlots != 2 {
		t.Fatalf("%+v %v", status, err)
	}
	// Neither an answer of the host nor its record holds the capability.
	status, err := client.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	inspected, err := client.Renew(t.Context(), handle)
	if err != nil {
		t.Fatal(err)
	}
	answers, _ := json.Marshal([]any{status, inspected})
	record, err := os.ReadFile(filepath.Join(dir, "execution", handle, "process.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(answers)+string(record), token) {
		t.Fatal("the build capability leaked into a host answer or record")
	}
	if _, err := client.Release(t.Context(), handle); err == nil {
		t.Fatal("released a live worker")
	}
	// No renewal: the host terminates the process, then allows workspace release.
	wait(t, func() bool { s, err := manager.Inspect(handle, false); return err == nil && s.State == "stopped" })
	if _, err := client.Start(t.Context(), start, token); err == nil {
		t.Fatal("replayed a completed attempt")
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := hostexec.New(filepath.Join(dir, "execution"), cfg.WorkerBinary, "127.0.0.1", workspaces, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	s, err := reopened.Inspect(handle, false)
	if err != nil || s.State != "stopped" {
		t.Fatalf("restart lost process record: %+v %v", s, err)
	}
	if _, err := workspaces.Release(t.Context(), handle); err != nil {
		t.Fatal(err)
	}
	if _, err := workspaces.Prepare(t.Context(), prepared.Record.Spec); err == nil {
		t.Fatal("reused a released handle")
	}
}

func TestRemoteWorkerFailureCancelsBuild(t *testing.T) {
	cfg, _ := setup(t, "echo running > .lake/running; sleep 60")
	e, _, manager, _ := remoteFixture(t, cfg, 30*time.Second)
	cfg.RemoteWorkers, cfg.CoordinatorHost = []hostservice.Endpoint{e}, "127.0.0.1"
	ctx, stop := context.WithTimeout(t.Context(), 15*time.Second)
	defer stop()
	result := make(chan Result, 1)
	go func() { r, _ := Run(ctx, cfg); result <- r }()
	headSpec := cfg.Spec
	headSpec.ParticipantID = "head"
	wait(t, func() bool {
		r, err := cfg.Workspaces.Inspect(t.Context(), headSpec.Handle())
		if err != nil || r.State != "ready" {
			return false
		}
		c, err := buildcontext.Load(r.DescriptionFile)
		if err != nil {
			return false
		}
		_, err = os.Stat(filepath.Join(c.LakeDir, "running"))
		return err == nil
	})
	workerSpec := cfg.Spec
	workerSpec.ParticipantID = "worker-1"
	if _, err := manager.Stop(t.Context(), workerSpec.Handle()); err != nil {
		t.Fatal(err)
	}
	r := <-result
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || r.State != "failed" || !r.Cleanup || !strings.Contains(r.Error, "remote worker stopped") {
		t.Fatalf("%+v", r)
	}
}

func TestHostCrashClosesWorkerLifetimeAndPreservesRecord(t *testing.T) {
	cfg, workspaces := setup(t, "exit 0")
	record, err := workspaces.Prepare(t.Context(), cfg.Spec)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(t.TempDir(), "execution")
	cmd := exec.Command(cfg.WorkerBinary, "--test-host", directory, workspaces.StateDirectory(), record.Handle)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	reader := bufio.NewReader(stdout)
	line, err := reader.ReadString('\n')
	if err != nil || line != "started\n" {
		t.Fatalf("host startup: %q %v", line, err)
	}
	if _, err := workspaces.Release(t.Context(), record.Handle); err == nil {
		t.Fatal("live supervisor lost its use lock")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	// The OS closes the pipe on SIGKILL. The worker cancels and drops its
	// inherited use lock even though the host cannot run any deferred cleanup.
	wait(t, func() bool { _, err := workspaces.Release(t.Context(), record.Handle); return err == nil })
	reopened, err := hostexec.New(directory, cfg.WorkerBinary, "127.0.0.1", workspaces, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	status, err := reopened.Inspect(record.Handle, false)
	if err != nil || status.State != "interrupted" {
		t.Fatalf("recovery: %+v %v", status, err)
	}
}

func TestLostRemotePrepareResponseDoesNotClaimCleanup(t *testing.T) {
	cfg, _ := setup(t, "exit 0")
	serverEndpoint, server := serveHost(t, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/info":
			_ = json.NewEncoder(w).Encode(hostservice.Info{Version: hostservice.InfoVersion, CuencaRevision: buildinfo.Revision(), SourceFormat: cfg.Spec.Source.Format, Toolchains: buildcontext.ToolchainTable{"test/lean:v1": {CacheKey: cfg.Spec.
				CacheKey, SHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",

				Directory: filepath.Dir(cfg.Spec.ToolchainRoot),
			}},
			})
		case r.Method == "PUT":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == "POST":
			http.Error(w, "prepare response unavailable", http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cfg.RemoteWorkers = []hostservice.Endpoint{serverEndpoint}
	cfg.CoordinatorHost = "127.0.0.1"
	r, err := Run(t.Context(), cfg)
	if err == nil || r.Cleanup || len(r.Handles) != 2 || len(r.WorkerHosts) != 1 {
		t.Fatalf("lost remote mutation reported as clean: %+v %v", r, err)
	}
}
