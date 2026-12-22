package buildrun

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/buildinfo"
	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

// stuckRelease is a workspace manager that cannot release the workspaces of workers.
type stuckRelease struct{ *workspace.Local }

func (p stuckRelease) Release(ctx context.Context, handle string) (workspace.Record, error) {
	r, err := p.Local.Inspect(ctx, handle)
	if err == nil && r.Spec.ParticipantID != "head" {
		return r, errors.New("injected release failure")
	}
	return p.Local.Release(ctx, handle)
}

func TestResultNamesTheKindOfFailure(t *testing.T) {
	// Lake's own failure.
	cfg, _ := setup(t, "exit 3")
	r, err := Run(t.Context(), cfg)
	if err == nil || r.State != "failed" || r.Failure != FailureBuild || !r.Cleanup || r.CleanupError != "" {
		t.Fatalf("build failure: %+v %v", r, err)
	}
	// No outcome: a worker does not start.
	cfg, _ = setup(t, "exit 0")
	cfg.WorkerBinary = filepath.Join(t.TempDir(), "absent")
	r, err = Run(t.Context(), cfg)
	if err == nil || r.State != "failed" || r.Failure != FailureInfrastructure || r.Reason != ReasonSetup || r.BuildExitCode != nil || !r.Cleanup {
		t.Fatalf("infrastructure failure: %+v %v", r, err)
	}
	// The build passed and its archive was not captured.
	cfg, _ = setup(t, "mkdir -p .lake/build; echo done > .lake/build/output")
	cfg.OutputTimeout = time.Nanosecond
	r, err = Run(t.Context(), cfg)
	if err == nil || r.State != "failed" || r.Failure != FailureOutputs || r.Cleanup || !strings.Contains(r.CleanupError, "stays for recovery") {
		t.Fatalf("outputs failure: %+v %v", r, err)
	}
	// A failed build stays a build failure when its archive is also lost.
	cfg, _ = setup(t, "mkdir -p .lake/build; echo partial > .lake/build/output; exit 1")
	cfg.OutputTimeout = time.Nanosecond
	r, err = Run(t.Context(), cfg)
	if err == nil || r.Failure != FailureBuild || !strings.Contains(r.Error, "capture head outputs") {
		t.Fatalf("build failure with a lost archive: %+v %v", r, err)
	}
}

func TestFailedBuildIgnoresLeantarTemporaryOutputs(t *testing.T) {
	for _, tc := range []struct {
		path, failure, reason string
	}{
		{"ir/X/.tmpYGcceY", FailureBuild, ""},
		{"lib/lean/X.olean", FailureInfrastructure, ReasonSetup},
	} {
		t.Run(tc.path, func(t *testing.T) {
			cfg, _ := setup(t, "mkdir -p .lake/build/"+filepath.Dir(tc.path)+"; echo partial > .lake/build/"+tc.path+"; exit 1")
			dir := t.TempDir()
			config := filepath.Join(dir, "cache.toml")
			file(t, config, "cache configuration")
			sum := sha256.Sum256([]byte("cache configuration"))
			cfg.WorkerCache, cfg.Output = true, OutputNone
			cfg.LakeCache = &buildcontext.CacheProfile{CacheKey: cfg.Spec.CacheKey, Directory: filepath.Join(dir, "native"), Config: config, ConfigSHA256: hex.EncodeToString(sum[:]), Service: "cache", Scope: "cuenca/test"}
			r, err := Run(t.Context(), cfg)
			if err == nil || r.State != "failed" || r.Failure != tc.failure || r.Reason != tc.reason || r.BuildExitCode == nil || *r.BuildExitCode != 1 {
				t.Fatalf("incorrect failure for %s: %+v %v", tc.path, r, err)
			}
			if strings.Contains(r.Error, "outside the produced log") != (tc.reason == ReasonSetup) {
				t.Fatalf("incorrect integrity check for %s: %s", tc.path, r.Error)
			}
		})
	}
}

func TestCleanupFailureDoesNotChangeTheOutcome(t *testing.T) {
	cfg, p := setup(t, "mkdir -p .lake/build; echo done > .lake/build/output")
	cfg.Workspaces = stuckRelease{p}
	r, err := Run(t.Context(), cfg)
	if err != nil || r.State != "succeeded" || r.Failure != "" || r.Error != "" || r.Artifacts == "" {
		t.Fatalf("a build that passed did not succeed: %+v %v", r, err)
	}
	if r.Cleanup || !strings.Contains(r.CleanupError, "injected release failure") {
		t.Fatalf("the leftover workspaces are not reported: %+v", r)
	}
	// The caller releases what the result names, without a new build.
	var persisted Result
	data, _ := os.ReadFile(filepath.Join(cfg.Directory, "result.json"))
	if json.Unmarshal(data, &persisted) != nil || persisted.CleanupError != r.CleanupError || persisted.State != "succeeded" {
		t.Fatalf("persisted result: %s", data)
	}
	for i, handle := range r.Handles {
		record, err := p.Inspect(t.Context(), handle)
		if err != nil || (record.State == "released") != (i == 0) {
			t.Fatalf("handle %d: %+v %v", i, record, err)
		}
		if _, err := p.Release(t.Context(), handle); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOutputOutsideTheBuildDirectoriesKeepsNoHead(t *testing.T) {
	// The stubs record every output in the produced log. Here the fake Lake writes
	// the produced log's line of a job whose output lies in a directory of the
	// package's own.
	script := `mkdir -p .lake/build out; echo x > .lake/build/output; echo x > out/Main.olean
printf '\n%s\n%s\n' "$PWD/.lake/build/output" "$PWD/out/Main.olean" >> "$LAKE_DIST_PRODUCED_LOG"`
	cfg, p := setup(t, script)
	cfg.Output = OutputHead
	r, err := Run(t.Context(), cfg)
	if err == nil || r.State != "failed" || r.Failure != FailureOutputs || r.HeadRetained || !strings.Contains(r.Error, "outside the declared build directories") || !r.Cleanup {
		t.Fatalf("kept the head of a project with its own build directory: %+v %v", r, err)
	}
	if record, err := p.Inspect(t.Context(), r.Handles[0]); err != nil || record.State != "released" {
		t.Fatalf("head not released: %+v %v", record, err)
	}
	// Such a project still builds; only its head is not retained.
	cfg, _ = setup(t, script)
	if r, err := Run(t.Context(), cfg); err != nil || r.State != "succeeded" {
		t.Fatalf("archive build: %+v %v", r, err)
	}
	// With every output in a declared directory the head is kept.
	cfg, _ = setup(t, `mkdir -p .lake/build; echo x > .lake/build/output; printf '\n%s\n' "$PWD/.lake/build/output" >> "$LAKE_DIST_PRODUCED_LOG"`)
	cfg.Output = OutputHead
	if r, err := Run(t.Context(), cfg); err != nil || !r.HeadRetained {
		t.Fatalf("head not kept: %+v %v", r, err)
	}
}

// lossy puts a proxy in front of a worker host that answers lease renewals
// with an error while drop reports true.
func lossy(t *testing.T, cfg Config, e hostservice.Endpoint, drop func(n int64) bool) (hostservice.Endpoint, *atomic.Int64) {
	t.Helper()
	proxy := proxyTo(t, cfg, e)
	var renewals atomic.Int64
	endpoint, _ := serveHost(t, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/renew") && drop(renewals.Add(1)) {
			http.Error(w, "injected outage", http.StatusServiceUnavailable)
			return
		}
		proxy(w, r)
	}))
	return endpoint, &renewals
}

func TestLostRenewalsInsideTheLeaseDoNotCancel(t *testing.T) {
	cfg, _ := setup(t, "mkdir -p .lake/build; echo done > .lake/build/output; sleep 2")
	e, _, _, _ := remoteFixture(t, cfg, 3*time.Second)
	// The first three renewals fail; the lease of three seconds outlasts them.
	e, renewals := lossy(t, cfg, e, func(n int64) bool { return n <= 3 })
	cfg.RemoteWorkers, cfg.CoordinatorHost = []hostservice.Endpoint{e}, "127.0.0.1"
	r, err := Run(t.Context(), cfg)
	if err != nil || r.State != "succeeded" || !r.Cleanup {
		t.Fatalf("a short outage of renewals cancelled the build: %+v %v", r, err)
	}
	if renewals.Load() < 4 {
		t.Fatalf("the build ended before a renewal failed: %d renewals", renewals.Load())
	}
}

func TestRenewalsLostForTheWholeLeaseCancel(t *testing.T) {
	cfg, _ := setup(t, "sleep 60")
	e, _, _, _ := remoteFixture(t, cfg, 2*time.Second)
	e, _ = lossy(t, cfg, e, func(int64) bool { return true })
	cfg.RemoteWorkers, cfg.CoordinatorHost = []hostservice.Endpoint{e}, "127.0.0.1"
	ctx, stop := context.WithTimeout(t.Context(), 20*time.Second)
	defer stop()
	start := time.Now()
	r, err := Run(ctx, cfg)
	if err == nil || ctx.Err() != nil || r.State != "failed" || r.Failure != FailureInfrastructure || r.Reason != ReasonLost || !strings.Contains(r.Error, "no renewal") {
		t.Fatalf("%+v %v", r, err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatalf("the build outlived its lease by far: %s", time.Since(start))
	}
}

func TestRemoteHostWithAnotherCuencaRevisionIsRefused(t *testing.T) {
	cfg, _ := setup(t, "exit 0")
	serverEndpoint, server := serveHost(t, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(hostservice.Info{Version: hostservice.InfoVersion, CuencaRevision: "another-build", SourceFormat: cfg.Spec.Source.Format, Toolchains: buildcontext.ToolchainTable{"test/lean:v1": {CacheKey: cfg.
			Spec.CacheKey,
			SHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",

			Directory: cfg.Spec.
				ToolchainRoot},
		},
		})
	}))
	defer server.Close()
	cfg.RemoteWorkers, cfg.CoordinatorHost = []hostservice.Endpoint{serverEndpoint}, "127.0.0.1"
	r, err := Run(t.Context(), cfg)
	if err == nil || !strings.Contains(err.Error(), "another cuenca revision") || r.Failure != FailureInfrastructure || r.Reason != ReasonSetup || !r.Cleanup {
		t.Fatalf("%+v %v", r, err)
	}
	// A worker host that is not there, or that refuses its part, is a
	// reason to try other hosts, not a fault of the request.
	cfg, _ = setup(t, "exit 0")
	goneEndpoint, gone := serveHost(t, cfg, http.NotFoundHandler())
	gone.Close()
	cfg.RemoteWorkers, cfg.CoordinatorHost = []hostservice.Endpoint{goneEndpoint}, "127.0.0.1"
	if r, err := Run(t.Context(), cfg); err == nil || r.Reason != ReasonLost || !r.Cleanup {
		t.Fatalf("host not reached: %+v %v", r, err)
	}
	cfg, _ = setup(t, "exit 0")
	refusingEndpoint, refusing := serveHost(t, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/info" {
			_ = json.NewEncoder(w).Encode(hostservice.Info{Version: hostservice.InfoVersion, CuencaRevision: buildinfo.Revision(), SourceFormat: cfg.Spec.Source.Format, Toolchains: buildcontext.ToolchainTable{"test/lean:v1": {CacheKey: cfg.
				Spec.CacheKey,
				SHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",

				Directory: cfg.Spec.
					ToolchainRoot},
			},
			})
			return
		}
		http.Error(w, "no space left on device", http.StatusConflict)
	}))
	defer refusing.Close()
	cfg.RemoteWorkers, cfg.CoordinatorHost = []hostservice.Endpoint{refusingEndpoint}, "127.0.0.1"
	r, err = Run(t.Context(), cfg)
	if err == nil || r.Reason != ReasonLost || !strings.Contains(r.Error, "no space left") {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestLakeFailuresThatGiveNoOutcomeAreInfrastructureFailures(t *testing.T) {
	// A signal ends Lake: it gave no outcome.
	cfg, _ := setup(t, "kill -9 $$")
	r, err := Run(t.Context(), cfg)
	if err == nil || r.State != "failed" || r.Failure != FailureInfrastructure || r.Reason != ReasonKilled || r.BuildExitCode != nil || !strings.Contains(r.Error, "did not run to its end") {
		t.Fatalf("killed Lake: %+v %v", r, err)
	}
	// A stub recorded that a job ended with an executor error. Lake reports
	// the job as failed, like a compile error.
	cfg, _ = setup(t, `printf '71 /tmp/manifest.json\n' >> "$LAKE_DIST_FAULT_LOG"; exit 1`)
	r, err = Run(t.Context(), cfg)
	if err == nil || r.State != "failed" || r.Failure != FailureInfrastructure || r.Reason != ReasonExecutor || r.BuildExitCode == nil || *r.BuildExitCode != 1 || !strings.Contains(r.Error, "executor error") {
		t.Fatalf("executor fault: %+v %v", r, err)
	}
	// Without such a record the same exit status is the build's outcome.
	cfg, _ = setup(t, "exit 1")
	if r, _ := Run(t.Context(), cfg); r.Failure != FailureBuild {
		t.Fatalf("compile error: %+v", r)
	}
}

// persisted reads result.json of a build's directory.
func persisted(t *testing.T, dir string) Result {
	t.Helper()
	var r Result
	data, err := os.ReadFile(filepath.Join(dir, "result.json"))
	if err != nil || json.Unmarshal(data, &r) != nil {
		t.Fatalf("result.json: %s %v", data, err)
	}
	return r
}

func TestEveryEndWritesAResult(t *testing.T) {
	// An option that the build refuses, before it prepares anything.
	cfg, _ := setup(t, "exit 0")
	cfg.Output = "bogus"
	r, err := Run(t.Context(), cfg)
	if err == nil || r.State != "failed" || r.Failure != FailureInfrastructure || r.Reason != ReasonSetup || !r.Cleanup {
		t.Fatalf("refused option: %+v %v", r, err)
	}
	if got := persisted(t, cfg.Directory); got.State != "failed" || got.Reason != ReasonSetup || got.Error == "" || got.AttemptID != cfg.Spec.AttemptID {
		t.Fatalf("persisted: %+v", got)
	}
	if _, err := os.Stat(filepath.Join(cfg.Directory, "tmp")); !os.IsNotExist(err) {
		t.Fatal("the build's TMPDIR stayed")
	}
}

func TestDeadlineAndSignalsHaveTheirOwnEnd(t *testing.T) {
	// The deadline is the build's own; it is not a cancellation.
	cfg, p := setup(t, "sleep 60")
	cfg.Deadline = 1500 * time.Millisecond
	start := time.Now()
	r, err := Run(t.Context(), cfg)
	if err == nil || r.State != "failed" || r.Failure != FailureInfrastructure || r.Reason != ReasonDeadline || !r.Cleanup || time.Since(start) > 20*time.Second {
		t.Fatalf("deadline: %+v %v after %s", r, err, time.Since(start))
	}
	for _, handle := range r.Handles {
		if record, err := p.Inspect(t.Context(), handle); err != nil || record.State != "released" {
			t.Fatalf("not released after the deadline: %+v %v", record, err)
		}
	}
	// A build that ends inside its deadline keeps its outcome.
	cfg, _ = setup(t, "mkdir -p .lake/build; echo done > .lake/build/output")
	cfg.Deadline = time.Minute
	if r, err := Run(t.Context(), cfg); err != nil || r.State != "succeeded" {
		t.Fatalf("build inside the deadline: %+v %v", r, err)
	}

	// A signal is a cancellation only when the caller left the mark.
	for _, marked := range []bool{false, true} {
		cfg, _ := setup(t, "echo started > .lake/started; sleep 60")
		cfg.CancelFile = filepath.Join(t.TempDir(), "cancel")
		ctx, stop := context.WithCancel(t.Context())
		done := make(chan Result, 1)
		go func() { r, _ := Run(ctx, cfg); done <- r }()
		wait(t, func() bool {
			var r Result
			data, err := os.ReadFile(filepath.Join(cfg.Directory, "result.json"))
			return err == nil && json.Unmarshal(data, &r) == nil && r.State == "building"
		})
		if marked {
			file(t, cfg.CancelFile, "")
		}
		stop()
		r := <-done
		if marked && (r.State != "cancelled" || r.Failure != "") {
			t.Fatalf("a cancellation: %+v", r)
		}
		if !marked && (r.State != "failed" || r.Failure != FailureInfrastructure || r.Reason != ReasonInterrupted) {
			t.Fatalf("a stop that nobody asked for: %+v", r)
		}
		if !r.Cleanup {
			t.Fatalf("workspaces stayed: %+v", r)
		}
	}
}
