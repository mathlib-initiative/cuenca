package attemptrun

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/frontend/frontendtest"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls/servicetlstest"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/btrfs"
	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	"github.com/mathlib-initiative/cuenca/go/internal/hoststate"
	"github.com/mathlib-initiative/cuenca/go/internal/prep"
	"github.com/mathlib-initiative/cuenca/go/internal/supervision"
	"github.com/mathlib-initiative/cuenca/go/internal/worker"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

// The test executable is also the worker of the builds, in separate
// processes. A script in the place of Lake decides how a build ends.
func TestMain(m *testing.M) {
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
		cfg.BuildToken = os.Getenv(worker.BuildTokenVariable)
		_ = os.Unsetenv(worker.BuildTokenVariable)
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

const environment = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// machine is the state of one machine with an accepted attempt, and the
// build settings that its deployment gives every attempt.
func machine(t *testing.T, script string, change func(*attempt.Spec)) (hoststate.Layout, *attempt.Store, buildrun.Config) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	layout := hoststate.Layout(filepath.Join(base, "state"))
	source, tc := filepath.Join(base, "source"), filepath.Join(base, "tc", "default")
	frontendtest.Install(t, tc)
	file(t, filepath.Join(source, "lakefile.toml"), "name = \"sample\"\n")
	file(t, filepath.Join(source, "lake-manifest.json"), `{"version":"1.2.0","packages":[]}`)
	file(t, filepath.Join(source, "Main.lean"), "source\n")
	for _, name := range []string{"lean", "lake"} {
		file(t, filepath.Join(tc, "bin", name), "#!/bin/sh\nif [ \"$1\" = --version ]; then echo test-version; exit; fi\n"+script+"\n")
	}
	bundle := filepath.Join(base, "bundle.tar")
	digest, err := prep.CaptureRecipe(t.Context(), source, bundle)
	if err != nil {
		t.Fatal(err)
	}
	// The caller of the attempt stored the source object on the machine.
	if err := os.MkdirAll(layout.Sources(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(bundle, layout.Source(digest)); err != nil {
		t.Fatal(err)
	}
	store, err := attempt.Open(layout.Attempts())
	if err != nil {
		t.Fatal(err)
	}
	spec := attempt.Spec{Version: attempt.Version, Name: "r-a1", SourceFormat: prep.RecipeFormat, SourceSHA256: digest, CacheKey: environment,
		LakeArguments: []string{"Sample", "--wfail"}, DeadlineSeconds: 600, ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
	}
	if change != nil {
		change(&spec)
	}
	if _, err := store.Accept(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	workspaces, err := workspace.NewLocal(layout.Workspaces(), workspace.GitRecipe(layout.Mirrors()))
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return layout, store, buildrun.Config{Toolchains: buildcontext.ToolchainTable{"test/lean:v1": {CacheKey: environment, SHA256: strings.Repeat("d", 64), Directory: filepath.Dir(tc)}}, Workspaces: workspaces, WorkerBinary: exe, StubBinary: exe, Workers: 1, Slots: 1, ReadyTimeout: 10 * time.Second,
		Identity: servicetlstest.New(t, servicetls.ServiceHost).TLS,
		Spec: workspace.Spec{Version: workspace.Version, ParticipantID: workspace.HeadParticipant, ToolchainRoot: tc, CacheKey: environment,
			Source: workspace.Source{Format: prep.RecipeFormat}, ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
		}}
}

func ended(t *testing.T, store *attempt.Store) buildrun.Result {
	t.Helper()
	status, err := store.Inspect("r-a1")
	if err != nil || status.State != attempt.StateEnded {
		t.Fatalf("%+v %v", status, err)
	}
	var result buildrun.Result
	if status.Result != nil {
		if err := json.Unmarshal(status.Result, &result); err != nil {
			t.Fatal(err)
		}
	}
	return result
}

// Without the identity of the build, Run takes no attempt.
func TestAttemptNeedsTheIdentity(t *testing.T) {
	layout, store, cfg := machine(t, `echo "lake $*"`, nil)
	cfg.Identity = tls.Certificate{}
	if _, err := Run(t.Context(), layout, "r-a1", "", cfg, nil); err == nil {
		t.Fatal("an attempt ran without the identity")
	}
	if status, err := store.Inspect("r-a1"); err != nil || status.State != attempt.StateStarting {
		t.Fatalf("the attempt was taken: %+v %v", status, err)
	}
}

func TestAttemptRunsItsBuildAndLeavesTheResultForTheHostService(t *testing.T) {
	layout, store, cfg := machine(t, `echo "lake $*"`, nil)
	var build buildrun.Config
	result, err := Run(t.Context(), layout, "r-a1", "", cfg, func(c buildrun.Config) { build = c })
	if err != nil || result.State != "succeeded" || result.AttemptID != "r-a1" {
		t.Fatalf("%+v %v", result, err)
	}
	if result.Frontend != "default" || build.Frontend != result.Frontend {
		t.Fatalf("build frontend %q, result %q", build.Frontend, result.Frontend)
	}
	if build.Deadline <= 9*time.Minute || build.Deadline > 10*time.Minute || build.Output != buildrun.OutputNone {
		t.Fatalf("build settings: %+v", build)
	}
	if got := ended(t, store); got.State != "succeeded" || !got.Cleanup {
		t.Fatalf("%+v", got)
	}
	log, err := os.ReadFile(store.LogFile("r-a1"))
	if err != nil || !strings.Contains(string(log), "build Sample --wfail") {
		t.Fatalf("the Lake arguments did not pass through: %q %v", log, err)
	}
	// Run refuses an attempt that has ended.
	if _, err := Run(t.Context(), layout, "r-a1", "", cfg, nil); !errors.Is(err, attempt.ErrOver) {
		t.Fatal(err)
	}
}

// The head workspace of an attempt with a project asks for a template of the
// project, and the result says how it started. An attempt without a project
// asks for none.
func TestAttemptOfAProjectReportsItsTemplate(t *testing.T) {
	for project, miss := range map[string]bool{"": false, "demo": true} {
		layout, store, cfg := machine(t, `echo "lake $*"`, func(s *attempt.Spec) { s.Project = project })
		want := ""
		if miss {
			want = workspace.TemplateMissNotBtrfs
			if btrfs.Supported(layout.Workspaces()) {
				want = workspace.TemplateMissNoMatch
			}
		}
		result, err := Run(t.Context(), layout, "r-a1", "", cfg, nil)
		if err != nil || result.State != "succeeded" || result.Template != "" || result.TemplateMiss != want {
			t.Fatalf("project %q: template %q miss %q, want miss %q (%v)", project, result.Template, result.TemplateMiss, want, err)
		}
		if got := ended(t, store); got.TemplateMiss != want {
			t.Fatalf("project %q: the stored result has the miss %q", project, got.TemplateMiss)
		}
	}
}

func TestCancellationThroughTheStoreEndsTheBuildAsCancelled(t *testing.T) {
	layout, store, cfg := machine(t, "sleep 100", nil)
	done := make(chan buildrun.Result, 1)
	go func() {
		result, _ := Run(t.Context(), layout, "r-a1", "", cfg, nil)
		done <- result
	}()
	// The host service takes the cancellation while the build runs.
	for limit := time.Now().Add(15 * time.Second); ; {
		b, _ := os.ReadFile(filepath.Join(store.ResultDirectory("r-a1"), "result.json"))
		if strings.Contains(string(b), `"building"`) {
			break
		}
		if time.Now().After(limit) {
			t.Fatal("the build did not start Lake")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if status, err := store.Cancel("r-a1"); err != nil || status.State != attempt.StateRunning {
		t.Fatal(status, err)
	}
	select {
	case result := <-done:
		if result.State != "cancelled" {
			t.Fatalf("%+v", result)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the cancellation did not stop the build")
	}
	if got := ended(t, store); got.State != "cancelled" {
		t.Fatalf("%+v", got)
	}
}

func TestSignalWithoutACancellationIsAnInterruption(t *testing.T) {
	layout, store, cfg := machine(t, "sleep 100", nil)
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan buildrun.Result, 1)
	go func() {
		result, _ := Run(ctx, layout, "r-a1", "", cfg, nil)
		done <- result
	}()
	for limit := time.Now().Add(15 * time.Second); ; {
		b, _ := os.ReadFile(filepath.Join(store.ResultDirectory("r-a1"), "result.json"))
		if strings.Contains(string(b), `"building"`) {
			break
		}
		if time.Now().After(limit) {
			t.Fatal("the build did not start Lake")
		}
		time.Sleep(50 * time.Millisecond)
	}
	// The machine stops the attempt's unit.
	stop()
	select {
	case result := <-done:
		if result.State != "failed" || result.Reason != buildrun.ReasonInterrupted {
			t.Fatalf("%+v", result)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the stop did not end the build")
	}
	ended(t, store)
}

func TestDeadlineCountsFromTheAcceptance(t *testing.T) {
	layout, store, cfg := machine(t, "sleep 100", func(s *attempt.Spec) { s.DeadlineSeconds = 6 })
	// The time that the host's unit takes to start the build counts against the deadline.
	time.Sleep(3 * time.Second)
	started := time.Now()
	var build buildrun.Config
	result, _ := Run(t.Context(), layout, "r-a1", "", cfg, func(c buildrun.Config) { build = c })
	if build.Deadline <= 0 || build.Deadline > 3*time.Second+100*time.Millisecond {
		t.Fatalf("the build has %s of an attempt that was accepted three seconds before, with a deadline of six", build.Deadline)
	}
	if result.State != "failed" || result.Reason != buildrun.ReasonDeadline || time.Since(started) > 20*time.Second {
		t.Fatalf("%+v after %s", result, time.Since(started))
	}
	if got := ended(t, store); got.Reason != buildrun.ReasonDeadline {
		t.Fatalf("%+v", got)
	}
}

func TestAttemptForAnotherEnvironmentEndsWithoutAResult(t *testing.T) {
	layout, store, cfg := machine(t, "true", nil)
	cfg.Toolchains = buildcontext.ToolchainTable{}
	if _, err := Run(t.Context(), layout, "r-a1", "", cfg, nil); err == nil {
		t.Fatal("the attempt ran")
	}
	if got := ended(t, store); got.State != "" {
		t.Fatalf("%+v", got)
	}
}

func TestConfigureNamesTheWorkerHostsThroughThePeers(t *testing.T) {
	layout, store, cfg := machine(t, "true", func(s *attempt.Spec) {
		s.Workers = []string{"m2", "m3"}
	})
	record, err := store.Load("r-a1")
	if err != nil {
		t.Fatal(err)
	}
	peers := Peers{"m2": {URL: "https://10.0.0.2:8090", Certificate: "m2"}, "m3": {URL: "https://10.0.0.3:8090", Certificate: "m3"}}
	cfg.Slots, cfg.HeadWorkerSlots, cfg.Workers = 4, 8, 0
	build, err := Configure(cfg, layout, store, record, peers, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	want := []hostservice.Endpoint{peers["m2"], peers["m3"]}
	if fmt.Sprint(build.RemoteWorkers) != fmt.Sprint(want) || build.Spec.AttemptID != "r-a1" ||
		build.CancelFile != store.CancelFile("r-a1") || build.Directory != store.ResultDirectory("r-a1") || build.Spec.Source.Location != layout.Source(record.Spec.SourceSHA256) {
		t.Fatalf("%+v", build)
	}
	if got := LakeThreads(build); got < 16 {
		t.Fatal(got)
	}
	// Without slots in the attempt, the machine's own count; with them,
	// what the caller reserved on the worker hosts.
	if build.Slots != 4 {
		t.Fatal(build.Slots)
	}
	record.Spec.WorkerSlots = 6
	if reserved, err := Configure(cfg, layout, store, record, peers, time.Minute); err != nil || reserved.Slots != 6 || cfg.Slots != 4 {
		t.Fatal(reserved.Slots, err)
	}
	record.Spec.WorkerSlots = 0
	record.Spec.WorkerSlotsByHost = map[string]int{"m2": 8, "m3": 36}
	mixed, err := Configure(cfg, layout, store, record, peers, time.Minute)
	if err != nil || !slices.Equal(mixed.RemoteWorkerSlots, []int{8, 36}) || LakeThreads(mixed) != max(52, runtime.NumCPU()) {
		t.Fatalf("%+v %v", mixed, err)
	}
	alone := build
	alone.RemoteWorkers = nil
	if got := LakeThreads(alone); got != 8 {
		t.Fatal(got)
	}
	delete(peers, "m3")
	if _, err := Configure(cfg, layout, store, record, peers, time.Minute); err == nil {
		t.Fatal("an unknown worker host passed")
	}
	if _, err := Configure(cfg, layout, store, record, Peers{}, 0); err == nil {
		t.Fatal("a passed deadline passed")
	}
}

func TestConfigurePreservesCleanProject(t *testing.T) {
	layout, store, cfg := machine(t, "true", func(s *attempt.Spec) {
		s.CleanProject, s.WorkerCache, s.Publish = true, true, true
	})
	record, err := store.Load("r-a1")
	if err != nil {
		t.Fatal(err)
	}
	build, err := Configure(cfg, layout, store, record, nil, time.Minute)
	if err != nil || !build.CleanProject || build.Output != buildrun.OutputHead || !build.KeepFailedHead {
		t.Fatalf("configured clean project: %+v, %v", build, err)
	}
}

// peersJSON gives a peers file with an endpoint for each machine, from its
// name to its URL. LoadPeers does not read the certificates.
func peersJSON(t *testing.T, urls map[string]string) string {
	t.Helper()
	peers := Peers{}
	for name, url := range urls {
		peers[name] = hostservice.Endpoint{URL: url, Certificate: "certificate of " + name}
	}
	data, err := json.Marshal(peers)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestPeersFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "peers.json")
	file(t, path, peersJSON(t, map[string]string{"m2": "https://10.0.0.2:8090"}))
	peers, err := LoadPeers(path)
	if err != nil || peers["m2"].URL != "https://10.0.0.2:8090" {
		t.Fatal(peers, err)
	}
	file(t, path, peersJSON(t, map[string]string{"M 2": "https://10.0.0.2:8090"}))
	if _, err := LoadPeers(path); err == nil {
		t.Fatal("an invalid name passed")
	}
	if peers, err := LoadPeers(""); err != nil || len(peers) != 0 {
		t.Fatal(peers, err)
	}
}

func TestConfigureCarriesCriticalPath(t *testing.T) {
	layout, store, cfg := machine(t, "true", func(s *attempt.Spec) {
		s.LakeArguments, s.CriticalPath = []string{"--wfail"}, true
	})
	record, err := store.Load("r-a1")
	if err != nil {
		t.Fatal(err)
	}
	build, err := Configure(cfg, layout, store, record, nil, time.Minute)
	if err != nil || !build.CriticalPath {
		t.Fatalf("configured critical path: %+v, %v", build.CriticalPath, err)
	}
}
