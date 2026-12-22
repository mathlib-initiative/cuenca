package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
	"github.com/mathlib-initiative/cuenca/go/internal/diaglog"
	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	"github.com/mathlib-initiative/cuenca/go/internal/identity"
	"github.com/mathlib-initiative/cuenca/go/internal/preparation"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

const (
	envA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	envB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	pin  = "leanprover/lean4:v4.36.0-rc2"
	// commitA is the commit of the test requests.
	commitA = "0123456789abcdef0123456789abcdef01234567"
)

// sourceA is the digest of commitA's prepared source on the fake machines.
var sourceA = sourceOf(commitA)

// sourceOf is the fake digest of a commit's prepared source.
func sourceOf(commit string) string {
	sum := sha256.Sum256([]byte("source of " + commit))
	return hex.EncodeToString(sum[:])
}

// sourceReleased reports whether a machine released the request's first
// preparation, and with it the source reference.
func (h *harness) sourceReleased(request string) bool {
	for _, m := range h.m {
		m.mu.Lock()
		released := m.prepReleased[request+"-p1"]
		m.mu.Unlock()
		if released {
			return true
		}
	}
	return false
}

// fake is a machine whose attempts end when the test says so.
type fake struct {
	mu   sync.Mutex
	name string
	// instance is the installation identity (outboxMachine).
	instance string
	// prepReleaseError fails every preparation release; prepReleaseCalls
	// and prepCancels count the release and cancel calls.
	prepReleaseError error
	prepReleaseCalls int
	prepCancels      int
	status           MachineStatus
	unreachable      bool
	// startError is returned by the next starts; startsAnyway says whether
	// the machine runs the attempt all the same (a lost answer).
	startError   error
	startsAnyway bool
	// sourceError fails the next source checks; sourceLost says that the
	// machine does not hold the prepared source.
	sourceError error
	sourceLost  bool
	staged      int
	// preparations are the machine's preparations; prepareHold keeps new
	// ones running, and prepareResult is the result of the next ones.
	preparations  map[string]preparation.Status
	prepareHold   bool
	prepareResult *preparation.Result
	prepareError  error
	prepReleased  map[string]bool
	specs         map[string]AttemptSpec
	results       map[string]json.RawMessage // an entry means the attempt ended
	starts        map[string]int
	cancelled     map[string]bool
	released      map[string]bool
	// sealed names the attempts whose release asked for a template, and
	// seal is the outcome that the machine answers.
	sealed map[string]bool
	seal   TemplateSeal
	// deletedSessions counts the deletions of each session's state.
	deletedSessions map[string]int
	stopsOnCancel   bool
	// cancelError fails the next cancels, and inspectError the next
	// inspections.
	cancelError  error
	inspectError error
	// releaseError fails every release while it is set.
	releaseError error
	// logError fails the next copies of the build log.
	logError          error
	cacheError        error
	cacheKindErrors   map[string]error
	retainedWorkspace *workspace.Record
	// blockInspect and blockCancel make the next inspections and cancels
	// wait until their context ends. A call on a context that has ended
	// fails, as a call over the network does.
	blockInspect, blockCancel bool
	// onCancel, when set, is called at each call of Cancel, and onStage at
	// each source check.
	onCancel func(name string)
	onStage  func()
	// outboxes records the abandoned-outbox releases; outboxError fails them.
	outboxes    []OutboxRelease
	outboxError error
	// uploads are the source objects that the controller stored here;
	// notHeld are objects that the machine lacks until their upload.
	uploads map[string][]byte
	notHeld map[string]bool
	// runtimeLogBytes, when set, is the size of each runtime log archive.
	runtimeLogBytes int
}

func machine(name, environment string) *fake {
	headSlots := 1
	return &fake{name: name, status: MachineStatus{Toolchains: fixtureToolchains(environment), SourceFormat: "git-recipe-v2", MaxRunningAttempts: 2, HeadWorkerSlots: &headSlots, MaxWorkers: 2, MaxSlots: 16, MaxPreparations: 2, Head: true},
		specs: map[string]AttemptSpec{}, results: map[string]json.RawMessage{}, starts: map[string]int{}, cancelled: map[string]bool{}, released: map[string]bool{}, sealed: map[string]bool{}, stopsOnCancel: true,
		preparations: map[string]preparation.Status{}, prepReleased: map[string]bool{}}
}

var errDown = errors.New("machine not reached")

func (f *fake) Name() string { return f.name }

func (f *fake) InstanceID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.instance
}

func (f *fake) Status(context.Context) (MachineStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unreachable {
		return MachineStatus{}, errDown
	}
	s := f.status
	for name := range f.specs {
		if _, ended := f.results[name]; !ended {
			s.Attempts++
		}
	}
	for _, p := range f.preparations {
		if p.State != preparation.StateEnded {
			s.Preparations++
		}
	}
	return s, nil
}

func (f *fake) HasSource(_ context.Context, digest string) (bool, error) {
	f.mu.Lock()
	_, uploaded := f.uploads[digest]
	f.mu.Unlock()
	if uploaded {
		return true, nil
	}
	f.mu.Lock()
	onStage := f.onStage
	f.mu.Unlock()
	if onStage != nil {
		onStage()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.staged++
	if f.unreachable {
		return false, errDown
	}
	if f.sourceError != nil {
		return false, f.sourceError
	}
	return !f.sourceLost && !f.notHeld[digest], nil
}

func (f *fake) UploadSource(_ context.Context, digest, path string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unreachable {
		return errDown
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if f.uploads == nil {
		f.uploads = map[string][]byte{}
	}
	f.uploads[digest] = b
	return nil
}

func (f *fake) Prepare(_ context.Context, spec preparation.Spec) (preparation.Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unreachable {
		return preparation.Status{}, errDown
	}
	if f.prepareError != nil {
		return preparation.Status{}, f.prepareError
	}
	if status, ok := f.preparations[spec.Name]; ok {
		return status, nil
	}
	if _, ok := f.uploads[spec.Patch]; spec.Patch != "" && !ok {
		return preparation.Status{}, errors.New("the patch object is not on this host")
	}
	status := preparation.Status{Name: spec.Name, State: preparation.StateRunning}
	if !f.prepareHold {
		result := preparation.Result{State: preparation.Succeeded, Toolchain: pin, ToolchainSHA256: fixtureToolchains(envA)[pin].SHA256, SourceSHA256: sourceOf(spec.Commit + spec.Patch), SourceBytes: 100}
		if f.prepareResult != nil {
			result = *f.prepareResult
		}
		status.State, status.Result = preparation.StateEnded, &result
	}
	f.preparations[spec.Name] = status
	f.sourceLost = false
	return status, nil
}

func (f *fake) Preparation(_ context.Context, name string) (preparation.Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unreachable {
		return preparation.Status{}, errDown
	}
	status, ok := f.preparations[name]
	if !ok {
		return status, os.ErrNotExist
	}
	return status, nil
}

func (f *fake) CancelPreparation(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prepCancels++
	status, ok := f.preparations[name]
	if !ok {
		return os.ErrNotExist
	}
	if status.State != preparation.StateEnded {
		f.preparations[name] = preparation.Status{Name: name, State: preparation.StateEnded, Result: &preparation.Result{State: preparation.Cancelled}}
	}
	return nil
}

func (f *fake) PreparationLog(_ context.Context, name string, w io.Writer) error {
	_, err := io.WriteString(w, "preparation log of "+name+"\n")
	return err
}

func (f *fake) ReleasePreparation(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prepReleaseCalls++
	if f.unreachable {
		return errDown
	}
	if f.prepReleaseError != nil {
		return f.prepReleaseError
	}
	if status, ok := f.preparations[name]; ok && status.State != preparation.StateEnded {
		// The host answers 409 while a preparation runs.
		return &hostservice.StatusError{Code: 409, Text: "the preparation has not ended"}
	}
	delete(f.preparations, name)
	f.prepReleased[name] = true
	return nil
}

func (f *fake) ReleaseOutbox(_ context.Context, attempt string, release OutboxRelease) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unreachable {
		return false, errDown
	}
	if attempt != release.Attempt {
		return false, fmt.Errorf("attempt %s with the mark of %s", attempt, release.Attempt)
	}
	f.outboxes = append(f.outboxes, release)
	return f.outboxError == nil, f.outboxError
}

// finishPreparation ends a held preparation with a result.
func (f *fake) finishPreparation(name string, result preparation.Result) {
	f.set(func(f *fake) {
		f.preparations[name] = preparation.Status{Name: name, State: preparation.StateEnded, Result: &result}
	})
}

func (f *fake) Start(_ context.Context, spec AttemptSpec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unreachable {
		return errDown
	}
	f.starts[spec.Name]++
	if f.startError != nil {
		if f.startsAnyway {
			f.specs[spec.Name] = spec
		}
		return f.startError
	}
	if old, ok := f.specs[spec.Name]; ok && fmt.Sprint(old) != fmt.Sprint(spec) {
		return fmt.Errorf("%w: the name is in use with other content", ErrStartRefused)
	}
	f.specs[spec.Name] = spec
	return nil
}

// wait blocks until ctx ends when block is set, and returns the error of an
// ended context.
func (f *fake) wait(ctx context.Context, block *bool) error {
	f.mu.Lock()
	blocks := *block
	f.mu.Unlock()
	if blocks {
		<-ctx.Done()
	}
	return ctx.Err()
}

func (f *fake) Inspect(ctx context.Context, name string) (AttemptStatus, error) {
	if err := f.wait(ctx, &f.blockInspect); err != nil {
		return AttemptStatus{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unreachable {
		return AttemptStatus{}, errDown
	}
	if f.inspectError != nil {
		return AttemptStatus{}, f.inspectError
	}
	if _, ok := f.specs[name]; !ok {
		return AttemptStatus{}, os.ErrNotExist
	}
	result, ended := f.results[name]
	return AttemptStatus{Ended: ended, Result: result}, nil
}

func (f *fake) Cancel(ctx context.Context, name string) error {
	f.mu.Lock()
	onCancel := f.onCancel
	f.mu.Unlock()
	if onCancel != nil {
		onCancel(name)
	}
	if err := f.wait(ctx, &f.blockCancel); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unreachable {
		return errDown
	}
	if f.cancelError != nil {
		return f.cancelError
	}
	if _, ok := f.specs[name]; !ok {
		return os.ErrNotExist
	}
	f.cancelled[name] = true
	if _, ended := f.results[name]; !ended && f.stopsOnCancel {
		f.results[name] = result(name, "cancelled", "", "")
	}
	return nil
}

func (f *fake) Log(_ context.Context, name string, w io.Writer) (diaglog.Segments, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unreachable {
		return nil, errDown
	}
	if f.logError != nil {
		return nil, f.logError
	}
	_, err := io.WriteString(w, "log of "+name+"\n")
	return nil, err
}

func (f *fake) LogRange(_ context.Context, name string, from int64) (io.ReadCloser, int64, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unreachable {
		return nil, 0, 0, errDown
	}
	text := "log of " + name + "\n"
	start := min(from, int64(len(text)))
	return io.NopCloser(strings.NewReader(text[start:])), from, int64(len(text)), nil
}

func (f *fake) RuntimeLogs(_ context.Context, name string, w io.Writer) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unreachable {
		return errDown
	}
	if f.runtimeLogBytes > 0 {
		_, err := w.Write(make([]byte, f.runtimeLogBytes))
		return err
	}
	_, err := io.WriteString(w, "logs of the build "+name+"\n")
	return err
}

func (f *fake) Release(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unreachable {
		return errDown
	}
	if f.releaseError != nil {
		return f.releaseError
	}
	f.released[name] = true
	return nil
}

func (f *fake) ReleaseSealed(ctx context.Context, name string) (TemplateSeal, error) {
	err := f.Release(ctx, name)
	if err == nil {
		f.set(func(f *fake) { f.sealed[name] = true })
	}
	return f.seal, err
}

func (f *fake) set(change func(*fake)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

// end makes the attempt end on the machine with a build result.
func (f *fake) end(name, state, failure, reason string) {
	f.set(func(f *fake) { f.results[name] = result(name, state, failure, reason) })
}

func result(build, state, failure, reason string) json.RawMessage {
	b, _ := json.Marshal(buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: build, State: state, Failure: failure, Reason: reason, Cleanup: true, Error: map[bool]string{true: "", false: "build error"}[failure == ""]})
	return b
}

type harness struct {
	t     *testing.T
	root  string
	c     *Controller
	store *Store
	now   time.Time
	agent identity.Caller
	m     map[string]*fake
}

func config() Config {
	// A reserve of one byte keeps the tests independent of the free space
	// of the test machine.
	return Config{Toolchains: fixtureToolchains(envA), Projects: map[string]Project{"tauceti": {SourceFormat: "git-recipe-v2", DeadlineSeconds: 600}}, Priorities: map[string]int{"agent": 3}, ReserveBytes: 1}
}

// caller is a static-token caller of the principal name with the projects.
func caller(name string, projects ...string) identity.Caller {
	return identity.Caller{Kind: identity.KindToken, Principal: name, Owner: name, Projects: projects}
}

func start(t *testing.T, cfg Config, machines ...*fake) *harness {
	t.Helper()
	h := &harness{t: t, root: t.TempDir(), now: time.Unix(1_800_000_000, 0), m: map[string]*fake{}, agent: caller("agent", "tauceti")}
	for _, m := range machines {
		h.m[m.name] = m
	}
	h.open(cfg)
	return h
}

// open starts a controller on the harness's store, as after a restart.
func (h *harness) open(cfg Config) {
	h.t.Helper()
	if h.store != nil {
		h.store.Close()
	}
	store, err := OpenStore(h.root)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { store.Close() })
	var machines []Machine
	for _, m := range h.m {
		machines = append(machines, m)
	}
	c, err := New(store, cfg, machines, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	c.Now = func() time.Time { return h.now }
	store.Now = c.Now
	h.c, h.store = c, store
}

// workers sets the worker hosts that the project's attempts ask for.
func (h *harness) workers(n int) {
	p := h.c.config.Projects["tauceti"]
	p.MaxRemoteWorkers = n
	h.c.config.Projects["tauceti"] = p
}

func (h *harness) request(name string) Request {
	return Request{RequestID: name, Project: "tauceti", Commit: commitA, Targets: []string{"TauCeti"}}
}

func (h *harness) submit(r Request) Record {
	h.t.Helper()
	record, _, err := h.c.Submit(h.agent, r)
	if err != nil {
		h.t.Fatal(err)
	}
	return record
}

func (h *harness) step() {
	h.t.Helper()
	if err := h.c.Step(h.t.Context()); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) get(name string) *Record {
	h.t.Helper()
	record, err := h.c.Get(h.agent, name)
	if err != nil {
		h.t.Fatal(err)
	}
	return &record
}

func (h *harness) pendingReleases() map[string]string {
	h.t.Helper()
	list, err := h.store.PendingReleases()
	if err != nil {
		h.t.Fatal(err)
	}
	pending := map[string]string{}
	for _, p := range list {
		if pending[p.Attempt] != "" {
			pending[p.Attempt] += ","
		}
		pending[p.Attempt] += p.Machine
	}
	return pending
}

func TestRequestRunsOnceAndItsResultFilesAreStoredBeforeItEnds(t *testing.T) {
	m1 := machine("m1", envA)
	h := start(t, config(), m1)
	h.submit(h.request("r1"))
	h.step()
	record := h.get("r1")
	a := record.Current()
	if record.State != StateRunning || a == nil || a.Name != "r1-a1" || a.Machine != "m1" || !a.Confirmed || a.CacheKey != envA || a.DeadlineSeconds != 600 {
		t.Fatalf("after the first step: %+v", record)
	}
	spec := m1.specs["r1-a1"]
	// The machine selects its native cache profile by the request's project.
	if spec.Project == "" || spec.Project != record.Request.Project {
		t.Fatalf("the attempt names project %q, the request %q", spec.Project, record.Request.Project)
	}
	if spec.SourceFormat != "git-recipe-v2" || spec.SourceSHA256 != sourceA || spec.Publish || fmt.Sprint(spec.LakeArguments) != "[TauCeti]" || len(spec.Workers) != 0 {
		t.Fatalf("spec: %+v", spec)
	}
	// Steps while the attempt runs change nothing and start nothing.
	h.step()
	h.step()
	if m1.starts["r1-a1"] != 1 || len(h.get("r1").Attempts) != 1 {
		t.Fatalf("the attempt was started again: %v", m1.starts)
	}
	m1.end("r1-a1", "succeeded", "", "")
	h.step()
	record = h.get("r1")
	if record.State != StateSucceeded || record.Ended.IsZero() || record.Attempts[0].Outcome != "succeeded" || record.Retryable || len(h.pendingReleases()) != 0 {
		t.Fatalf("at the end: %+v", record)
	}
	var log bytes.Buffer
	if err := h.c.Log(h.agent, "r1", &log); err != nil || log.String() != "log of r1-a1\n" {
		t.Fatalf("log: %q %v", log.String(), err)
	}
	dir, _ := h.store.ResultDir("r1", 1)
	if b, err := os.ReadFile(filepath.Join(dir, "result.json")); err != nil || !strings.Contains(string(b), `"attempt_id":"r1-a1"`) {
		t.Fatalf("stored result: %s %v", b, err)
	}
	if active, _, _ := h.store.Active(); len(active) != 0 {
		t.Fatalf("an ended request is active: %+v", active)
	}
}

func TestPlacementByEnvironmentLoadAndPriority(t *testing.T) {
	other := machine("m0", envB) // another build environment
	small := machine("m2", envA)
	third := machine("m3", envA)
	fourth := machine("m4", envA)
	cfg := config()
	cfg.Priorities = map[string]int{"low": 1, "urgent": 5, "wide": 3}
	h := start(t, cfg, other, small, third, fourth)
	for _, name := range []string{"low", "wide", "urgent"} {
		if _, _, err := h.c.Submit(caller(name, "tauceti"), h.request(name)); err != nil {
			t.Fatal(err)
		}
	}
	h.step()
	// Each request prepares on the least busy machine with the environment,
	// in the order of arrival, and builds where its source is.
	for name, want := range map[string]string{"low": "m2", "wide": "m3", "urgent": "m4"} {
		record, err := h.store.Load(name)
		if a := record.Current(); err != nil || a == nil || a.Machine != want || record.Source == nil || record.Source.Machine != want || record.Priority != cfg.Priorities[name] {
			t.Fatalf("%s: %+v %v", name, record, err)
		}
	}
	if len(other.specs) != 0 || len(other.preparations) != 0 {
		t.Fatalf("a machine of another environment got work: %v %v", other.specs, other.preparations)
	}
}

// Prepared requests wait for a place in the order of their class, then of
// their arrival. Their preparations take no build place.
func TestPreparedRequestsArePlacedByPriority(t *testing.T) {
	m1 := machine("m1", envA)
	m1.status.MaxRunningAttempts = 1
	cfg := config()
	cfg.Priorities = map[string]int{"low": 1, "urgent": 5}
	h := start(t, cfg, m1)
	for _, name := range []string{"low", "urgent"} {
		if _, _, err := h.c.Submit(caller(name, "tauceti"), h.request(name)); err != nil {
			t.Fatal(err)
		}
	}
	h.step()
	urgent, _ := h.store.Load("urgent")
	low, _ := h.store.Load("low")
	if urgent.Current() == nil || low.Current() != nil || low.Source == nil || low.State != StateQueued {
		t.Fatalf("urgent %+v\nlow %+v", urgent, low)
	}
	m1.end("urgent-a1", "succeeded", "", "")
	h.step()
	if low, _ = h.store.Load("low"); low.Current() == nil || low.Current().Machine != "m1" {
		t.Fatalf("low after urgent: %+v", low)
	}
}

func TestMachineShortOfFreeSpaceTakesNoAttempt(t *testing.T) {
	m1 := machine("m1", envA)
	m1.status.FreeBytes, m1.status.MinFreeBytes = 10<<30, 20<<30
	h := start(t, config(), m1)
	h.submit(h.request("r"))
	h.step()
	if got := h.get("r"); got.State != StateQueued || len(got.Attempts) != 0 || len(m1.specs) != 0 {
		t.Fatalf("placed on a machine short of free space: %+v", got)
	}
	if view, err := h.c.Overview(); err != nil || view.Machines[0].FreeBytes != 10<<30 || view.Machines[0].MinFreeBytes != 20<<30 {
		t.Fatalf("%+v %v", view, err)
	}
	m1.set(func(f *fake) { f.status.FreeBytes = 30 << 30 })
	h.step()
	if got := h.get("r"); got.State != StateRunning || got.Current() == nil || got.Current().Machine != "m1" {
		t.Fatalf("%+v", got)
	}
}

func TestFailuresEndTheRequestOrGetOneMoreAttempt(t *testing.T) {
	for _, tc := range []struct {
		failure, reason string
		again           bool
	}{
		{buildrun.FailureBuild, "", false},
		{buildrun.FailureOutputs, "", false},
		{buildrun.FailureInfrastructure, buildrun.ReasonLost, true},
		{buildrun.FailureInfrastructure, buildrun.ReasonExecutor, true},
		{buildrun.FailureInfrastructure, buildrun.ReasonInterrupted, true},
		{buildrun.FailureInfrastructure, buildrun.ReasonSetup, false},
		{buildrun.FailureInfrastructure, buildrun.ReasonKilled, false},
		{buildrun.FailureInfrastructure, buildrun.ReasonDeadline, false},
	} {
		t.Run(tc.failure+"-"+tc.reason, func(t *testing.T) {
			m1, m2 := machine("m1", envA), machine("m2", envA)
			h := start(t, config(), m1, m2)
			h.submit(h.request("r"))
			h.step()
			first := h.get("r").Current().Machine
			h.m[first].end("r-a1", "failed", tc.failure, tc.reason)
			h.step()
			record := h.get("r")
			if !tc.again {
				if record.State != StateFailed || record.Failure != tc.failure || record.Reason != tc.reason || record.Retryable || len(record.Attempts) != 1 {
					t.Fatalf("%+v", record)
				}
				return
			}
			// The second attempt runs on the other machine, under a new name.
			a := record.Current()
			if record.State != StateRunning || a == nil || a.Name != "r-a2" || a.Machine == first {
				t.Fatalf("no second attempt: %+v", record)
			}
			h.m[a.Machine].end("r-a2", "failed", tc.failure, tc.reason)
			h.step()
			record = h.get("r")
			if record.State != StateFailed || record.Failure != buildrun.FailureInfrastructure || record.Reason != tc.reason || !record.Retryable || len(record.Attempts) != 2 {
				t.Fatalf("after the second attempt: %+v", record)
			}
			h.step()
			if len(h.get("r").Attempts) != 2 {
				t.Fatal("a third attempt started")
			}
		})
	}
}

func TestALostAnswerToAStartDoesNotStartASecondAttempt(t *testing.T) {
	m1, m2 := machine("m1", envA), machine("m2", envA)
	h := start(t, config(), m1, m2)
	// The machine starts the attempt and its answer does not arrive.
	m1.set(func(f *fake) { f.startError, f.startsAnyway = errDown, true })
	m2.set(func(f *fake) { f.startError, f.startsAnyway = errDown, true })
	h.submit(h.request("r"))
	h.step()
	record := h.get("r")
	a := record.Current()
	if record.State != StateRunning || a == nil || a.Confirmed {
		t.Fatalf("%+v", record)
	}
	// A controller that starts again here sends the same start, to the same machine.
	h.open(config())
	h.step()
	head := h.m[a.Machine]
	if got := h.get("r"); len(got.Attempts) != 1 || got.Current().Confirmed {
		t.Fatalf("%+v", got)
	}
	head.set(func(f *fake) { f.startError = nil })
	h.step()
	if got := h.get("r"); len(got.Attempts) != 1 || !got.Current().Confirmed {
		t.Fatalf("%+v", got)
	}
	for _, m := range []*fake{m1, m2} {
		if m != head && len(m.specs) != 0 {
			t.Fatalf("the other machine got an attempt: %v", m.specs)
		}
	}
	if len(head.specs) != 1 || head.starts["r-a1"] < 3 {
		t.Fatalf("starts on the head: %v, attempts %v", head.starts, head.specs)
	}
	head.end("r-a1", "succeeded", "", "")
	h.step()
	if h.get("r").State != StateSucceeded {
		t.Fatalf("%+v", h.get("r"))
	}
}

func TestAnUnreachableMachineIsWaitedOutAndItsAttemptCleanedUpLater(t *testing.T) {
	m1, m2 := machine("m1", envA), machine("m2", envA)
	m2.status.Attempts = 1 // m1 is the less loaded
	h := start(t, config(), m1, m2)
	h.submit(h.request("r"))
	h.step()
	if h.get("r").Current().Machine != "m1" {
		t.Fatalf("%+v", h.get("r"))
	}
	m1.set(func(f *fake) { f.unreachable = true })
	// The controller knows nothing about the attempt, and a second attempt
	// could run beside it. The clock is at the deadline of 600 seconds.
	h.now = h.now.Add(10 * time.Minute)
	h.step()
	if got := h.get("r"); len(got.Attempts) != 1 || got.State != StateRunning {
		t.Fatalf("a second attempt started while the first may run: %+v", got)
	}
	// The bound is the deadline plus the call limit (20 seconds) and the
	// grace (120 seconds). After 13 minutes the machine has ended the attempt.
	h.now = h.now.Add(3 * time.Minute)
	h.step()
	got := h.get("r")
	if len(got.Attempts) != 2 || got.Attempts[0].Outcome != OutcomeAbandoned || got.Current() == nil || got.Current().Machine != "m2" {
		t.Fatalf("after the deadline: %+v", got)
	}
	if h.pendingReleases()["r-a1"] != "m1" {
		t.Fatalf("the abandoned attempt is not recorded: %v", h.pendingReleases())
	}
	// The first attempt did run to its end, with a kept result. Only the second one counts.
	m1.set(func(f *fake) { f.unreachable = false; f.results["r-a1"] = result("r-a1", "succeeded", "", "") })
	m2.end("r-a2", "failed", buildrun.FailureBuild, "")
	h.step()
	got = h.get("r")
	if got.State != StateFailed || got.Failure != buildrun.FailureBuild {
		t.Fatalf("the result of a given-up attempt was taken: %+v", got)
	}
	// The machine is back: what the first attempt left is released. It has
	// ended, so it gets no cancel.
	if m1.cancelled["r-a1"] || !m1.released["r-a1"] || len(h.pendingReleases()) != 0 {
		t.Fatalf("pending release: cancelled %v released %v left %v", m1.cancelled, m1.released, h.pendingReleases())
	}
}

func TestMachineThatForgotTheAttemptAndAttemptWithoutAResult(t *testing.T) {
	m1, m2 := machine("m1", envA), machine("m2", envA)
	m2.status.Attempts = 1
	h := start(t, config(), m1, m2)
	h.submit(h.request("r"))
	h.step()
	// The machine was set up again and knows nothing.
	m1.set(func(f *fake) { delete(f.specs, "r-a1") })
	h.step()
	got := h.get("r")
	if len(got.Attempts) != 2 || got.Attempts[0].Outcome != OutcomeAbandoned || !strings.Contains(got.Attempts[0].Error, "does not know") || got.Current().Machine != "m2" {
		t.Fatalf("%+v", got)
	}
	// The second attempt's process was killed: it ended and left no result.
	m2.set(func(f *fake) { f.results["r-a2"] = nil })
	h.step()
	got = h.get("r")
	if got.State != StateFailed || got.Failure != buildrun.FailureInfrastructure || got.Reason != buildrun.ReasonLost || !got.Retryable || !strings.Contains(got.Error, "without a result") {
		t.Fatalf("%+v", got)
	}
	// A result under another attempt name is not this attempt's.
	h.submit(h.request("q"))
	h.step()
	a := h.get("q").Current()
	h.m[a.Machine].set(func(f *fake) { f.results[a.Name] = result("someone-else", "succeeded", "", "") })
	h.step()
	if got := h.get("q"); got.Attempts[0].Outcome != OutcomeAbandoned {
		t.Fatalf("took a result of another build: %+v", got)
	}
}

func TestCancellation(t *testing.T) {
	m1 := machine("m1", envA)
	m1.status.MaxRunningAttempts = 1
	h := start(t, config(), m1)
	h.submit(h.request("runs"))
	h.submit(h.request("waits"))
	h.step()
	// A request that waits ends without an attempt.
	if _, err := h.c.Cancel(h.agent, "waits"); err != nil {
		t.Fatal(err)
	}
	h.step()
	if got := h.get("waits"); got.State != StateCancelled || len(got.Attempts) != 0 {
		t.Fatalf("%+v", got)
	}
	// A request that runs is cancelled on its machine and ends when the machine says so.
	m1.set(func(f *fake) { f.stopsOnCancel = false })
	if _, err := h.c.Cancel(h.agent, "runs"); err != nil {
		t.Fatal(err)
	}
	h.step()
	if got := h.get("runs"); got.State != StateRunning || !m1.cancelled["runs-a1"] {
		t.Fatalf("ended before the machine stopped the attempt: %+v", got)
	}
	m1.end("runs-a1", "cancelled", "", "")
	h.step()
	if got := h.get("runs"); got.State != StateCancelled || len(got.Attempts) != 1 {
		t.Fatalf("%+v", got)
	}
	// A cancellation that arrives after the build's outcome changes nothing.
	h.submit(h.request("late"))
	h.step()
	m1.end("late-a1", "succeeded", "", "")
	if _, err := h.c.Cancel(h.agent, "late"); err != nil {
		t.Fatal(err)
	}
	h.step()
	if got := h.get("late"); got.State != StateSucceeded {
		t.Fatalf("%+v", got)
	}
	// A cancellation between an abandoned attempt and the next one stops the next one.
	m2 := machine("m2", envA)
	h2 := start(t, config(), m2)
	h2.submit(h2.request("r"))
	h2.step()
	m2.end("r-a1", "failed", buildrun.FailureInfrastructure, buildrun.ReasonLost)
	if _, err := h2.c.Cancel(h2.agent, "r"); err != nil {
		t.Fatal(err)
	}
	h2.step()
	h2.step()
	if got := h2.get("r"); got.State != StateCancelled || len(got.Attempts) != 1 {
		t.Fatalf("%+v", got)
	}
	// An attempt that the machine stopped by itself, with no cancellation asked, runs again.
	h2.submit(h2.request("s"))
	h2.step()
	m2.end("s-a1", "cancelled", "", "")
	h2.step()
	if got := h2.get("s"); got.Current() == nil || got.Current().Name != "s-a2" {
		t.Fatalf("%+v", got)
	}
}

func TestAttemptPastItsDeadlineOnAReachableMachine(t *testing.T) {
	m1, m2 := machine("m1", envA), machine("m2", envA)
	m2.status.Attempts = 1
	h := start(t, config(), m1, m2)
	r := h.request("r")
	h.submit(r)
	h.step()
	// The deadline is the project's.
	if got := h.get("r").Current().DeadlineSeconds; got != 600 {
		t.Fatalf("deadline %d", got)
	}
	m1.set(func(f *fake) { f.stopsOnCancel = false })
	h.now = h.now.Add(13 * time.Minute)
	h.step()
	// Past the bound the controller cancels the attempt and waits for its end.
	got := h.get("r")
	if got.State != StateRunning || got.Current() == nil || got.Current().Overdue.IsZero() || !m1.cancelled["r-a1"] || len(h.pendingReleases()) != 0 {
		t.Fatalf("%+v pending releases %v", got, h.pendingReleases())
	}
	// The build has not ended finishAfterCancel later.
	h.now = h.now.Add(finishAfterCancel + time.Second)
	h.step()
	got = h.get("r")
	if got.State != StateFailed || got.Reason != buildrun.ReasonDeadline || len(got.Attempts) != 1 || got.Attempts[0].Outcome != OutcomeAbandoned || h.pendingReleases()["r-a1"] != "m1" {
		t.Fatalf("%+v pending releases %v", got, h.pendingReleases())
	}
	// The attempt still runs; it is released only when it has stopped.
	h.step()
	if m1.released["r-a1"] {
		t.Fatal("released an attempt that runs")
	}
	m1.end("r-a1", "cancelled", "", "")
	h.step()
	if !m1.released["r-a1"] || len(h.pendingReleases()) != 0 {
		t.Fatalf("released %v pending releases %v", m1.released, h.pendingReleases())
	}
}

// A build writes its result after its cleanup. A build that the
// controller cancelled at the attempt's bound gets finishAfterCancel for it.
func TestAttemptPastItsBoundGetsTimeToFinish(t *testing.T) {
	for _, tc := range []struct {
		name, state, failure string
		want                 func(*Record) bool
	}{
		{"succeeded", StateSucceeded, "", func(r *Record) bool { return r.State == StateSucceeded }},
		{"build failure", StateFailed, buildrun.FailureBuild, func(r *Record) bool {
			return r.State == StateFailed && r.Failure == buildrun.FailureBuild
		}},
		{"cancelled by the controller", StateCancelled, "", func(r *Record) bool {
			return r.State == StateFailed && r.Failure == buildrun.FailureInfrastructure && r.Reason == buildrun.ReasonDeadline
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m1, m2 := machine("m1", envA), machine("m2", envA)
			m2.status.Attempts = 1
			m1.stopsOnCancel = false
			h := start(t, config(), m1, m2)
			h.submit(h.request("r"))
			h.step()
			// The controller writes Overdue before the machine gets the cancel.
			cancels := 0
			m1.set(func(f *fake) {
				f.onCancel = func(string) {
					cancels++
					if record, err := h.store.Load("r"); err != nil || record.Attempts[0].Overdue.IsZero() {
						t.Errorf("the machine got the cancel before the record had Overdue: %+v %v", record, err)
					}
				}
			})
			// The bound: 600 seconds of deadline, 20 of call limit, 120 of grace.
			h.now = h.now.Add(741 * time.Second)
			h.step()
			got := h.get("r")
			if got.State != StateRunning || got.Current() == nil || !got.Current().Overdue.Equal(h.now) || cancels != 1 {
				t.Fatalf("%+v cancels %d", got, cancels)
			}
			// A controller that starts again goes on from the record, and places no second attempt.
			h.open(config())
			h.now = h.now.Add(finishAfterCancel - time.Minute)
			h.step()
			if got := h.get("r"); got.State != StateRunning || len(got.Attempts) != 1 || len(m2.specs) != 0 {
				t.Fatalf("%+v attempts on m2 %v", got, m2.specs)
			}
			m1.end("r-a1", tc.state, tc.failure, "")
			h.step()
			h.step()
			if got := h.get("r"); !tc.want(got) || len(got.Attempts) != 1 || len(m2.specs) != 0 {
				t.Fatalf("%+v attempts on m2 %v", got, m2.specs)
			}
		})
	}
}

func TestSubmissionRules(t *testing.T) {
	m1 := machine("m1", envA)
	cfg := config()
	cfg.MaxQueued = 2
	h := start(t, cfg, m1)
	r := h.request("r")
	refused := func(name string, p identity.Caller, r Request, want error) {
		t.Helper()
		if _, _, err := h.c.Submit(p, r); !errors.Is(err, want) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	unknown := r
	unknown.Project = "flt"
	refused("project without a policy", caller("x", "flt"), unknown, ErrRefused)
	bad := r
	bad.Targets = []string{"-R"}
	refused("option that changes the configuration", h.agent, bad, ErrRefused)
	short := r
	short.Commit = commitA[:12]
	refused("abbreviated commit", h.agent, short, ErrRefused)
	refused("project of another caller", caller("x", "flt"), r, ErrForbidden)
	// A workflow that GitHub signed for one commit builds only that commit.
	signed := identity.Caller{Kind: identity.KindGitHubOIDC, Principal: "agent", Owner: "gh-1", Projects: []string{"tauceti"}, Commit: strings.Repeat("e", 40)}
	refused("commit other than the signed one", signed, r, ErrForbidden)

	first, created, err := h.c.Submit(h.agent, r)
	if err != nil || !created || first.Principal != "agent" || first.Owner != "agent" || first.Toolchain != "" {
		t.Fatalf("%+v %v %v", first, created, err)
	}
	if again, created, err := h.c.Submit(h.agent, r); err != nil || created || again.Sequence != first.Sequence {
		t.Fatalf("the same request again: %+v %v %v", again, created, err)
	}
	// A name belongs to the owner that used it first, and to one content.
	refused("name of another caller", caller("ci", "tauceti"), r, ErrConflict)
	other := h.agent
	other.Owner = "github:user:1"
	refused("name of another owner of the principal", other, r, ErrConflict)
	changed := r
	changed.Targets = []string{"Mathlib"}
	refused("same name, other content", h.agent, changed, ErrConflict)
	if _, err := h.c.Get(caller("x", "flt"), "r"); !os.IsNotExist(err) {
		t.Fatalf("a caller read another owner's request: %v", err)
	}
	// The queue has a bound.
	h.submit(h.request("s"))
	refused("full queue", h.agent, h.request("t"), ErrBusy)
	// Before preparation, no toolchain is bound. An incompatible host set
	// leaves the source queued without an attempt.
	m1.set(func(f *fake) { f.status.MaxRunningAttempts = 0 })
	h.step()
	gone := config()
	gone.Toolchains["other/lean:v1"] = gone.Toolchains[pin]
	delete(gone.Toolchains, pin)
	h.open(gone)
	h.step()
	if got := h.get("r"); got.State != StateQueued || got.Toolchain != "" || len(got.Attempts) != 0 {
		t.Fatalf("%+v", got)
	}
}

// A step holds a request's lock while it calls a machine, which can take
// minutes. Submissions do not wait for it.
func TestSubmissionsDoNotWaitForALongMachineCall(t *testing.T) {
	m1 := machine("m1", envA)
	h := start(t, config(), m1)
	first := h.submit(h.request("r"))
	entered, release := make(chan struct{}), make(chan struct{})
	m1.set(func(f *fake) {
		f.onStage = func() {
			entered <- struct{}{}
			<-release
		}
	})
	stepped := make(chan error, 1)
	go func() { stepped <- h.c.Step(t.Context()) }()
	<-entered
	// The step holds r's lock inside the upload of its source object.
	returns := func(what string, submit func() error) {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- submit() }()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("%s: %v", what, err)
			}
		case <-time.After(2 * time.Second):
			t.Errorf("%s waits for the machine call", what)
		}
	}
	returns("a repeated submission", func() error {
		again, created, err := h.c.Submit(h.agent, h.request("r"))
		if err == nil && (created || again.Sequence != first.Sequence) {
			err = fmt.Errorf("another record: %+v %v", again, created)
		}
		return err
	})
	returns("a submission of another request", func() error {
		_, created, err := h.c.Submit(h.agent, h.request("s"))
		if err == nil && !created {
			err = errors.New("not created")
		}
		return err
	})
	m1.set(func(f *fake) { f.onStage = nil })
	close(release)
	if err := <-stepped; err != nil {
		t.Fatal(err)
	}
	// Submissions of one new name at the same moment make one record.
	var wg sync.WaitGroup
	var mu sync.Mutex
	created := 0
	u := h.request("u")
	for range 8 {
		wg.Go(func() {
			_, made, err := h.c.Submit(h.agent, u)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Error(err)
			}
			if made {
				created++
			}
		})
	}
	wg.Wait()
	if created != 1 {
		t.Fatalf("%d submissions created the request", created)
	}
}

func TestBuildThatLeftWorkspacesIsCleanedUp(t *testing.T) {
	m1 := machine("m1", envA)
	h := start(t, config(), m1)
	h.submit(h.request("r"))
	h.step()
	b, _ := json.Marshal(buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: "r-a1", State: "succeeded", Cleanup: false, CleanupError: "release failed"})
	m1.set(func(f *fake) { f.results["r-a1"] = b })
	h.step()
	// The outcome stands, and the leftover is the controller's to release.
	if got := h.get("r"); got.State != StateSucceeded || !m1.released["r-a1"] || len(h.pendingReleases()) != 0 {
		t.Fatalf("%+v released %v pending releases %v", got, m1.released, h.pendingReleases())
	}
}

func TestDeadlineCountsFromTheLastSendOfTheStart(t *testing.T) {
	m1, m2 := machine("m1", envA), machine("m2", envA)
	m2.status.Attempts = 1
	cfg := config()
	project := cfg.Projects["tauceti"]
	project.DeadlineSeconds = 60
	cfg.Projects["tauceti"] = project
	h := start(t, cfg, m1, m2)
	// The machine does not take the start for 100 seconds, longer than the
	// attempt's deadline of 60 seconds and within deadlineGrace.
	m1.set(func(f *fake) { f.startError = errDown })
	h.submit(h.request("r"))
	h.step()
	h.now = h.now.Add(100 * time.Second)
	h.step()
	if got := h.get("r"); len(got.Attempts) != 1 || got.Current().Confirmed {
		t.Fatalf("%+v", got)
	}
	m1.set(func(f *fake) { f.startError = nil })
	h.step()
	a := h.get("r").Current()
	if a == nil || !a.Confirmed || !a.Started.Equal(h.now) || a.Placed.Equal(a.Started) {
		t.Fatalf("%+v", h.get("r"))
	}
	// Two seconds of running are not a passed deadline.
	h.now = h.now.Add(2 * time.Second)
	h.step()
	if got := h.get("r"); got.State != StateRunning || len(got.Attempts) != 1 {
		t.Fatalf("an attempt that has just started was abandoned: %+v", got)
	}
	// The machine goes away. The bound counts from the confirmed start: 20
	// seconds of call limit, 60 of deadline and 120 of deadlineGrace.
	m1.set(func(f *fake) { f.unreachable = true })
	h.now = h.now.Add(150 * time.Second)
	h.step()
	if got := h.get("r"); len(got.Attempts) != 1 {
		t.Fatalf("a second attempt beside the first: %+v", got)
	}
	h.now = h.now.Add(100 * time.Second)
	h.step()
	if got := h.get("r"); len(got.Attempts) != 2 || got.Current().Machine != "m2" {
		t.Fatalf("%+v", got)
	}
}

func TestStartThatTheMachineNeverTakesEndsTheAttemptOnlyWhenTheMachineSaysSo(t *testing.T) {
	m1, m2 := machine("m1", envA), machine("m2", envA)
	m2.status.Attempts = 1
	h := start(t, config(), m1, m2)
	m1.set(func(f *fake) { f.startError = errDown })
	h.submit(h.request("r"))
	h.step()
	// After the grace (120 seconds by default) the controller stops sending
	// the start and asks what the machine holds.
	h.now = h.now.Add(3 * time.Minute)
	starts := m1.starts["r-a1"]
	h.step()
	got := h.get("r")
	if m1.starts["r-a1"] != starts || len(got.Attempts) != 2 || got.Attempts[0].Outcome != OutcomeAbandoned || !strings.Contains(got.Attempts[0].Error, "did not take the start") {
		t.Fatalf("starts %d -> %d; %+v", starts, m1.starts["r-a1"], got)
	}
	// The same, when the answers were lost and the machine did start: the attempt is the machine's.
	m3 := machine("m3", envA)
	h2 := start(t, config(), m3)
	m3.set(func(f *fake) { f.startError, f.startsAnyway = errDown, true })
	h2.submit(h2.request("q"))
	h2.step()
	h2.now = h2.now.Add(3 * time.Minute)
	h2.step()
	if got := h2.get("q"); len(got.Attempts) != 1 || !got.Current().Confirmed {
		t.Fatalf("%+v", got)
	}
}

func TestCancellationBeforeTheMachineTookTheStart(t *testing.T) {
	m1 := machine("m1", envA)
	h := start(t, config(), m1)
	m1.set(func(f *fake) { f.startError = errDown })
	h.submit(h.request("r"))
	h.step()
	if _, err := h.c.Cancel(h.agent, "r"); err != nil {
		t.Fatal(err)
	}
	starts := m1.starts["r-a1"]
	m1.set(func(f *fake) { f.startError = nil })
	h.step()
	// No start is sent for a request that is to be cancelled; the machine holds nothing, so it ends.
	if got := h.get("r"); got.State != StateCancelled || m1.starts["r-a1"] != starts || len(m1.specs) != 0 {
		t.Fatalf("%+v starts %d -> %d", got, starts, m1.starts["r-a1"])
	}
}

func TestResultOfABuildThatDidNotFinishIsNoResult(t *testing.T) {
	m1, m2 := machine("m1", envA), machine("m2", envA)
	m2.status.Attempts = 1
	h := start(t, config(), m1, m2)
	h.submit(h.request("r"))
	h.step()
	// The build's process was killed while it built: its last written state is "building".
	m1.set(func(f *fake) { f.results["r-a1"] = result("r-a1", "building", "", "") })
	h.step()
	got := h.get("r")
	if len(got.Attempts) != 2 || got.Attempts[0].Outcome != OutcomeAbandoned || got.Attempts[0].Reason != buildrun.ReasonLost || got.Current() == nil {
		t.Fatalf("%+v", got)
	}
}

func TestMachineLimitHoldsInsideOneStep(t *testing.T) {
	m1 := machine("m1", envA)
	m1.status.MaxRunningAttempts = 1
	h := start(t, config(), m1)
	m1.set(func(f *fake) { f.startError = errDown })
	h.submit(h.request("a"))
	h.step()
	h.submit(h.request("b"))
	// This step reads the machine's count before the machine takes the start
	// of a, so the count does not include a.
	m1.set(func(f *fake) { f.startError = nil })
	h.step()
	if got := h.get("b"); got.State != StateQueued || len(m1.specs) != 1 {
		t.Fatalf("two attempts on a machine with one place: %+v %v", got, m1.specs)
	}
}

func TestPendingReleaseStaysWhileItsMachineIsOutOfTheConfiguration(t *testing.T) {
	m1, m2 := machine("m1", envA), machine("m2", envA)
	m2.status.Attempts = 1
	h := start(t, config(), m1, m2)
	h.submit(h.request("r"))
	h.step()
	m1.set(func(f *fake) { delete(f.specs, "r-a1") })
	h.step()
	// The step that abandons the attempt also releases it on its machine.
	if len(h.pendingReleases()) != 0 {
		t.Fatalf("%v", h.pendingReleases())
	}
	// A crash stopped the release, and the machine is taken out for maintenance.
	if err := h.store.AddPendingRelease("r-a1", "m1"); err != nil {
		t.Fatal(err)
	}
	delete(h.m, "m1")
	h.open(config())
	h.step()
	h.step()
	if h.pendingReleases()["r-a1"] != "m1" {
		t.Fatalf("the pending release was dropped: %v", h.pendingReleases())
	}
	// It is back: the attempt is released.
	h.m["m1"] = m1
	m1.set(func(f *fake) { f.released = map[string]bool{} })
	h.open(config())
	h.step()
	if !m1.released["r-a1"] || len(h.pendingReleases()) != 0 {
		t.Fatalf("released %v, pending releases %v", m1.released, h.pendingReleases())
	}
}

func TestOneBrokenRequestDoesNotStopTheOthers(t *testing.T) {
	m1 := machine("m1", envA)
	h := start(t, config(), m1)
	h.submit(h.request("broken"))
	h.submit(h.request("fine"))
	h.step()
	// The record of one running request is damaged on disk.
	if err := os.WriteFile(filepath.Join(h.store.requestDir("broken"), "record.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	m1.end("fine-a1", "succeeded", "", "")
	if err := h.c.Step(t.Context()); err == nil || !strings.Contains(err.Error(), "broken") {
		t.Fatalf("the damaged record was not reported: %v", err)
	}
	if got := h.get("fine"); got.State != StateSucceeded {
		t.Fatalf("%+v", got)
	}
	if _, _, err := h.c.Submit(h.agent, h.request("next")); err != nil {
		t.Fatalf("submissions stopped: %v", err)
	}
}

func TestControllerStoppedBetweenItsWrites(t *testing.T) {
	m1, m2 := machine("m1", envA), machine("m2", envA)
	m2.status.Attempts = 1
	h := start(t, config(), m1, m2)
	h.submit(h.request("r"))
	// The controller stopped after it wrote the attempt and before the
	// machine heard of it.
	record := *h.get("r")
	record.State = StateRunning
	record.Attempts = []Attempt{{Name: "r-a1", Machine: "m1", CacheKey: envA, DeadlineSeconds: 600, Placed: h.now, Started: h.now}}
	if err := h.store.Save(record); err != nil {
		t.Fatal(err)
	}
	h.open(config())
	h.step()
	if got := h.get("r"); len(got.Attempts) != 1 || !got.Current().Confirmed || m1.starts["r-a1"] != 1 || len(m2.specs) != 0 {
		t.Fatalf("%+v", got)
	}
	// The controller stopped after it marked the attempt as a pending release and
	// before it wrote the attempt's end. The attempt stays the request's, and
	// the controller does not cancel it.
	if err := h.store.AddPendingRelease("r-a1", "m1"); err != nil {
		t.Fatal(err)
	}
	h.open(config())
	h.step()
	if m1.cancelled["r-a1"] || h.get("r").State != StateRunning {
		t.Fatalf("the current attempt was treated as a pending release: cancelled %v, %+v", m1.cancelled, h.get("r"))
	}
	m1.end("r-a1", "succeeded", "", "")
	h.step()
	h.step()
	if got := h.get("r"); got.State != StateSucceeded || len(h.pendingReleases()) != 0 || !m1.released["r-a1"] {
		t.Fatalf("%+v pending releases %v", got, h.pendingReleases())
	}
}

func TestRequestLocksDoNotAccumulate(t *testing.T) {
	h := start(t, config(), machine("m1", envA))
	for i := range 200 {
		if _, err := h.c.Cancel(h.agent, fmt.Sprintf("unknown-%d", i)); !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	if _, err := h.c.Cancel(h.agent, "../x"); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	h.submit(h.request("r"))
	h.step()
	h.c.mu.Lock()
	defer h.c.mu.Unlock()
	if len(h.c.requestLocks) != 0 {
		t.Fatalf("%d request locks stayed", len(h.c.requestLocks))
	}
}

func TestWorkerHostsNeedOnlyTheEnvironment(t *testing.T) {
	other := machine("m0", envB)
	head := machine("m1", envA)
	second := machine("m2", envA)
	third := machine("m3", envA)
	head.status.MaxRunningAttempts, second.status.MaxRunningAttempts, third.status.MaxRunningAttempts = 1, 0, 0
	h := start(t, config(), other, head, second, third)
	r := h.request("r")
	h.workers(2)
	h.submit(r)
	h.step()
	a := h.get("r").Current()
	if a == nil || a.Machine != "m1" || fmt.Sprint(a.Workers) != "[m2 m3]" {
		t.Fatalf("%+v", a)
	}
}

func TestAbandonedAttemptIsReleasedOnItsWorkerHostsToo(t *testing.T) {
	m1, m2 := machine("m1", envA), machine("m2", envA)
	m2.status.MaxRunningAttempts = 0
	cfg := config()
	cfg.MaxAttempts = 1
	h := start(t, cfg, m1, m2)
	r := h.request("r")
	h.workers(1)
	h.submit(r)
	h.step()
	// The head forgets the attempt: its build is gone, and what it held
	// on the worker host stays there.
	m1.mu.Lock()
	delete(m1.specs, "r-a1")
	m1.mu.Unlock()
	h.step()
	if got := h.get("r"); got.State != StateFailed || got.Reason != buildrun.ReasonLost {
		t.Fatalf("%+v", got)
	}
	if !m1.released["r-a1"] || !m2.released["r-a1"] || len(h.pendingReleases()) != 0 {
		t.Fatalf("released on the head %v, on the worker host %v, left %v", m1.released, m2.released, h.pendingReleases())
	}
}

func TestRuntimeLogsAreKeptByTheProjectsSetting(t *testing.T) {
	for policy, want := range map[string]map[string]bool{
		"":                  {"good": false, "bad": true},
		RuntimeLogsAlways:   {"good": true, "bad": true},
		RuntimeLogsNever:    {"good": false, "bad": false},
		RuntimeLogsFailures: {"good": false, "bad": true},
	} {
		m1 := machine("m1", envA)
		cfg := config()
		project := cfg.Projects["tauceti"]
		project.RuntimeLogs = policy
		cfg.Projects["tauceti"] = project
		h := start(t, cfg, m1)
		h.submit(h.request("good"))
		h.submit(h.request("bad"))
		h.step()
		m1.end("good-a1", StateSucceeded, "", "")
		m1.end("bad-a1", StateFailed, buildrun.FailureBuild, "")
		h.step()
		for name, kept := range want {
			archive, err := os.ReadFile(filepath.Join(h.store.ResultPath(name, 1), "runtime-logs.tar"))
			if kept && (err != nil || string(archive) != "logs of the build "+name+"-a1\n") {
				t.Errorf("policy %q, request %s: %q %v", policy, name, archive, err)
			}
			if !kept && !errors.Is(err, os.ErrNotExist) {
				t.Errorf("policy %q, request %s: logs are kept: %v", policy, name, err)
			}
			if got := h.get(name); !got.Terminal() || !m1.released[name+"-a1"] {
				t.Errorf("policy %q, request %s: %+v released %v", policy, name, got, m1.released)
			}
		}
	}
}

func TestBoundOfAnUnreachableAttemptCoversTheSendOfItsStart(t *testing.T) {
	m1 := machine("m1", envA)
	cfg := config()
	cfg.MaxAttempts = 1
	h := start(t, cfg, m1)
	h.submit(h.request("r"))
	h.step()
	m1.set(func(f *fake) { f.unreachable = true })
	deadline := time.Duration(cfg.Projects["tauceti"].DeadlineSeconds)*time.Second + deadlineGrace
	// The machine took the attempt at some moment before the call of the
	// start ended, and counts the deadline from there.
	h.now = h.now.Add(deadline + callLimit - time.Second)
	h.step()
	if got := h.get("r"); got.Terminal() {
		t.Fatalf("abandoned while the machine may still run the attempt: %+v", got)
	}
	h.now = h.now.Add(2 * time.Second)
	h.step()
	if got := h.get("r"); got.State != StateFailed || got.Reason != buildrun.ReasonLost {
		t.Fatalf("%+v", got)
	}
}

// brokenLog fails the copy of the build log while set.
type brokenLog struct {
	*fake
	broken bool
}

func (b *brokenLog) Log(ctx context.Context, name string, w io.Writer) (diaglog.Segments, error) {
	if b.broken {
		return nil, errDown
	}
	return b.fake.Log(ctx, name, w)
}

func TestResultFilesAreCopiedAgainAlsoWhenTheAttemptsDeadlineHasPassed(t *testing.T) {
	m1 := &brokenLog{fake: machine("m1", envA)}
	h := &harness{t: t, root: t.TempDir(), now: time.Unix(1_800_000_000, 0), m: map[string]*fake{},
		agent: caller("agent", "tauceti")}
	store, err := OpenStore(h.root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	c, err := New(store, config(), []Machine{m1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.Now = func() time.Time { return h.now }
	store.Now = c.Now
	h.c, h.store = c, store
	h.submit(h.request("r"))
	h.step()
	m1.end("r-a1", StateSucceeded, "", "")
	// The controller was away for longer than the attempt's deadline. The
	// first copy of the log then fails once.
	h.now = h.now.Add(2 * time.Hour)
	m1.broken = true
	h.step()
	if got := h.get("r"); got.Terminal() || m1.released["r-a1"] {
		t.Fatalf("the request ended without its log after one failed copy: %+v released %v", got, m1.released)
	}
	m1.broken = false
	h.now = h.now.Add(time.Second)
	h.step()
	var log bytes.Buffer
	if got := h.get("r"); got.State != StateSucceeded || h.c.Log(h.agent, "r", &log) != nil || log.String() != "log of r-a1\n" {
		t.Fatalf("%+v log %q", got, log.String())
	}
	// A machine that never gives the log does not hold the request forever.
	h.submit(h.request("q"))
	h.step()
	m1.end("q-a1", StateSucceeded, "", "")
	m1.broken = true
	h.step()
	h.now = h.now.Add(resultCopyLimit + time.Second)
	h.step()
	if got := h.get("q"); got.State != StateSucceeded || !strings.Contains(got.Attempts[0].Error, "the build log was not copied") {
		t.Fatalf("%+v", got)
	}
}

// countedCopies counts the copies of the build log and of the runtime logs.
type countedCopies struct {
	*fake
	logs, runtimeLogs int
}

func (c *countedCopies) Log(ctx context.Context, name string, w io.Writer) (diaglog.Segments, error) {
	c.logs++
	return c.fake.Log(ctx, name, w)
}

func (c *countedCopies) RuntimeLogs(ctx context.Context, name string, w io.Writer) error {
	c.runtimeLogs++
	return c.fake.RuntimeLogs(ctx, name, w)
}

func TestResultFilesAboveTheirLimitsAreCutOnceAndEndTheRequest(t *testing.T) {
	logLimit, runtimeLimit := maxBuildLogBytes, maxRuntimeLogsBytes
	maxBuildLogBytes, maxRuntimeLogsBytes = 8, 10
	t.Cleanup(func() { maxBuildLogBytes, maxRuntimeLogsBytes = logLimit, runtimeLimit })
	m1 := &countedCopies{fake: machine("m1", envA)}
	h := &harness{t: t, root: t.TempDir(), now: time.Unix(1_800_000_000, 0), m: map[string]*fake{},
		agent: caller("agent", "tauceti")}
	store, err := OpenStore(h.root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	cfg := config()
	project := cfg.Projects["tauceti"]
	project.RuntimeLogs = RuntimeLogsAlways
	cfg.Projects["tauceti"] = project
	c, err := New(store, cfg, []Machine{m1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.Now = func() time.Time { return h.now }
	store.Now = c.Now
	h.c, h.store = c, store
	h.submit(h.request("r"))
	h.step()
	m1.end("r-a1", StateSucceeded, "", "")
	h.step()
	h.step()
	got := h.get("r")
	if got.State != StateSucceeded || !strings.Contains(got.Attempts[0].Error, "the runtime logs were not kept") {
		t.Fatalf("%+v", got)
	}
	var log bytes.Buffer
	if err := h.c.Log(h.agent, "r", &log); err != nil || log.String() != "log of r\n[The controller cut the build log here: the log is longer than 8 bytes.]\n" {
		t.Fatalf("%q %v", log.String(), err)
	}
	if _, err := os.Stat(filepath.Join(h.store.ResultPath("r", 1), "runtime-logs.tar")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("runtime logs above the limit are kept: %v", err)
	}
	if m1.logs != 1 || m1.runtimeLogs != 1 {
		t.Fatalf("copies: %d of the build log, %d of the runtime logs", m1.logs, m1.runtimeLogs)
	}
}

func TestUnfitMachineTakesNoNewAttemptAndItsAttemptsGoOn(t *testing.T) {
	m1 := machine("m1", envA)
	h := start(t, config(), m1)
	h.submit(h.request("r"))
	h.step()
	m1.set(func(f *fake) { f.status.Unfit = "another host API" })
	h.submit(h.request("q"))
	h.step()
	if got := h.get("q"); got.State != StateQueued || len(got.Attempts) != 0 {
		t.Fatalf("placed on an unfit machine: %+v", got)
	}
	m1.end("r-a1", StateSucceeded, "", "")
	h.step()
	if got := h.get("r"); got.State != StateSucceeded || !m1.released["r-a1"] {
		t.Fatalf("the attempt on the unfit machine: %+v released %v", got, m1.released)
	}
}

// The release of an attempt that has ended needs no cancel.
func TestEndedAttemptIsReleasedWhenItsCancelFails(t *testing.T) {
	m1 := machine("m1", envA)
	h := start(t, config(), m1)
	h.submit(h.request("r"))
	h.step()
	m1.end("r-a1", "succeeded", "", "")
	m1.set(func(f *fake) { f.cancelError = errors.New("the machine cannot cancel") })
	h.step()
	if got := h.get("r"); got.State != StateSucceeded || !m1.released["r-a1"] || len(h.pendingReleases()) != 0 {
		t.Fatalf("%+v released %v pending releases %v", got, m1.released, h.pendingReleases())
	}
}

// Once Overdue is in the record, the controller waits finishAfterCancel from
// it for a final result, whatever the machine answers or does not answer, and
// places no other attempt.
func TestOverdueAttemptOutlivesALossOfContact(t *testing.T) {
	var spec AttemptSpec
	losses := []struct {
		name       string
		lose, back func(*fake)
	}{
		{"status", func(f *fake) { f.unreachable = true }, func(f *fake) { f.unreachable = false }},
		{"inspection", func(f *fake) { f.inspectError = errors.New("the inspection timed out") }, func(f *fake) { f.inspectError = nil }},
		{"unknown attempt", func(f *fake) { delete(f.specs, "r-a1") }, func(f *fake) { f.specs["r-a1"] = spec }},
	}
	// overdue places the attempt and runs the clock past its bound: 600
	// seconds of deadline, 20 of call limit, 120 of grace.
	overdue := func(t *testing.T) (*harness, *fake, *fake, *int) {
		m1, m2 := machine("m1", envA), machine("m2", envA)
		m2.status.Attempts = 1
		m1.stopsOnCancel = false
		h := start(t, config(), m1, m2)
		h.submit(h.request("r"))
		h.step()
		spec = m1.specs["r-a1"]
		cancels := 0
		m1.onCancel = func(string) { cancels++ }
		h.now = h.now.Add(741 * time.Second)
		h.step()
		if got := h.get("r"); got.State != StateRunning || got.Current() == nil || got.Current().Overdue.IsZero() || cancels != 1 {
			t.Fatalf("%+v cancels %d", got, cancels)
		}
		return h, m1, m2, &cancels
	}
	for _, loss := range losses {
		t.Run(loss.name+", then a result", func(t *testing.T) {
			h, m1, m2, cancels := overdue(t)
			m1.set(loss.lose)
			h.now = h.now.Add(5 * time.Minute)
			h.step()
			if got := h.get("r"); got.State != StateRunning || len(got.Attempts) != 1 || len(m2.specs) != 0 {
				t.Fatalf("%+v attempts on m2 %v", got, m2.specs)
			}
			if loss.name != "status" && *cancels != 2 {
				t.Fatalf("the cancel was not sent again: %d", *cancels)
			}
			m1.set(loss.back)
			m1.end("r-a1", StateSucceeded, "", "")
			h.now = h.now.Add(4 * time.Minute)
			h.step()
			if got := h.get("r"); got.State != StateSucceeded || len(got.Attempts) != 1 || len(m2.specs) != 0 {
				t.Fatalf("%+v attempts on m2 %v", got, m2.specs)
			}
		})
		for _, cancelled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s until the end, cancellation asked %v", loss.name, cancelled), func(t *testing.T) {
				h, m1, m2, _ := overdue(t)
				m1.set(loss.lose)
				if cancelled {
					if _, err := h.c.Cancel(h.agent, "r"); err != nil {
						t.Fatal(err)
					}
				}
				h.now = h.now.Add(finishAfterCancel)
				h.step()
				if got := h.get("r"); got.State != StateRunning || len(got.Attempts) != 1 {
					t.Fatalf("%+v", got)
				}
				// The pending release stays until the machine has released
				// the attempt; a machine that does not know it releases it.
				h.now = h.now.Add(time.Second)
				h.step()
				h.step()
				got := h.get("r")
				if len(got.Attempts) != 1 || got.Attempts[0].Outcome != OutcomeAbandoned || got.Attempts[0].Reason != buildrun.ReasonDeadline || len(m2.specs) != 0 || (h.pendingReleases()["r-a1"] != "m1" && !m1.released["r-a1"]) {
					t.Fatalf("%+v attempts on m2 %v pending releases %v", got, m2.specs, h.pendingReleases())
				}
				if cancelled && got.State != StateCancelled {
					t.Fatalf("%+v", got)
				}
				if !cancelled && (got.State != StateFailed || got.Failure != buildrun.FailureInfrastructure || got.Reason != buildrun.ReasonDeadline) {
					t.Fatalf("%+v", got)
				}
			})
		}
	}
	// No result can come from an attempt that ended without one.
	t.Run("ended without a result", func(t *testing.T) {
		h, m1, m2, _ := overdue(t)
		m1.set(func(f *fake) { f.results["r-a1"] = nil })
		h.now = h.now.Add(time.Minute)
		h.step()
		h.step()
		if got := h.get("r"); got.State != StateFailed || got.Reason != buildrun.ReasonDeadline || len(got.Attempts) != 1 || len(m2.specs) != 0 {
			t.Fatalf("%+v attempts on m2 %v", got, m2.specs)
		}
	})
}

// A controller that stops after it wrote Overdue and before its cancel
// reached the machine goes on from the record, also while the machine is
// away.
func TestRestartAfterOverdueWithTheMachineAway(t *testing.T) {
	m1, m2 := machine("m1", envA), machine("m2", envA)
	m2.status.Attempts = 1
	m1.stopsOnCancel = false
	h := start(t, config(), m1, m2)
	h.submit(h.request("r"))
	h.step()
	// The machine goes away as the cancel arrives.
	m1.onCancel = func(string) { m1.set(func(f *fake) { f.unreachable = true }) }
	h.now = h.now.Add(741 * time.Second)
	h.step()
	overdue := h.get("r").Current().Overdue
	if overdue.IsZero() || len(m1.cancelled) != 0 {
		t.Fatalf("%+v cancelled %v", h.get("r"), m1.cancelled)
	}
	m1.set(func(f *fake) { f.onCancel = nil })
	h.open(config())
	h.now = h.now.Add(5 * time.Minute)
	h.step()
	if got := h.get("r"); got.State != StateRunning || len(got.Attempts) != 1 || len(m2.specs) != 0 {
		t.Fatalf("%+v attempts on m2 %v", got, m2.specs)
	}
	// The machine is back: it gets the cancel.
	m1.set(func(f *fake) { f.unreachable = false })
	h.step()
	if got := h.get("r"); got.State != StateRunning || !m1.cancelled["r-a1"] {
		t.Fatalf("%+v cancelled %v", got, m1.cancelled)
	}
	m1.set(func(f *fake) { f.unreachable = true })
	h.now = overdue.Add(finishAfterCancel + time.Second)
	h.step()
	h.step()
	if got := h.get("r"); got.State != StateFailed || got.Reason != buildrun.ReasonDeadline || len(got.Attempts) != 1 || len(m2.specs) != 0 {
		t.Fatalf("%+v attempts on m2 %v", got, m2.specs)
	}
}

// Once the controller has read an attempt's final result and stored it, that
// result decides the request, whatever the machine answers afterwards. While a
// result file cannot be copied, the request waits until resultCopyLimit has
// passed since Seen, and then ends from the stored result; it ends at once
// when the copy works again. No second attempt is placed.
func TestReadResultDecidesTheRequestAfterALossOfContact(t *testing.T) {
	var spec AttemptSpec
	losses := []struct {
		name       string
		lose, back func(*fake)
	}{
		{"status", func(f *fake) { f.unreachable = true }, func(f *fake) { f.unreachable = false }},
		{"inspection", func(f *fake) { f.inspectError = errors.New("the inspection timed out") }, func(f *fake) { f.inspectError = nil }},
		{"unknown attempt", func(f *fake) { delete(f.specs, "r-a1") }, func(f *fake) { f.specs["r-a1"] = spec }},
	}
	// seen places the attempt, with overdue past its bound, ends it with the
	// state, and lets the controller read the result while the copy of the
	// build log fails. With overdue, Seen comes five minutes after Overdue,
	// so that finishAfterCancel from Overdue passes before resultCopyLimit
	// from Seen.
	seen := func(t *testing.T, overdue bool, state, failure string) (*harness, *fake, *fake) {
		m1, m2 := machine("m1", envA), machine("m2", envA)
		m2.status.Attempts = 1
		m1.stopsOnCancel = false
		h := start(t, config(), m1, m2)
		h.submit(h.request("r"))
		h.step()
		spec = m1.specs["r-a1"]
		if overdue {
			h.now = h.now.Add(741 * time.Second)
			h.step()
			h.now = h.now.Add(5 * time.Minute)
		}
		m1.end("r-a1", state, failure, "")
		m1.set(func(f *fake) { f.logError = errDown })
		h.step()
		if got := h.get("r"); got.State != StateRunning || got.Current() == nil || !got.Current().Seen.Equal(h.now) || got.Current().Overdue.IsZero() == overdue {
			t.Fatalf("%+v", got)
		}
		return h, m1, m2
	}
	waits := func(t *testing.T, h *harness, m2 *fake) {
		t.Helper()
		if got := h.get("r"); got.State != StateRunning || len(got.Attempts) != 1 || len(m2.specs) != 0 {
			t.Fatalf("%+v attempts on m2 %v", got, m2.specs)
		}
	}
	ended := func(t *testing.T, h *harness, m2 *fake, state, failure, note string) {
		t.Helper()
		got := h.get("r")
		if got.State != state || got.Failure != failure || len(got.Attempts) != 1 || len(m2.specs) != 0 || got.Attempts[0].Outcome != state {
			t.Fatalf("%+v attempts on m2 %v", got, m2.specs)
		}
		if note == "" && got.Attempts[0].Error != "" || !strings.Contains(got.Attempts[0].Error, note) {
			t.Fatalf("the attempt's error: %q", got.Attempts[0].Error)
		}
	}
	for _, loss := range losses {
		for _, overdue := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, overdue %v, until the limit", loss.name, overdue), func(t *testing.T) {
				h, m1, m2 := seen(t, overdue, StateSucceeded, "")
				m1.set(loss.lose)
				h.now = h.now.Add(resultCopyLimit - time.Minute)
				h.step()
				waits(t, h, m2)
				h.now = h.now.Add(2 * time.Minute)
				h.step()
				ended(t, h, m2, StateSucceeded, "", "the build log was not copied")
			})
			t.Run(fmt.Sprintf("%s, overdue %v, then the copy", loss.name, overdue), func(t *testing.T) {
				h, m1, m2 := seen(t, overdue, StateSucceeded, "")
				m1.set(loss.lose)
				h.now = h.now.Add(5 * time.Minute)
				h.step()
				waits(t, h, m2)
				m1.set(func(f *fake) { loss.back(f); f.logError = nil })
				h.step()
				ended(t, h, m2, StateSucceeded, "", "")
				var log bytes.Buffer
				if err := h.c.Log(h.agent, "r", &log); err != nil || log.String() != "log of r-a1\n" {
					t.Fatalf("%q %v", log.String(), err)
				}
			})
		}
	}
	// A cancellation asked after the result was read does not change a
	// success or a build failure.
	for _, outcome := range []struct{ state, failure string }{{StateSucceeded, ""}, {StateFailed, buildrun.FailureBuild}} {
		t.Run("cancellation asked, "+outcome.state, func(t *testing.T) {
			h, m1, m2 := seen(t, false, outcome.state, outcome.failure)
			if _, err := h.c.Cancel(h.agent, "r"); err != nil {
				t.Fatal(err)
			}
			m1.set(losses[2].lose)
			h.now = h.now.Add(resultCopyLimit - time.Minute)
			h.step()
			waits(t, h, m2)
			h.now = h.now.Add(2 * time.Minute)
			h.step()
			ended(t, h, m2, outcome.state, outcome.failure, "the build log was not copied")
		})
	}
	// The record and the stored result are all that a restart needs.
	t.Run("restart", func(t *testing.T) {
		h, m1, m2 := seen(t, true, StateSucceeded, "")
		h.open(config())
		m1.set(losses[0].lose)
		h.now = h.now.Add(resultCopyLimit - time.Minute)
		h.step()
		waits(t, h, m2)
		h.now = h.now.Add(2 * time.Minute)
		h.step()
		ended(t, h, m2, StateSucceeded, "", "the build log was not copied")
	})
}

// shortCalls gives each call to a machine a short limit, for the tests of
// calls that stall.
func shortCalls(t *testing.T) {
	limit := callLimit
	callLimit = 50 * time.Millisecond
	t.Cleanup(func() { callLimit = limit })
}

// A cancel that stalls until its limit does not keep the controller from the
// final result that the machine holds: the inspection comes first, and an
// attempt that has ended gets no cancel.
func TestCancelThatStallsDoesNotHideAFinalResult(t *testing.T) {
	shortCalls(t)
	t.Run("overdue", func(t *testing.T) {
		m1 := machine("m1", envA)
		m1.stopsOnCancel = false
		h := start(t, config(), m1)
		h.submit(h.request("r"))
		h.step()
		h.now = h.now.Add(741 * time.Second)
		h.step()
		if got := h.get("r"); got.Current() == nil || got.Current().Overdue.IsZero() || !m1.cancelled["r-a1"] {
			t.Fatalf("%+v", got)
		}
		m1.end("r-a1", StateSucceeded, "", "")
		m1.set(func(f *fake) { f.blockCancel = true })
		h.now = h.now.Add(finishAfterCancel + time.Second)
		h.step()
		if got := h.get("r"); got.State != StateSucceeded || len(got.Attempts) != 1 {
			t.Fatalf("%+v", got)
		}
	})
	t.Run("cancellation asked", func(t *testing.T) {
		m1 := machine("m1", envA)
		h := start(t, config(), m1)
		h.submit(h.request("r"))
		h.step()
		m1.end("r-a1", StateSucceeded, "", "")
		if _, err := h.c.Cancel(h.agent, "r"); err != nil {
			t.Fatal(err)
		}
		m1.set(func(f *fake) { f.blockCancel = true })
		h.step()
		if got := h.get("r"); got.State != StateSucceeded || len(got.Attempts) != 1 {
			t.Fatalf("%+v", got)
		}
	})
}

// An inspection that stalls until its limit before a release leaves the
// cancel its own time.
func TestInspectionThatStallsDoesNotHoldBackTheCancelBeforeARelease(t *testing.T) {
	shortCalls(t)
	m1 := machine("m1", envA)
	m1.stopsOnCancel = false
	h := start(t, config(), m1)
	h.submit(h.request("r"))
	h.step()
	h.now = h.now.Add(741 * time.Second)
	h.step()
	h.now = h.now.Add(finishAfterCancel + time.Second)
	h.step()
	if got := h.get("r"); got.Reason != buildrun.ReasonDeadline || h.pendingReleases()["r-a1"] != "m1" {
		t.Fatalf("%+v pending releases %v", got, h.pendingReleases())
	}
	m1.set(func(f *fake) { f.cancelled, f.blockInspect = map[string]bool{}, true })
	h.step()
	if !m1.cancelled["r-a1"] || m1.released["r-a1"] || h.pendingReleases()["r-a1"] != "m1" {
		t.Fatalf("cancelled %v released %v pending releases %v", m1.cancelled, m1.released, h.pendingReleases())
	}
}

func fixtureToolchains(key string) buildcontext.ToolchainTable {
	return buildcontext.ToolchainTable{pin: {CacheKey: key, SHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"}}
}

func alternateFrontendConfig() Config {
	cfg := config()
	p := cfg.Projects["tauceti"]
	p.Frontend = "alternative"
	cfg.Projects["tauceti"] = p
	return cfg
}

func TestFrontendSurvivesQueueRestartAndRetry(t *testing.T) {
	h := start(t, config(), machine("m1", envA), machine("m2", envA))
	r := h.request("r")
	if got := h.submit(r).Frontend; got != "default" {
		t.Fatalf("submitted frontend %q", got)
	}
	h.open(alternateFrontendConfig())
	if got := h.submit(r).Frontend; got != "default" {
		t.Fatalf("repeated submission frontend %q", got)
	}
	h.step()
	first := h.get("r").Current().Machine
	if got := h.m[first].specs["r-a1"].Frontend; got != "default" {
		t.Fatalf("queued frontend %q", got)
	}
	h.m[first].end("r-a1", "failed", buildrun.FailureInfrastructure, buildrun.ReasonLost)
	h.step()
	second := h.get("r").Current().Machine
	if got := h.m[second].specs["r-a2"].Frontend; got != "default" || first == second {
		t.Fatalf("retry on %s with %q", second, got)
	}
}

func TestOmittedFrontendSelectsDefault(t *testing.T) {
	h := start(t, config(), machine("m1", envA))
	r := h.submit(h.request("r"))
	r.Frontend = ""
	if err := h.store.Save(r); err != nil {
		t.Fatal(err)
	}
	h.open(alternateFrontendConfig())
	if got := h.get("r").Frontend; got != "default" {
		t.Fatalf("legacy frontend %q", got)
	}
}

func TestQueuedAlternateFrontendSurvivesReturnToDefault(t *testing.T) {
	cfg := alternateFrontendConfig()
	p := cfg.Projects["tauceti"]
	p.NativeCache = true
	cfg.Projects["tauceti"] = p
	h := start(t, cfg, machine("m1", envA))
	h.submit(h.request("r"))
	cfg = config()
	p = cfg.Projects["tauceti"]
	p.NativeCache = true
	cfg.Projects["tauceti"] = p
	h.open(cfg)
	h.step()
	first := h.get("r").Current()
	if first == nil || !first.Publish || h.m[first.Machine].specs["r-a1"].Frontend != "alternative" {
		t.Fatalf("queued request lost its driver or publication: %+v", first)
	}
	if got := h.submit(h.request("next")).Frontend; got != "default" {
		t.Fatalf("next request: %q", got)
	}
}

func TestFrontendResultMustMatch(t *testing.T) {
	for _, tc := range []struct {
		raw                string
		alternate, primary bool
	}{
		{`{"attempt_id":"r-a1","state":"succeeded"}`, false, true},
		{`{"attempt_id":"r-a1","state":"succeeded","frontend":"alternative"}`, true, false},
		{`{"attempt_id":"r-a1","state":"succeeded","frontend":"default"}`, false, true},
		{`{"attempt_id":"r-a1","state":"succeeded","frontend":"other"}`, false, false},
	} {
		if _, ok := finalResult([]byte(tc.raw), "r-a1", "alternative"); ok != tc.alternate {
			t.Errorf("alternative driver mismatch for %s", tc.raw)
		}
		if _, ok := finalResult([]byte(tc.raw), "r-a1", "default"); ok != tc.primary {
			t.Errorf("default: %s", tc.raw)
		}
	}
}
