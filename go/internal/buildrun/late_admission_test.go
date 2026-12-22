package buildrun

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/hostexec"
	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

// gated holds a host's preparation until the test opens the gate, and
// reports when the preparation has begun.
func gated(entered chan<- string, name string, gate <-chan struct{}) func(workspace.Materialize) workspace.Materialize {
	return func(next workspace.Materialize) workspace.Materialize {
		return func(ctx context.Context, s workspace.Spec, d string) (buildcontext.Description, error) {
			entered <- name
			select {
			case <-ctx.Done():
				return buildcontext.Description{}, ctx.Err()
			case <-gate:
				return next(ctx, s, d)
			}
		}
	}
}

// admissionList is a late-worker list that the test grows.
type admissionList struct {
	mu   sync.Mutex
	list []LateWorker
}

func (a *admissionList) set(list ...LateWorker) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.list = list
}

func (a *admissionList) read() ([]LateWorker, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.list), nil
}

func building(t *testing.T, dir string) {
	t.Helper()
	wait(t, func() bool {
		b, _ := os.ReadFile(filepath.Join(dir, "result.json"))
		var r Result
		_ = json.Unmarshal(b, &r)
		return r.State == "building"
	})
}

// Two late workers with different slots prepare at the same time, while an
// initial worker still prepares, and join the build with their own slots.
func TestLateWorkersPrepareAtTheSameTimeWithTheirOwnSlots(t *testing.T) {
	dir := t.TempDir()
	marker, finish := filepath.Join(dir, "coordinator"), filepath.Join(dir, "finish")
	cfg := asyncCacheConfig(t, stubRecord(marker)+`; while [ ! -f '`+finish+`' ]; do sleep 0.02; done`)
	// The build has a project, so its head asks for a template. No worker
	// does, an initial one or a late one: a host refuses such a workspace.
	cfg.Spec.TemplateProject = "demo"
	entered := make(chan string, 8)
	gates := map[string]chan struct{}{"initial": make(chan struct{}), "late-3": make(chan struct{}), "late-5": make(chan struct{})}
	hosts := map[string]*workspace.Local{}
	endpoints := map[string]hostservice.Endpoint{}
	for name, slots := range map[string]int{"initial": 1, "late-3": 3, "late-5": 5} {
		root := t.TempDir()
		// The initial worker knows late-5 but missed the addition of late-3.
		if name == "initial" {
			file(t, filepath.Join(root, "topology.json"), `{"complete":true,"revision":2,"sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`)
		}
		endpoint, _, _, host := remoteFixtureIn(t, root, cfg, time.Minute, hostexec.Limits{Workers: 1, Slots: slots}, gated(entered, name, gates[name]))
		endpoint.TracksTopology = name == "initial"
		endpoint.PeerSince = map[string]int64{"initial": 1, "late-3": 3, "late-5": 2}[name]
		endpoints[name], hosts[name] = endpoint, host
	}
	cfg.RemoteWorkers, cfg.Slots = []hostservice.Endpoint{endpoints["initial"]}, 1
	var admission admissionList
	cfg.Admission, cfg.MaxLateWorkers, cfg.MaxLateSlots = admission.read, 2, 8
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	done := make(chan asyncOutcome, 1)
	go func() { r, e := Run(ctx, cfg); done <- asyncOutcome{r, e} }()
	if got := <-entered; got != "initial" {
		t.Fatal(got)
	}
	// Lake runs before any worker is ready.
	building(t, cfg.Directory)
	admission.set(LateWorker{endpoints["late-3"], 3}, LateWorker{endpoints["late-5"], 5})
	began := map[string]bool{}
	for len(began) < 2 {
		select {
		case name := <-entered:
			began[name] = true
		case <-time.After(15 * time.Second):
			t.Fatalf("late preparations did not run at the same time: %v", began)
		}
	}
	close(gates["late-5"])
	close(gates["late-3"])
	conn, _ := dialAsStub(t, marker)
	client := pb.NewCoordinatorServiceClient(conn)
	var registered *pb.StatusResp
	wait(t, func() bool {
		registered, _ = client.Status(ctx, &pb.StatusReq{})
		return len(registered.GetWorkers()) == 2
	})
	var capacities []int32
	for _, w := range registered.Workers {
		capacities = append(capacities, w.Capacity)
	}
	slices.Sort(capacities)
	if !slices.Equal(capacities, []int32{3, 5}) {
		t.Fatalf("late workers registered with %v slots", capacities)
	}
	// The initial worker is still preparing; it joins too.
	close(gates["initial"])
	wait(t, func() bool {
		registered, _ = client.Status(ctx, &pb.StatusReq{})
		return len(registered.GetWorkers()) == 3
	})
	ids := map[string]int32{}
	for _, w := range registered.Workers {
		ids[w.ParticipantId] = w.Id
		if _, err := client.Announce(ctx, &pb.AnnounceReq{WorkerId: w.Id, AttemptId: cfg.Spec.AttemptID, Paths: []string{"common"}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, destination := range []string{"worker-1", "worker-2"} {
		loc, err := client.Locate(ctx, &pb.LocateReq{AttemptId: cfg.Spec.AttemptID, Paths: []string{"common"}, ExcludeWorkerId: ids[destination]})
		if err != nil {
			t.Fatal(err)
		}
		if got := loc.PeersByPath["common"].GetPeers(); len(got) != 1 || got[0].WorkerId != ids["worker-3"] {
			t.Fatalf("%s should see only worker-3: %v", destination, got)
		}
	}
	file(t, finish, "done")
	got := <-done
	if got.err != nil || got.result.State != "succeeded" || !got.result.Cleanup || len(got.result.Handles) != 4 || len(got.result.WorkerHosts) != 3 {
		t.Fatalf("build: %+v %v", got.result, got.err)
	}
	for i, name := range []string{"initial", "late-3", "late-5"} {
		if got.result.WorkerHosts[i] != endpoints[name].URL {
			t.Fatalf("worker hosts out of admission order: %v", got.result.WorkerHosts)
		}
		r, e := hosts[name].Inspect(t.Context(), got.result.Handles[i+1])
		if e != nil || r.State != "released" {
			t.Fatalf("%s: %+v %v", name, r, e)
		}
	}
}

// A late worker that still prepares when Lake ends is cancelled; the build
// keeps the build's outcome and releases what the preparation made.
func TestLatePreparationThatOutlivesTheBuildIsReleased(t *testing.T) {
	dir := t.TempDir()
	finish := filepath.Join(dir, "finish")
	cfg := asyncCacheConfig(t, `while [ ! -f '`+finish+`' ]; do sleep 0.02; done`)
	initial, _, _, _ := remoteFixture(t, cfg, time.Minute)
	entered := make(chan string, 2)
	late, _, manager, host := remoteFixture(t, cfg, time.Minute, gated(entered, "late", make(chan struct{})))
	cfg.RemoteWorkers, cfg.Slots = []hostservice.Endpoint{initial}, 1
	var admission admissionList
	cfg.Admission, cfg.MaxLateWorkers, cfg.MaxLateSlots = admission.read, 1, 2
	done := make(chan asyncOutcome, 1)
	go func() { r, e := Run(t.Context(), cfg); done <- asyncOutcome{r, e} }()
	building(t, cfg.Directory)
	admission.set(LateWorker{late, 2})
	select {
	case <-entered:
	case <-time.After(15 * time.Second):
		t.Fatal("late preparation did not begin")
	}
	file(t, finish, "done")
	got := <-done
	if got.err != nil || got.result.State != "succeeded" || !got.result.Cleanup || len(got.result.Handles) != 3 {
		t.Fatalf("build: %+v %v", got.result, got.err)
	}
	r, e := host.Inspect(t.Context(), got.result.Handles[2])
	if e != nil || r.State != "released" || len(manager.Active()) != 0 {
		t.Fatalf("late worker leaked: %+v %v", r, e)
	}
}

// A late host whose endpoint is not valid holds back the hosts after it:
// each late host keeps the participant number of its place in the list, so
// the handles stay in the controller's order of reservation.
func TestLateHostWithAnInvalidEndpointKeepsItsPlace(t *testing.T) {
	dir := t.TempDir()
	marker, finish := filepath.Join(dir, "coordinator"), filepath.Join(dir, "finish")
	cfg := asyncCacheConfig(t, stubRecord(marker)+`; while [ ! -f '`+finish+`' ]; do sleep 0.02; done`)
	initial, _, _, _ := remoteFixture(t, cfg, time.Minute)
	first, _, _, firstHost := remoteFixture(t, cfg, time.Minute)
	second, _, _, secondHost := remoteFixture(t, cfg, time.Minute)
	incomplete := first
	incomplete.URL = "http://" + strings.TrimPrefix(first.URL, "https://")
	cfg.RemoteWorkers, cfg.Slots = []hostservice.Endpoint{initial}, 1
	var admission admissionList
	admission.set(LateWorker{incomplete, 1}, LateWorker{second, 2})
	cfg.Admission, cfg.MaxLateWorkers, cfg.MaxLateSlots = admission.read, 2, 3
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	done := make(chan asyncOutcome, 1)
	go func() { r, e := Run(ctx, cfg); done <- asyncOutcome{r, e} }()
	wait(t, func() bool {
		b, _ := os.ReadFile(filepath.Join(cfg.Directory, "build.log"))
		return strings.Count(string(b), "builder admission waits: host="+incomplete.URL) >= 2
	})
	b, _ := os.ReadFile(filepath.Join(cfg.Directory, "result.json"))
	var r Result
	if err := json.Unmarshal(b, &r); err != nil || len(r.Handles) != 2 {
		t.Fatalf("a host after the waiting one was admitted: %+v %v", r, err)
	}
	admission.set(LateWorker{first, 1}, LateWorker{second, 2})
	conn, _ := dialAsStub(t, marker)
	client := pb.NewCoordinatorServiceClient(conn)
	wait(t, func() bool {
		registered, _ := client.Status(ctx, &pb.StatusReq{})
		return len(registered.GetWorkers()) == 3
	})
	file(t, finish, "done")
	got := <-done
	if got.err != nil || got.result.State != "succeeded" || !got.result.Cleanup || len(got.result.Handles) != 4 {
		t.Fatalf("build: %+v %v", got.result, got.err)
	}
	if !slices.Equal(got.result.WorkerHosts, []string{initial.URL, first.URL, second.URL}) {
		t.Fatalf("worker hosts out of order: %v", got.result.WorkerHosts)
	}
	for i, host := range map[int]*workspace.Local{2: firstHost, 3: secondHost} {
		want := workspace.Spec{AttemptID: cfg.Spec.AttemptID, ParticipantID: workspace.WorkerParticipant(i)}.Handle()
		if got.result.Handles[i] != want {
			t.Fatalf("handle %d is %s, want %s", i, got.result.Handles[i], want)
		}
		record, e := host.Inspect(t.Context(), want)
		if e != nil || record.State != "released" {
			t.Fatalf("worker-%d: %+v %v", i, record, e)
		}
	}
}

// A list over the frozen ceilings, or one that changes an admitted worker,
// adds nothing and does not stop the build.
func TestAdmissionStaysWithinTheCeilings(t *testing.T) {
	a := LateWorker{hostservice.Endpoint{URL: "http://a"}, 3}
	b := LateWorker{hostservice.Endpoint{URL: "http://b"}, 5}
	initial := []hostservice.Endpoint{{URL: "http://initial"}}
	var list admissionList
	cfg := Config{Admission: list.read, MaxLateWorkers: 2, MaxLateSlots: 8}
	for _, bad := range [][]LateWorker{
		{a, b, {hostservice.Endpoint{URL: "http://c"}, 1}}, // three workers
		{{a.Endpoint, 4}, b}, // nine slots
		{{hostservice.Endpoint{URL: "http://initial"}, 1}}, // an initial host
		{a, a},
		{{a.Endpoint, 0}},
	} {
		list.set(bad...)
		if _, err := nextAdmissions(cfg, initial, nil); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
	list.set(a, b)
	if next, err := nextAdmissions(cfg, initial, []LateWorker{a}); err != nil || len(next) != 1 || next[0] != b {
		t.Fatal(next, err)
	}
	if _, err := nextAdmissions(cfg, initial, []LateWorker{{a.Endpoint, 2}}); err == nil {
		t.Fatal("accepted changed slots of an admitted worker")
	}
}

// A build with workers on demand starts with the head worker alone. Its
// remote worker prepares only once a job waits for a slot, and then serves
// that job.
func TestWorkersOnDemandPrepareWhenJobsWait(t *testing.T) {
	dir := t.TempDir()
	marker, finish := filepath.Join(dir, "coordinator"), filepath.Join(dir, "finish")
	cfg := asyncCacheConfig(t, stubRecord(marker)+`; while [ ! -f '`+finish+`' ]; do sleep 0.02; done`)
	entered, open := make(chan string, 2), make(chan struct{})
	close(open)
	endpoint, _, _, host := remoteFixture(t, cfg, time.Minute, gated(entered, "remote", open))
	cfg.RemoteWorkers, cfg.Workers, cfg.HeadWorkerSlots, cfg.WorkersOnDemand = []hostservice.Endpoint{endpoint}, 1, 1, true
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	done := make(chan asyncOutcome, 1)
	go func() { r, e := Run(ctx, cfg); done <- asyncOutcome{r, e} }()
	conn, _ := dialAsStub(t, marker)
	client := pb.NewCoordinatorServiceClient(conn)
	first, err := client.Assign(ctx, &pb.AssignReq{AttemptId: cfg.Spec.AttemptID})
	if err != nil {
		t.Fatal(err)
	}
	// The head worker serves one job; no remote worker prepares.
	select {
	case <-entered:
		t.Fatal("the remote worker prepared without demand")
	case <-time.After(5 * time.Second):
	}
	second := make(chan *pb.AssignResp, 1)
	go func() {
		if r, e := client.Assign(ctx, &pb.AssignReq{AttemptId: cfg.Spec.AttemptID}); e == nil {
			second <- r
		}
	}()
	select {
	case <-entered:
	case <-time.After(20 * time.Second):
		t.Fatal("a waiting job did not start the remote worker")
	}
	var assignment *pb.AssignResp
	select {
	case assignment = <-second:
	case <-time.After(30 * time.Second):
		t.Fatal("the remote worker did not serve the waiting job")
	}
	if assignment.WorkerId == first.WorkerId {
		t.Fatal("the waiting job went to the head worker")
	}
	for _, a := range []*pb.AssignResp{first, assignment} {
		if _, e := client.Release(ctx, &pb.ReleaseReq{AttemptId: cfg.Spec.AttemptID, WorkerId: a.WorkerId, AssignmentId: a.AssignmentId}); e != nil {
			t.Fatal(e)
		}
	}
	file(t, finish, "done")
	got := <-done
	if got.err != nil || got.result.State != "succeeded" || !got.result.Cleanup {
		t.Fatalf("build: %+v %v", got.result, got.err)
	}
	if r, e := host.Inspect(t.Context(), got.result.Handles[1]); e != nil || r.State != "released" {
		t.Fatalf("remote workspace: %+v %v", r, e)
	}
}
