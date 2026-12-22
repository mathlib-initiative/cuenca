package hostexec

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/diskspace"
	"github.com/mathlib-initiative/cuenca/go/internal/execution"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

func TestInputCacheLimitsAndWorkerArguments(t *testing.T) {
	const cache = "/state/host/worker-input-cache/environment"
	limits := Limits{
		Executor:      execution.Profile{Mode: "offline", RootFS: "/opt/cuenca/rootfs"},
		CacheOutbox:   "/state/host/cache-outbox/environment",
		InputCacheDir: cache, InputCacheMaxBytes: 100 << 30, InputCacheMaxEntries: 400_000, InputCacheMinFreeBytes: 8 << 30,
	}
	if err := limits.validateInputCache(); err != nil {
		t.Fatal(err)
	}
	spec := Spec{Slots: 4, Coordinator: "head:12345"}
	args := (&Manager{host: "worker", limits: limits}).arguments("/state/workspace.json", spec, "")
	want := []string{"--input-cache", cache, "--input-cache-max-bytes", "107374182400", "--input-cache-max-entries", "400000", "--input-cache-min-free-bytes", "8589934592"}
	if !slices.Equal(args[len(args)-len(want):], want) {
		t.Fatalf("worker input cache arguments: %v", args)
	}
	if args := (&Manager{host: "worker"}).arguments("/state/workspace.json", spec, ""); slices.Contains(args, "--input-cache") {
		t.Fatalf("default enabled input cache: %v", args)
	}
	for name, change := range map[string]func(*Limits){
		"trusted mode": func(l *Limits) { l.Executor.Mode = "trusted" },
		"missing path": func(l *Limits) { l.InputCacheDir = "" },
		"unclean path": func(l *Limits) { l.InputCacheDir = cache + "/../elsewhere" },
		"no byte cap":  func(l *Limits) { l.InputCacheMaxBytes = 0 },
		"no entry cap": func(l *Limits) { l.InputCacheMaxEntries = -1 },
		"no reserve":   func(l *Limits) { l.InputCacheMinFreeBytes = 0 },
		"outbox alias": func(l *Limits) { l.InputCacheDir = l.CacheOutbox + "/cache" },
		"rootfs alias": func(l *Limits) { l.InputCacheDir = l.Executor.RootFS + "/cache" },
	} {
		t.Run(name, func(t *testing.T) {
			invalid := limits
			change(&invalid)
			if err := invalid.validateInputCache(); err == nil {
				t.Fatal("accepted invalid worker input cache configuration")
			}
		})
	}
	for _, root := range []string{"/state/host", cache, cache + "/toolchain"} {
		if err := limits.separateInputCache(root); err == nil {
			t.Fatalf("cache overlaps worker workspace or toolchain %s", root)
		}
	}
	if err := limits.separateInputCache("/state/host/workspaces/build", "/opt/lean"); err != nil {
		t.Fatal(err)
	}
}

func TestRestartIgnoresUnpublishedStartAndRecoversPublishedStart(t *testing.T) {
	root := t.TempDir()
	workspaces, err := workspace.NewLocal(filepath.Join(t.TempDir(), "workspaces"), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"empty", "partial"} {
		stage := filepath.Join(root, ".starting-"+suffix)
		if err := os.Mkdir(stage, 0700); err != nil {
			t.Fatal(err)
		}
		if suffix == "partial" {
			if err := os.WriteFile(filepath.Join(stage, ".process-partial"), []byte("{"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	handle := strings.Repeat("a", 64)
	dir := filepath.Join(root, handle)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := saveStatus(dir, Status{Spec: Spec{Handle: handle, Coordinator: "127.0.0.1:1", Slots: 1}, State: "starting"}); err != nil {
		t.Fatal(err)
	}
	m, err := New(root, "/unused/worker", "127.0.0.1", workspaces, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if _, err := New(root, "/unused/worker", "127.0.0.1", workspaces, time.Second); err == nil {
		t.Fatal("two supervisors own one state directory")
	}
	s, err := m.Inspect(handle, false)
	if err != nil || s.State != "interrupted" {
		t.Fatalf("%+v %v", s, err)
	}
	if _, err := m.Start(t.Context(), s.Spec, strings.Repeat("ab", 32)); err == nil {
		t.Fatal("interrupted execution replayed")
	}
}

// A worker that a host starts always gets a build capability, and only
// through its environment.
func TestStartRequiresABuildCapability(t *testing.T) {
	workspaces, err := workspace.NewLocal(filepath.Join(t.TempDir(), "workspaces"), nil)
	if err != nil {
		t.Fatal(err)
	}
	m, err := New(t.TempDir(), "/unused/worker", "127.0.0.1", workspaces, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	spec := Spec{Handle: strings.Repeat("a", 64), Coordinator: "127.0.0.1:1", Slots: 1}
	for _, token := range []string{"", "short", strings.Repeat("A", 64), strings.Repeat("g", 64)} {
		if _, err := m.Start(t.Context(), spec, token); err == nil || !strings.Contains(err.Error(), "capability") {
			t.Fatalf("token %q: %v", token, err)
		}
	}
	token := strings.Repeat("ab", 32)
	if args := strings.Join(m.arguments("/c.json", spec, ""), " "); strings.Contains(args, token) || strings.Contains(args, "token") {
		t.Fatalf("worker arguments carry the capability: %s", args)
	}
}

func TestEndedWorkersLeaveMemoryAndAnExpiredLeaseIsNotRenewed(t *testing.T) {
	root := t.TempDir()
	workspaces, err := workspace.NewLocal(filepath.Join(t.TempDir(), "workspaces"), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Records of workers from an earlier supervisor; after New none of them is active.
	var handles []string
	for _, c := range "abcdef" {
		handle := strings.Repeat(string(c), 64)
		handles = append(handles, handle)
		dir := filepath.Join(root, handle)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		state := map[bool]string{true: "running", false: "stopped"}[c == 'a']
		if err := saveStatus(dir, Status{Spec: Spec{Handle: handle, Coordinator: "127.0.0.1:1", Slots: 1}, State: state}); err != nil {
			t.Fatal(err)
		}
	}
	m, err := New(root, "/unused/worker", "127.0.0.1", workspaces, time.Second, Limits{Workers: 1, Slots: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if len(m.processes) != 0 {
		t.Fatalf("history is in memory: %d records", len(m.processes))
	}
	for i, handle := range handles {
		want := map[bool]string{true: "interrupted", false: "stopped"}[i == 0]
		for _, renew := range []bool{false, true} {
			if s, err := m.Inspect(handle, renew); err != nil || s.State != want || s.LeaseSeconds != 0 {
				t.Fatalf("%s: %+v %v", handle[:1], s, err)
			}
		}
		if s, err := m.Stop(t.Context(), handle); err != nil || s.State != want {
			t.Fatalf("stop of an ended worker: %+v %v", s, err)
		}
	}
	if _, err := m.Inspect(strings.Repeat("0", 64), false); !os.IsNotExist(err) {
		t.Fatalf("unknown handle: %v", err)
	}

	// A running worker whose lease ran out before the expiry loop saw it.
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	handle := strings.Repeat("9", 64)
	if err := os.Mkdir(filepath.Join(root, handle), 0700); err != nil {
		t.Fatal(err)
	}
	p := &process{status: Status{Spec: Spec{Handle: handle, Coordinator: "127.0.0.1:1", Slots: 1}, State: "running", Expires: time.Now().Add(time.Hour)}, input: write, done: make(chan struct{})}
	m.mu.Lock()
	m.processes[handle] = p
	m.mu.Unlock()
	if s, err := m.Inspect(handle, true); err != nil || s.State != "running" || s.LeaseSeconds != 1 {
		t.Fatalf("renewal of a live lease: %+v %v", s, err)
	}
	m.mu.Lock()
	p.status.Expires = time.Now().Add(-time.Millisecond)
	m.mu.Unlock()
	s, err := m.Inspect(handle, true)
	if err != nil || s.State != "stopping" || !strings.Contains(s.Error, "lease expired") {
		t.Fatalf("an expired lease was renewed: %+v %v", s, err)
	}
	// The worker's lifetime pipe is closed, so the worker stops.
	if _, err := write.Write([]byte("x")); err == nil {
		t.Fatal("the lifetime pipe of an expired worker is still open")
	}
	close(p.done)
	m.mu.Lock()
	delete(m.processes, handle)
	m.mu.Unlock()
}

func TestWorkersOfOneMachineShareItsCompilerBound(t *testing.T) {
	workspaces, err := workspace.NewLocal(filepath.Join(t.TempDir(), "workspaces"), nil)
	if err != nil {
		t.Fatal(err)
	}
	spec := Spec{Handle: strings.Repeat("a", 64), Coordinator: "127.0.0.1:1", Slots: 2}
	slots := filepath.Join(t.TempDir(), "host-slots")
	bounded, err := New(t.TempDir(), "/unused/worker", "127.0.0.1", workspaces, time.Second, Limits{Workers: 2, Slots: 8, HostSlotsDir: slots})
	if err != nil {
		t.Fatal(err)
	}
	defer bounded.Close()
	// The worker's own slots are the request's; the bound is the machine's.
	if got := strings.Join(bounded.arguments("/c.json", spec, ""), " "); !strings.Contains(got, "--slots 2 ") || !strings.HasSuffix(got, "--host-slots-dir "+slots+" --host-slots 8") {
		t.Fatal(got)
	}
	free, err := New(t.TempDir(), "/unused/worker", "127.0.0.1", workspaces, time.Second, Limits{Workers: 2, Slots: 8})
	if err != nil {
		t.Fatal(err)
	}
	defer free.Close()
	if got := strings.Join(free.arguments("/c.json", spec, ""), " "); strings.Contains(got, "host-slots") || strings.Contains(got, "restored-inputs") {
		t.Fatal(got)
	}
}

func TestRecordsAndLogsThatABuildShapesAreErrorsOfTheirWorkerAlone(t *testing.T) {
	root := t.TempDir()
	workspaces, err := workspace.NewLocal(filepath.Join(t.TempDir(), "workspaces"), nil)
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	record := func(handle string) Status {
		return Status{Spec: Spec{Handle: handle, Coordinator: "127.0.0.1:1", Slots: 1}, State: "stopped"}
	}
	good, linked, large := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	for _, handle := range []string{good, linked, large} {
		if err := os.Mkdir(filepath.Join(root, handle), 0700); err != nil {
			t.Fatal(err)
		}
		if err := saveStatus(filepath.Join(root, handle), record(handle)); err != nil {
			t.Fatal(err)
		}
	}
	// A record that is a link to a valid record, and a record above the limit.
	if err := os.Rename(filepath.Join(root, linked, "process.json"), outside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, linked, "process.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, large, "process.json"), []byte(`{"spec":{"handle":"`+large+`"}}`+strings.Repeat(" ", maxRecordBytes)), 0600); err != nil {
		t.Fatal(err)
	}
	// The log of the good worker is a link.
	if err := os.Symlink(outside, filepath.Join(root, good, "worker.log")); err != nil {
		t.Fatal(err)
	}
	m, err := New(root, "/unused/worker", "127.0.0.1", workspaces, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if s, err := m.Inspect(good, false); err != nil || s.State != "stopped" {
		t.Fatalf("%+v %v", s, err)
	}
	for _, handle := range []string{linked, large} {
		if _, err := m.Inspect(handle, false); err == nil {
			t.Fatalf("%s: the record is read", handle[:1])
		}
	}
	if f, err := m.Log(good); !errors.Is(err, os.ErrNotExist) {
		if f != nil {
			f.Close()
		}
		t.Fatalf("a log that is a link is opened: %v", err)
	}
	// DeleteLog deletes the log of an ended worker and keeps its record.
	if err := os.Remove(filepath.Join(root, good, "worker.log")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, good, "worker.log"), []byte("worker line\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if f, err := m.Log(good); err != nil {
		t.Fatal(err)
	} else {
		f.Close()
	}
	for range 2 {
		if err := m.DeleteLog(good); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Log(good); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the log stays: %v", err)
	}
	if s, err := m.Inspect(good, false); err != nil || s.State != "stopped" {
		t.Fatalf("the record is gone: %+v %v", s, err)
	}
	// A worker that has not ended keeps its log.
	running := strings.Repeat("d", 64)
	if err := os.Mkdir(filepath.Join(root, running), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, running, "worker.log"), []byte("working\n"), 0600); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.processes[running] = &process{status: Status{Spec: Spec{Handle: running}, State: "running"}, done: make(chan struct{})}
	m.mu.Unlock()
	if err := m.DeleteLog(running); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, running, "worker.log")); err != nil {
		t.Fatal("the log of a running worker is deleted: ", err)
	}
	m.mu.Lock()
	delete(m.processes, running)
	m.mu.Unlock()
}

// The record of an ended worker goes after diskspace.RecordLifetime.
func TestRemoveEndedKeepsRecentRecords(t *testing.T) {
	root := t.TempDir()
	workspaces, err := workspace.NewLocal(filepath.Join(t.TempDir(), "workspaces"), nil)
	if err != nil {
		t.Fatal(err)
	}
	dirs := map[string]string{}
	for name, letter := range map[string]string{"old": "a", "recent": "b"} {
		handle := strings.Repeat(letter, 64)
		dirs[name] = filepath.Join(root, handle)
		if err := os.Mkdir(dirs[name], 0700); err != nil {
			t.Fatal(err)
		}
		if err := saveStatus(dirs[name], Status{Spec: Spec{Handle: handle, Coordinator: "127.0.0.1:1", Slots: 1}, State: "exited"}); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-diskspace.RecordLifetime - time.Hour)
	if err := os.Chtimes(filepath.Join(dirs["old"], "process.json"), past, past); err != nil {
		t.Fatal(err)
	}
	m, err := New(root, "/unused/worker", "127.0.0.1", workspaces, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if removed, err := m.RemoveEnded(); err != nil || removed != 1 {
		t.Fatal(removed, err)
	}
	if _, err := os.Stat(dirs["old"]); !os.IsNotExist(err) {
		t.Fatal("an old record stayed", err)
	}
	if _, err := os.Stat(dirs["recent"]); err != nil {
		t.Fatal("a recent record went", err)
	}
}

// An interrupted removal leaves a directory that is not a handle, and a
// crashed start leaves a stage. A handle directory can also lack a record.
// New starts and deletes the stage, and RemoveEnded deletes the directories
// at its next pass.
func TestRemoveEndedAfterAnInterruptedRemoval(t *testing.T) {
	root := t.TempDir()
	workspaces, err := workspace.NewLocal(filepath.Join(t.TempDir(), "workspaces"), nil)
	if err != nil {
		t.Fatal(err)
	}
	// RemoveAll was interrupted after it deleted the record.
	left := filepath.Join(root, removedPrefix+strings.Repeat("a", 64))
	if err := os.MkdirAll(filepath.Join(left, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(left, "worker.log"), []byte("log\n"), 0600); err != nil {
		t.Fatal(err)
	}
	handle := strings.Repeat("b", 64)
	dir := filepath.Join(root, handle)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := saveStatus(dir, Status{Spec: Spec{Handle: handle, Coordinator: "127.0.0.1:1", Slots: 1}, State: "exited"}); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-diskspace.RecordLifetime - time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "process.json"), past, past); err != nil {
		t.Fatal(err)
	}
	recordless := filepath.Join(root, strings.Repeat("c", 64))
	if err := os.Mkdir(recordless, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(recordless, "worker.log"), []byte("log\n"), 0600); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(root, startingPrefix+"123")
	if err := os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "process.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	m, err := New(root, "/unused/worker", "127.0.0.1", workspaces, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if exists(recordless) || exists(stage) {
		t.Fatal("New kept a handle directory without a record or a stage")
	}
	if removed, err := m.RemoveEnded(); err != nil || removed != 1 {
		t.Fatal(removed, err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != "agent.lock" {
			t.Errorf("%s stayed", entry.Name())
		}
	}
	if removed, err := m.RemoveEnded(); err != nil || removed != 0 {
		t.Fatal(removed, err)
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// Another host sends the lease, so a caller must get a usable duration or an
// error for each value.
func TestLeaseRange(t *testing.T) {
	for seconds, want := range map[float64]time.Duration{0.6: 600 * time.Millisecond, 30: 30 * time.Second, 1800: MaxLease} {
		if got, err := (Status{LeaseSeconds: seconds}).Lease(); err != nil || got != want {
			t.Errorf("%g: %s %v", seconds, got, err)
		}
	}
	for _, seconds := range []float64{0, -1, 3e-9, 1801, 1e300, math.NaN()} {
		if got, err := (Status{LeaseSeconds: seconds}).Lease(); err == nil {
			t.Errorf("%g accepted as %s", seconds, got)
		}
	}
}
