package buildrun

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/frontend/frontendtest"
	"github.com/mathlib-initiative/cuenca/go/internal/hostexec"
	"github.com/mathlib-initiative/cuenca/go/internal/prep"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls/servicetlstest"
	"github.com/mathlib-initiative/cuenca/go/internal/supervision"
	"github.com/mathlib-initiative/cuenca/go/internal/worker"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

// The test executable runs the real worker and a host in separate
// processes. Fake Lake scripts control completion and cancellation.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "--test-host" {
		workspaces, err := workspace.NewLocal(os.Args[3], workspace.GitRecipe(filepath.Join(filepath.Dir(os.Args[3]), "git-mirrors")))
		if err != nil {
			panic(err)
		}
		exe, _ := os.Executable()
		manager, err := hostexec.New(os.Args[2], exe, "127.0.0.1", workspaces, time.Minute)
		if err != nil {
			panic(err)
		}
		if _, err = manager.Start(context.Background(), hostexec.Spec{Handle: os.Args[4], Coordinator: "127.0.0.1:1", Slots: 1}, strings.Repeat("ab", 32)); err != nil {
			panic(err)
		}
		fmt.Println("started")
		select {}
	}
	if len(os.Args) > 1 && os.Args[1] == "--workspace-file" {
		f := flag.NewFlagSet("test-worker", flag.ExitOnError)
		cfg := worker.Config{}
		f.StringVar(&cfg.DescriptionFile, "workspace-file", "", "")
		f.StringVar(&cfg.GRPCAddr, "grpc-addr", "", "")
		f.StringVar(&cfg.BlobAddr, "blob-addr", "", "")
		f.StringVar(&cfg.CoordinatorAddr, "coordinator-addr", "", "")
		f.IntVar(&cfg.Slots, "slots", 1, "")
		f.StringVar(&cfg.AdvertiseHost, "advertise-host", "", "")
		f.BoolVar(&cfg.HeadWorker, "head-workspace", false, "")
		f.StringVar(&cfg.HostSlotsDir, "host-slots-dir", "", "")
		f.IntVar(&cfg.HostSlots, "host-slots", 0, "")
		supervised := f.Bool("supervised-stdin", false, "")
		_ = f.Parse(os.Args[1:])
		// As cmd/worker: the capability comes from the environment only.
		cfg.BuildToken = os.Getenv(worker.BuildTokenVariable)
		os.Unsetenv(worker.BuildTokenVariable)
		if *supervised && cfg.BuildToken == "" {
			fmt.Fprintln(os.Stderr, "a supervised worker needs the build capability")
			os.Exit(2)
		}
		w, err := worker.New(cfg, nil)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer cancel()
		if *supervised {
			go supervision.Watch(os.Stdin, cancel)
		}
		if err := w.Serve(ctx); err != nil && !errors.Is(err, context.Canceled) {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		return
	}
	os.Exit(m.Run())
}

func file(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0700); err != nil {
		t.Fatal(err)
	}
}

func setup(t *testing.T, script string) (Config, *workspace.Local) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	source, tc := filepath.Join(base, "source"), filepath.Join(base, "tc", "default")
	frontendtest.Install(t, tc)
	file(t, filepath.Join(source, "lakefile.toml"), "name = \"sample\"\n")
	file(t, filepath.Join(source, "lake-manifest.json"), `{"version":"1.2.0","packages":[]}`)
	file(t, filepath.Join(source, "Main.lean"), "dirty source\n")
	// These scheduler fixtures simulate successful no-change builds.
	// Emit a version row when the driver requests an output map.
	script = `case "$*" in
  *"build -o "*) if [ "$1" = build ]; then map=$3; else map=$4; fi
    echo '"2026-03-17"' > "$map";;
esac
` + script
	for _, name := range []string{"lean", "lake"} {
		file(t, filepath.Join(tc, "bin", name), "#!/bin/sh\nif [ \"$1\" = --version ]; then echo test-version; exit; fi\n"+script+"\n")
	}
	bundle := filepath.Join(base, "bundle.tar")
	digest, err := prep.CaptureRecipe(t.Context(), source, bundle)
	if err != nil {
		t.Fatal(err)
	}
	p, err := workspace.NewLocal(filepath.Join(base, "workspaces"), workspace.GitRecipe(filepath.Join(base, "git-mirrors")))
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// The build calls its worker hosts with the identity of a head.
	identity := servicetlstest.New(t, servicetls.ServiceHost).TLS
	return Config{Workspaces: p, Spec: workspace.Spec{Version: workspace.Version, AttemptID: "build", ParticipantID: "head", Source: workspace.Source{Format: prep.RecipeFormat, Location: bundle, SHA256: digest}, ToolchainRoot: tc, CacheKey: strings.Repeat("a", 64), ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"}, Directory: filepath.Join(base, "result"), WorkerBinary: exe, StubBinary: exe, Workers: 2, Slots: 1, ReadyTimeout: 10 * time.Second, Identity: identity}, p
}

func TestBuildOutcomeOutputsAndCleanup(t *testing.T) {
	for _, exit := range []int{0, 1, 75} {
		t.Run(fmt.Sprint(exit), func(t *testing.T) {
			cfg, p := setup(t, fmt.Sprintf("mkdir -p .lake/build; cat Main.lean > .lake/build/output; exit %d", exit))
			r, err := Run(t.Context(), cfg)
			if (err != nil) != (exit != 0) || r.BuildExitCode == nil || *r.BuildExitCode != exit || !r.Cleanup {
				t.Fatalf("result %+v, %v", r, err)
			}
			for _, handle := range r.Handles {
				record, err := p.Inspect(t.Context(), handle)
				if err != nil || record.State != "released" {
					t.Fatalf("not released: %+v %v", record, err)
				}
			}
			f, err := os.Open(r.Artifacts)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			tr := tar.NewReader(f)
			found := false
			for {
				h, err := tr.Next()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				if h.Name == "build/output" {
					b, _ := io.ReadAll(tr)
					found = string(b) == "dirty source\n"
				}
			}
			if !found {
				t.Fatal("output was deleted before capture")
			}
		})
	}
}

// lockedBuffer is a standard error that the build's goroutines can share.
type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestResultRecordsHeadPreparationTimes(t *testing.T) {
	cfg, _ := setup(t, "mkdir -p .lake/build; cat Main.lean > .lake/build/output")
	stderr := &lockedBuffer{}
	cfg.Stderr = stderr
	if _, err := Run(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(cfg.Directory, "result.json"))
	if err != nil {
		t.Fatal(err)
	}
	var persisted Result
	if err := json.Unmarshal(data, &persisted); err != nil || persisted.Preparation == nil {
		t.Fatalf("result has no preparation times: %s, %v", data, err)
	}
	times := persisted.Preparation
	steps, outer := map[string]int{}, 0.0
	for _, s := range times.HeadWorkspaceSteps {
		steps[s.Name] = s.Count
		switch s.Name {
		case "lock", "workspace_data", "materialize", "declared_builds", "publish":
			outer += s.Seconds // the workspace manager's own steps do not overlap
		}
	}
	// The fixture is a plain package: no Git base, so no mirror step.
	for _, name := range []string{"lock", "workspace_data", "materialize", "source_receive", "overlay", "finish", "declared_builds", "publish"} {
		if steps[name] != 1 {
			t.Fatalf("head workspace step %s missing: %+v", name, times.HeadWorkspaceSteps)
		}
	}
	if steps["git_fetch"] != 0 || steps["git_mirror"] != 0 || times.HeadDependenciesSteps != nil {
		t.Fatalf("unexpected steps: %+v", times)
	}
	if times.SetupSeconds < 0 || times.WorkersSeconds < 0 || outer > times.HeadWorkspaceSeconds+0.01 {
		t.Fatalf("steps exceed the head workspace time: %+v", times)
	}
	if !strings.Contains(stderr.String(), "cuenca: head workspace prepared workspace_s=") {
		t.Fatalf("no summary line on standard error: %q", stderr.String())
	}
}

func TestCancellationStopsHeadAndWorkers(t *testing.T) {
	cfg, p := setup(t, "echo started > .lake/build-started; sleep 100")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan Result, 1)
	go func() { r, _ := Run(ctx, cfg); finished <- r }()
	wait(t, func() bool {
		r, err := p.Inspect(t.Context(), cfg.Spec.Handle())
		if err != nil || r.State != "ready" {
			return false
		}
		_, err = os.Stat(filepath.Join(filepath.Dir(r.DescriptionFile), "workspace/.lake/build-started"))
		return err == nil
	})
	cancel()
	select {
	case r := <-finished:
		if r.State != "cancelled" || !r.Cleanup || r.BuildExitCode != nil {
			t.Fatalf("cancellation result: %+v", r)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("cancellation did not stop execution")
	}
}

func TestOutputTimeoutRetainsHeadForRecovery(t *testing.T) {
	cfg, workspaces := setup(t, "mkdir -p .lake/build; echo completed > .lake/build/output")
	cfg.OutputTimeout = time.Nanosecond
	result, err := Run(t.Context(), cfg)
	if err == nil || !strings.Contains(err.Error(), "capture head outputs") || result.State != "failed" || result.Cleanup || result.Artifacts != "" {
		t.Fatalf("result %+v, error %v", result, err)
	}
	data, readErr := os.ReadFile(filepath.Join(cfg.Directory, "result.json"))
	var persisted Result
	if readErr != nil || json.Unmarshal(data, &persisted) != nil || persisted.State != "failed" || persisted.Error != result.Error {
		t.Fatalf("persisted outcome does not report export failure: %s, %v", data, readErr)
	}
	if result.BuildExitCode == nil || *result.BuildExitCode != 0 {
		t.Fatalf("head did not finish: %+v", result)
	}
	for i, handle := range result.Handles {
		record, err := workspaces.Inspect(t.Context(), handle)
		if err != nil {
			t.Fatal(err)
		}
		expected := "released"
		if i == 0 {
			expected = "ready"
			c, err := buildcontext.Load(record.DescriptionFile)
			if err != nil {
				t.Fatal(err)
			}
			if contents, err := os.ReadFile(filepath.Join(c.LakeDir, "build/output")); err != nil || string(contents) != "completed\n" {
				t.Fatalf("lost recoverable output: %q, %v", contents, err)
			}
		}
		if record.State != expected {
			t.Fatalf("participant %d: state %s, want %s", i, record.State, expected)
		}
	}
}

func TestPartialPreparationAndIdentityConflict(t *testing.T) {
	cfg, p := setup(t, "exit 0")
	root := filepath.Join(filepath.Dir(cfg.Directory), "partial-workspaces")
	partial, err := workspace.NewLocal(root, func(ctx context.Context, r workspace.Spec, dest string) (buildcontext.Description, error) {
		if r.ParticipantID == "worker-1" {
			return buildcontext.Description{}, errors.New("injected preparation failure")
		}
		return workspace.GitRecipe(filepath.Join(filepath.Dir(cfg.Directory), "git-mirrors"))(ctx, r, dest)
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Workspaces = partial
	r, err := Run(t.Context(), cfg)
	if err == nil || !r.Cleanup {
		t.Fatalf("partial failure: %+v %v", r, err)
	}
	for _, handle := range r.Handles[:2] {
		record, err := partial.Inspect(t.Context(), handle)
		if err != nil || record.State != "released" {
			t.Fatalf("partial preparation leaked: %+v %v", record, err)
		}
	}
	existing, err := p.Prepare(t.Context(), cfg.Spec)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Workspaces = p
	cfg.Directory += "-conflict"
	cfg.Spec.CacheKey = strings.Repeat("b", 64)
	if _, err := Run(t.Context(), cfg); err == nil {
		t.Fatal("conflicting build accepted")
	}
	if _, err := os.Stat(existing.DescriptionFile); err != nil {
		t.Fatal("deleted the conflicting caller's workspace")
	}
	if _, err := p.Release(t.Context(), existing.Handle); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerStartupFailureCleansPreparedWorkspaces(t *testing.T) {
	cfg, p := setup(t, "exit 0")
	broken := filepath.Join(filepath.Dir(cfg.Directory), "broken-worker")
	file(t, broken, "#!/bin/sh\nexit 19\n")
	cfg.WorkerBinary = broken
	r, err := Run(t.Context(), cfg)
	if err == nil || !r.Cleanup || r.BuildExitCode != nil {
		t.Fatalf("worker failure: %+v %v", r, err)
	}
	for _, handle := range r.Handles {
		record, err := p.Inspect(t.Context(), handle)
		if err != nil || record.State != "released" {
			t.Fatalf("leaked startup: %+v %v", record, err)
		}
	}
}

func TestConcurrentBuildsShareManagerWithPrivateProcesses(t *testing.T) {
	a, workspaces := setup(t, "mkdir -p .lake/build; sleep 0.2; cat Main.lean > .lake/build/output")
	b, _ := setup(t, "mkdir -p .lake/build; sleep 0.2; cat Main.lean > .lake/build/output")
	a.Spec.AttemptID = "edit-a"
	b.Spec.AttemptID = "edit-b"
	b.Workspaces = workspaces
	source := filepath.Join(filepath.Dir(b.Directory), "source")
	file(t, filepath.Join(source, "Main.lean"), "second edit\n")
	b.Spec.Source.Location = filepath.Join(filepath.Dir(b.Directory), "second.tar")
	var err error
	b.Spec.Source.SHA256, err = prep.CaptureRecipe(t.Context(), source, b.Spec.Source.Location)
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		result Result
		err    error
	}
	completed := make(chan outcome, 2)
	for _, cfg := range []Config{a, b} {
		go func() { r, err := Run(t.Context(), cfg); completed <- outcome{r, err} }()
	}
	seen := map[string]bool{}
	for range 2 {
		o := <-completed
		if o.err != nil || o.result.State != "succeeded" || !o.result.Cleanup {
			t.Fatalf("concurrent build: %+v %v", o.result, o.err)
		}
		f, err := os.Open(o.result.Artifacts)
		if err != nil {
			t.Fatal(err)
		}
		tr := tar.NewReader(f)
		for {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if h.Name == "build/output" {
				data, err := io.ReadAll(tr)
				want := "dirty source\n"
				if o.result.AttemptID == "edit-b" {
					want = "second edit\n"
				}
				if err != nil || string(data) != want {
					t.Fatalf("mixed snapshots: %q, %v", data, err)
				}
				seen[o.result.AttemptID] = true
			}
		}
		f.Close()
	}
	if len(seen) != 2 {
		t.Fatal("missing outputs")
	}
}

func wait(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if ready() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out")
}

// The build sets TMPDIR under its result directory for Lake and the stubs,
// and removes it on success, failure and cancellation.
func TestBuildTMPDIRUnderResultDirectory(t *testing.T) {
	record := `mkdir -p .lake/build; printf '%s' "$TMPDIR" > .lake/build/tmpdir; echo scratch > "$TMPDIR/scratch"; test -s "$TMPDIR/scratch"`
	for _, tc := range []struct {
		name, script string
		exit         int
	}{
		{"success", record, 0},
		{"failure", record + "; exit 3", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _ := setup(t, tc.script)
			r, err := Run(t.Context(), cfg)
			if (err != nil) != (tc.exit != 0) || r.BuildExitCode == nil || *r.BuildExitCode != tc.exit || !r.Cleanup {
				t.Fatalf("result %+v, %v", r, err)
			}
			want := filepath.Join(cfg.Directory, "tmp")
			if got := artifactEntry(t, r.Artifacts, "build/tmpdir"); got != want {
				t.Fatalf("Lake saw TMPDIR %q, want %q", got, want)
			}
			if _, err := os.Stat(want); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("TMPDIR remains after the build: %v", err)
			}
		})
	}
	t.Run("cancellation", func(t *testing.T) {
		cfg, p := setup(t, `echo scratch > "$TMPDIR/scratch"; echo started > .lake/build-started; sleep 100`)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		finished := make(chan Result, 1)
		go func() { r, _ := Run(ctx, cfg); finished <- r }()
		tmp := filepath.Join(cfg.Directory, "tmp")
		wait(t, func() bool {
			r, err := p.Inspect(t.Context(), cfg.Spec.Handle())
			if err != nil || r.State != "ready" {
				return false
			}
			_, err = os.Stat(filepath.Join(filepath.Dir(r.DescriptionFile), "workspace/.lake/build-started"))
			return err == nil
		})
		if _, err := os.Stat(filepath.Join(tmp, "scratch")); err != nil {
			t.Fatalf("Lake did not write under the build TMPDIR: %v", err)
		}
		cancel()
		select {
		case r := <-finished:
			if r.State != "cancelled" || !r.Cleanup {
				t.Fatalf("cancellation result: %+v", r)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("cancellation did not stop execution")
		}
		if _, err := os.Stat(tmp); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("TMPDIR remains after cancellation: %v", err)
		}
	})
}

func artifactEntry(t *testing.T, archive, name string) string {
	t.Helper()
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			t.Fatalf("%s is not in %s", name, archive)
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Name == name {
			b, err := io.ReadAll(tr)
			if err != nil {
				t.Fatal(err)
			}
			return string(b)
		}
	}
}

type retainFailingWorkspace struct{ *workspace.Local }

func (p retainFailingWorkspace) Retain(context.Context, string) error { return syscall.ENOSPC }

func TestRetainFailurePreservesHeadWithoutClaimingRetention(t *testing.T) {
	cfg, local := setup(t, "mkdir -p .lake/build; echo completed > .lake/build/output")
	cfg.Output = OutputHead
	cfg.Workspaces = retainFailingWorkspace{local}
	result, err := Run(t.Context(), cfg)
	if !errors.Is(err, syscall.ENOSPC) || result.State != "failed" || result.Failure != FailureOutputs || result.Cleanup || result.HeadRetained || !result.HeadRecoveryRequired {
		t.Fatalf("result %+v, error %v", result, err)
	}
	if result.BuildExitCode == nil || *result.BuildExitCode != 0 || !strings.Contains(result.CleanupError, "stays for recovery") {
		t.Fatalf("lost compiler outcome or recovery evidence: %+v", result)
	}
	for i, handle := range result.Handles {
		record, inspectErr := local.Inspect(t.Context(), handle)
		if inspectErr != nil {
			t.Fatal(inspectErr)
		}
		if i > 0 {
			if record.State != "released" {
				t.Fatalf("worker was not released: %+v", record)
			}
			continue
		}
		if record.State != "ready" || record.Retained {
			t.Fatalf("head was deleted or falsely retained: %+v", record)
		}
		description, loadErr := buildcontext.Load(record.DescriptionFile)
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		content, readErr := os.ReadFile(filepath.Join(description.LakeDir, "build/output"))
		if readErr != nil || string(content) != "completed\n" {
			t.Fatalf("recoverable output lost: %q, %v", content, readErr)
		}
	}
	data, readErr := os.ReadFile(filepath.Join(cfg.Directory, "result.json"))
	var saved Result
	if readErr != nil || json.Unmarshal(data, &saved) != nil || saved.Cleanup || saved.HeadRetained || !saved.HeadRecoveryRequired || saved.Failure != FailureOutputs || saved.CleanupError != result.CleanupError {
		t.Fatalf("invalid durable result: %s, %v", data, readErr)
	}
}

func TestKeepHead(t *testing.T) {
	cfg, p := setup(t, "mkdir -p .lake/build; cat Main.lean >> .lake/build/output")
	cfg.Output = OutputHead
	first, err := Run(t.Context(), cfg)
	if err != nil || first.State != "succeeded" || !first.HeadRetained || first.Artifacts != "" || !first.Cleanup {
		t.Fatalf("first: %+v, %v", first, err)
	}
	if _, err := os.Stat(filepath.Join(cfg.Directory, "artifacts.tar")); !os.IsNotExist(err) {
		t.Fatal("a retained head was archived")
	}
	for i, handle := range first.Handles {
		record, err := p.Inspect(t.Context(), handle)
		want := map[bool]string{true: "ready", false: "released"}[i == 0]
		if err != nil || record.State != want {
			t.Fatalf("handle %d: %+v %v", i, record, err)
		}
	}
}

func TestHeadWorkerOnHeadFilesKeepsTheHead(t *testing.T) {
	// No separate worker: the head worker registers, and the build keeps
	// its head with the outputs in place.
	cfg, p := setup(t, "mkdir -p .lake/build; cat Main.lean >> .lake/build/output")
	cfg.Workers, cfg.HeadWorkerSlots, cfg.Output = 0, 2, OutputHead
	first, err := Run(t.Context(), cfg)
	if err != nil || first.State != "succeeded" || !first.HeadRetained || len(first.Handles) != 1 {
		t.Fatalf("first: %+v, %v", first, err)
	}
	if b, err := os.ReadFile(filepath.Join(cfg.Directory, "worker-head.log")); err != nil || !strings.Contains(string(b), "registered") {
		t.Fatalf("head worker did not register: %s %v", b, err)
	}
	if record, err := p.Inspect(t.Context(), first.Handles[0]); err != nil || record.State != "ready" || !record.Retained {
		t.Fatalf("kept head: %+v %v", record, err)
	}
}

func TestKilledBuildDoesNotRetainItsHead(t *testing.T) {
	cfg, p := setup(t, "mkdir -p .lake/build; echo started > .lake/build-started; sleep 100")
	cfg.Output = OutputHead
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan Result, 1)
	go func() { r, _ := Run(ctx, cfg); finished <- r }()
	wait(t, func() bool {
		r, err := p.Inspect(t.Context(), cfg.Spec.Handle())
		if err != nil || r.State != "ready" {
			return false
		}
		_, err = os.Stat(filepath.Join(filepath.Dir(r.DescriptionFile), "workspace/.lake/build-started"))
		return err == nil
	})
	cancel()
	select {
	case r := <-finished:
		if r.State != "cancelled" || r.HeadRetained || !r.Cleanup {
			t.Fatalf("a killed build kept its head: %+v", r)
		}
		if record, err := p.Inspect(t.Context(), r.Handles[0]); err != nil || record.State != "released" {
			t.Fatalf("head not released: %+v %v", record, err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("cancellation did not stop execution")
	}
}

func TestFailedBuildKeepsItsHeadOnRequest(t *testing.T) {
	// Lake ran to its end and one of its jobs failed: the head stays, with
	// what the build made, for publication of the modules that passed.
	cfg, p := setup(t, "mkdir -p .lake/build; echo partial > .lake/build/output; exit 1")
	cfg.Output, cfg.KeepFailedHead = OutputHead, true
	r, err := Run(t.Context(), cfg)
	if err == nil || r.State != "failed" || r.Failure != FailureBuild || !r.HeadRetained || r.Artifacts != "" || !r.Cleanup {
		t.Fatalf("failed build with keep-failed-head: %+v, %v", r, err)
	}
	record, err := p.Inspect(t.Context(), r.Handles[0])
	if err != nil || record.State != "ready" {
		t.Fatalf("head of a failed build: %+v %v", record, err)
	}
	if b, err := os.ReadFile(filepath.Join(filepath.Dir(record.DescriptionFile), "workspace/.lake/build/output")); err != nil || string(b) != "partial\n" {
		t.Fatalf("outputs of the kept head: %q %v", b, err)
	}
	// A job that ended with an executor error is no outcome of the sources;
	// the head stays all the same, because Lake ran to its end.
	cfg, p = setup(t, "mkdir -p .lake/build; echo partial > .lake/build/output; echo 71 manifest >> \"$LAKE_DIST_FAULT_LOG\"; exit 1")
	cfg.Output, cfg.KeepFailedHead = OutputHead, true
	r, err = Run(t.Context(), cfg)
	if err == nil || r.State != "failed" || r.Reason != ReasonExecutor || !r.HeadRetained {
		t.Fatalf("executor fault with keep-failed-head: %+v, %v", r, err)
	}
	// The option is for the kept head alone.
	cfg, _ = setup(t, "true")
	cfg.Output, cfg.KeepFailedHead = OutputNone, true
	if _, err := Run(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "only with the output") {
		t.Fatalf("keep-failed-head without the head output: %v", err)
	}
	// A build that is stopped in the middle keeps nothing, with the option too.
	cfg, p = setup(t, "mkdir -p .lake/build; echo started > .lake/build-started; sleep 100")
	cfg.Output, cfg.KeepFailedHead = OutputHead, true
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan Result, 1)
	go func() { r, _ := Run(ctx, cfg); finished <- r }()
	wait(t, func() bool {
		r, err := p.Inspect(t.Context(), cfg.Spec.Handle())
		if err != nil || r.State != "ready" {
			return false
		}
		_, err = os.Stat(filepath.Join(filepath.Dir(r.DescriptionFile), "workspace/.lake/build-started"))
		return err == nil
	})
	cancel()
	select {
	case r := <-finished:
		if r.State != "cancelled" || r.HeadRetained {
			t.Fatalf("a stopped build kept its head: %+v", r)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("cancellation did not stop execution")
	}
}

func TestFailedBuildKeepsNoHeadAndNoArchiveOnRequest(t *testing.T) {
	cfg, p := setup(t, "mkdir -p .lake/build; echo partial > .lake/build/output; exit 1")
	cfg.Output = OutputHead
	r, err := Run(t.Context(), cfg)
	if err == nil || r.State != "failed" || r.HeadRetained || r.Artifacts != "" || !r.Cleanup {
		t.Fatalf("failed build with keep-head: %+v, %v", r, err)
	}
	if record, err := p.Inspect(t.Context(), r.Handles[0]); err != nil || record.State != "released" {
		t.Fatalf("head of a failed build not released: %+v %v", record, err)
	}
	// A successful build that wants only its log and exit code writes no archive.
	cfg, p = setup(t, "mkdir -p .lake/build; echo done > .lake/build/output")
	cfg.Output = OutputNone
	r, err = Run(t.Context(), cfg)
	if err != nil || r.State != "succeeded" || r.Artifacts != "" || r.HeadRetained || !r.Cleanup {
		t.Fatalf("no-archive build: %+v, %v", r, err)
	}
	if _, err := os.Stat(filepath.Join(cfg.Directory, "artifacts.tar")); !os.IsNotExist(err) {
		t.Fatal("archive written despite the output mode")
	}
	if record, err := p.Inspect(t.Context(), r.Handles[0]); err != nil || record.State != "released" {
		t.Fatalf("head not released: %+v %v", record, err)
	}
}

func TestUnrecordedOutputsAreFound(t *testing.T) {
	ws := t.TempDir()
	// C exists before the build starts. Everything else appears during it.
	file(t, filepath.Join(ws, ".lake/build/lib/C.olean"), "x")
	time.Sleep(30 * time.Millisecond)
	epoch := time.Now()
	time.Sleep(30 * time.Millisecond)
	for _, path := range []string{".lake/build/lib/A.olean", ".lake/build/lib/B.olean", ".lake/build/lib/A.trace", ".lake/build/ir/A.setup.json",
		".lake/build/lib/libFoo.so", "Main.lean", ".lake/build/lib/.artifact-123"} {
		file(t, filepath.Join(ws, path), "x")
	}
	// An unpacked archive restores old modification times; the file is new all the same.
	old := epoch.Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(ws, ".lake/build/lib/libFoo.so"), old, old); err != nil {
		t.Fatal(err)
	}
	producedLog := filepath.Join(t.TempDir(), "produced.log")
	file(t, producedLog, "\n"+filepath.Join(ws, ".lake/build/lib/A.olean")+"\n")
	// A temporary file of an artifact download is no output.
	// A declared build directory that no build wrote to is passed over.
	stray, err := unrecordedOutputs([]string{filepath.Join(ws, ".lake/build"), filepath.Join(ws, "absent/.lake/build")}, producedLog, epoch)
	want := []string{filepath.Join(ws, ".lake/build/lib/B.olean"), filepath.Join(ws, ".lake/build/lib/libFoo.so")}
	if err != nil || len(stray) != 2 || stray[0] != want[0] || stray[1] != want[1] {
		t.Fatalf("stray %v, %v", stray, err)
	}
}
