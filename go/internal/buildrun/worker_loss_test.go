package buildrun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/hostexec"
	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

func TestRemotePoolCancelsOnlyWithoutCapacity(t *testing.T) {
	for _, tc := range []struct {
		name          string
		head          bool
		live, joining int
		cancelled     bool
	}{
		{name: "last remote", live: 1, cancelled: true},
		{name: "another remote", live: 2},
		{name: "head worker", head: true, live: 1},
		{name: "initial remote still preparing", live: 1, joining: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			var log strings.Builder
			p := &remotePool{head: tc.head, live: tc.live, joining: tc.joining, cancel: cancel, log: &log}
			loss := errors.New("remote worker stopped: stopping: execution lease expired")
			p.lose("worker-1", "http://remote", loss)
			if got := context.Cause(ctx); (got != nil) != tc.cancelled || tc.cancelled && got != loss {
				t.Fatalf("cause %v", got)
			}
			if !tc.cancelled && !strings.Contains(log.String(), "builder lost: participant=worker-1 host=http://remote") {
				t.Fatalf("log %q", log.String())
			}
			if p.lostCount() != 1 {
				t.Fatal(p.lostCount())
			}
		})
	}
}

// lossBuild runs a build with two remote workers and no head worker. The
// build waits for finish. It returns when worker-1 is reported lost.
func lossBuild(t *testing.T, ctx context.Context, cfg Config) (<-chan asyncOutcome, string) {
	t.Helper()
	done := make(chan asyncOutcome, 1)
	go func() { r, err := Run(ctx, cfg); done <- asyncOutcome{r, err} }()
	return done, filepath.Join(cfg.Directory, "build.log")
}

func waitLost(t *testing.T, log string, done <-chan asyncOutcome) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		b, _ := os.ReadFile(log)
		if strings.Contains(string(b), "builder lost: participant=worker-1") {
			return
		}
		select {
		case got := <-done:
			t.Fatalf("build ended before the loss was logged: %+v %v", got.result, got.err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Fatal("no loss in the build log")
}

func TestLostRemoteWorkerLeavesBuildToRemainingCapacity(t *testing.T) {
	for _, end := range []string{"finish", "cancel", "deadline"} {
		t.Run(end, func(t *testing.T) {
			dir := t.TempDir()
			finish := filepath.Join(dir, "finish")
			cfg, _ := setup(t, "mkdir -p .lake/build; while [ ! -f '"+finish+"' ]; do sleep 0.02; done; cat Main.lean > .lake/build/output")
			a, _, managerA, workspacesA := remoteFixture(t, cfg, 30*time.Second)
			b, _, _, workspacesB := remoteFixture(t, cfg, 30*time.Second)
			cfg.RemoteWorkers, cfg.CoordinatorHost = []hostservice.Endpoint{a, b}, "127.0.0.1"
			if end == "deadline" {
				cfg.Deadline = 8 * time.Second
			}
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			done, log := lossBuild(t, ctx, cfg)
			worker := cfg.Spec
			worker.ParticipantID = workspace.WorkerParticipant(1)
			wait(t, func() bool {
				s, err := managerA.Inspect(worker.Handle(), false)
				return err == nil && s.State == "running"
			})
			// Wait for the build itself, so the loss happens during Lake.
			wait(t, func() bool { _, err := os.Stat(log); return err == nil })
			if _, err := managerA.Stop(t.Context(), worker.Handle()); err != nil {
				t.Fatal(err)
			}
			waitLost(t, log, done)
			switch end {
			case "finish":
				file(t, finish, "done")
			case "cancel":
				stop()
			}
			got := <-done
			r := got.result
			switch end {
			case "finish":
				if got.err != nil || r.State != "succeeded" || r.BuildExitCode == nil || *r.BuildExitCode != 0 || !r.Cleanup {
					t.Fatalf("%+v %v", r, got.err)
				}
			case "cancel":
				if r.State != "cancelled" || r.BuildExitCode != nil || !r.Cleanup {
					t.Fatalf("%+v %v", r, got.err)
				}
			case "deadline":
				if r.State != "failed" || r.Failure != FailureInfrastructure || r.Reason != ReasonDeadline || !r.Cleanup {
					t.Fatalf("%+v %v", r, got.err)
				}
			}
			// The lost worker's workspace and the other one are both released:
			// their hosts answer, so the build's own cleanup reaches them.
			for i, ws := range []*workspace.Local{workspacesA, workspacesB} {
				spec := cfg.Spec
				spec.ParticipantID = workspace.WorkerParticipant(i + 1)
				if record, err := ws.Inspect(t.Context(), spec.Handle()); err != nil || record.State != "released" {
					t.Fatalf("worker %d: %+v %v", i+1, record, err)
				}
			}
		})
	}
}

// A remote worker host that drops off the network during the build: the build finishes
// on the other worker, that host stops its worker when the lease runs
// out, and the release that cannot reach the host stays in cleanup_error in
// the one-line form that the controller can hand to a pending release. The
// front's error text has an inner newline, which each diagnostic keeps on its
// own line.
func TestUnreachableWorkerHostKeepsBuildAndReportsItsRelease(t *testing.T) {
	dir := t.TempDir()
	finish := filepath.Join(dir, "finish")
	cfg, _ := setup(t, "mkdir -p .lake/build; while [ ! -f '"+finish+"' ]; do sleep 0.02; done; cat Main.lean > .lake/build/output")
	cfg.ReleaseTimeout = 2 * time.Second
	a, _, managerA, workspacesA := remoteFixture(t, cfg, 2*time.Second)
	b, _, _, _ := remoteFixture(t, cfg, 30*time.Second)
	var offline atomic.Bool
	gate := func(w http.ResponseWriter, r *http.Request) bool {
		if offline.Load() {
			http.Error(w, "host unreachable\nupstream: connection refused", http.StatusBadGateway)
			return false
		}
		return true
	}
	cfg.RemoteWorkers, cfg.CoordinatorHost = []hostservice.Endpoint{front(t, cfg, a, gate), b}, "127.0.0.1"
	done, log := lossBuild(t, t.Context(), cfg)
	worker := cfg.Spec
	worker.ParticipantID = workspace.WorkerParticipant(1)
	wait(t, func() bool {
		s, err := managerA.Inspect(worker.Handle(), false)
		return err == nil && s.State == "running"
	})
	wait(t, func() bool { _, err := os.Stat(log); return err == nil })
	offline.Store(true)
	waitLost(t, log, done)
	// No renewal reaches the host, so it ends the worker by itself.
	wait(t, func() bool {
		s, err := managerA.Inspect(worker.Handle(), false)
		return err == nil && s.State != "running"
	})
	file(t, finish, "done")
	got := <-done
	r := got.result
	if got.err != nil || r.State != "succeeded" || r.Cleanup || r.CleanupError == "" {
		t.Fatalf("%+v %v", r, got.err)
	}
	if !strings.Contains(r.CleanupError, "release "+worker.Handle()+": host HTTP 502: host unreachable; upstream: connection refused") {
		t.Fatalf("cleanup error %q", r.CleanupError)
	}
	for line := range strings.SplitSeq(r.CleanupError, "\n") {
		if !strings.HasPrefix(line, "release "+worker.Handle()+": ") && !strings.HasPrefix(line, "stop remote worker: ") && !strings.HasPrefix(line, "capture remote log: ") {
			t.Fatalf("cleanup line outside the remote worker forms: %q", line)
		}
	}
	// The host's workspace is still there for a later release.
	if record, err := workspacesA.Inspect(t.Context(), worker.Handle()); err != nil || record.State != "ready" {
		t.Fatalf("%+v %v", record, err)
	}
}

// The production path: worker cache on, so initial workers prepare while Lake
// runs. worker-1 is lost while worker-2 still prepares. The build waits for
// worker-2; it then either finishes on worker-2 or fails as lost when worker-2's
// preparation fails. It never ends at the loss itself and never hangs.
func TestAsyncInitialWorkerLostWhileAnotherPrepares(t *testing.T) {
	for _, end := range []string{"second-worker-builds", "second-preparation-fails"} {
		t.Run(end, func(t *testing.T) {
			dir := t.TempDir()
			finish := filepath.Join(dir, "finish")
			cfg := asyncCacheConfig(t, `while [ ! -f '`+finish+`' ]; do sleep 0.02; done`)
			gates := []chan error{make(chan error, 1), make(chan error, 1)}
			var endpoints []hostservice.Endpoint
			var managers []*hostexec.Manager
			for i := range gates {
				gate := gates[i]
				endpoint, _, manager, _ := remoteFixture(t, cfg, time.Minute, func(next workspace.Materialize) workspace.Materialize {
					return func(ctx context.Context, s workspace.Spec, d string) (buildcontext.Description, error) {
						select {
						case <-ctx.Done():
							return buildcontext.Description{}, ctx.Err()
						case err := <-gate:
							if err != nil {
								return buildcontext.Description{}, err
							}
							return next(ctx, s, d)
						}
					}
				})
				endpoints = append(endpoints, endpoint)
				managers = append(managers, manager)
			}
			cfg.RemoteWorkers = endpoints
			ctx, stop := context.WithTimeout(t.Context(), 60*time.Second)
			defer stop()
			done, log := lossBuild(t, ctx, cfg)
			gates[0] <- nil
			first := cfg.Spec
			first.ParticipantID = workspace.WorkerParticipant(1)
			wait(t, func() bool {
				s, err := managers[0].Inspect(first.Handle(), false)
				return err == nil && s.State == "running"
			})
			if _, err := managers[0].Stop(t.Context(), first.Handle()); err != nil {
				t.Fatal(err)
			}
			waitLost(t, log, done)
			// worker-2 still prepares, so the loss does not end the build.
			select {
			case got := <-done:
				t.Fatalf("build ended at the loss: %+v %v", got.result, got.err)
			case <-time.After(500 * time.Millisecond):
			}
			second := cfg.Spec
			second.ParticipantID = workspace.WorkerParticipant(2)
			if end == "second-worker-builds" {
				gates[1] <- nil
				wait(t, func() bool {
					s, err := managers[1].Inspect(second.Handle(), false)
					return err == nil && s.State == "running"
				})
				file(t, finish, "done")
			} else {
				gates[1] <- errors.New("remote disk full")
			}
			var got asyncOutcome
			select {
			case got = <-done:
			case <-ctx.Done():
				t.Fatal("build did not end")
			}
			r := got.result
			switch end {
			case "second-worker-builds":
				if got.err != nil || r.State != "succeeded" || r.BuildExitCode == nil || *r.BuildExitCode != 0 || !r.Cleanup {
					t.Fatalf("%+v %v", r, got.err)
				}
			default:
				if r.State != "failed" || r.Failure != FailureInfrastructure || r.Reason != ReasonLost || r.BuildExitCode != nil ||
					!strings.Contains(r.Error, "prepare initial worker worker-2") {
					t.Fatalf("%+v %v", r, got.err)
				}
			}
		})
	}
}

// Lake finishes while an initial worker host still prepares: the normal end of
// a small incremental build. The build cancels the preparation, and the host
// cannot show that it left nothing. The result keeps the build's outcome and
// the retained head, and its only cleanup line is the exact uncertain-
// preparation line that the controller repairs by the attempt release on every
// worker host (controller.remotePreparationUncertain).
func TestPendingRemotePreparationAtBuildEndIsTheOnlyCleanupLine(t *testing.T) {
	// Let the simulated Lake build end only after the remote preparation starts.
	started := filepath.Join(t.TempDir(), "preparing")
	cfg := asyncCacheConfig(t, fmt.Sprintf(`while ! test -f %q; do sleep 0.01; done; exit 0`, started))
	cfg.Output = OutputHead
	endpoint, _, _, _ := remoteFixture(t, cfg, time.Minute)
	var held atomic.Bool
	gate := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces" {
			// The preparation never reaches the host before Lake ends. The
			// server sees the build's cancel only after it read the body.
			held.Store(true)
			if err := os.WriteFile(started, nil, 0600); err != nil {
				t.Error(err)
			}
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
			case <-time.After(30 * time.Second):
			}
			return false
		}
		return true
	}
	cfg.RemoteWorkers = []hostservice.Endpoint{front(t, cfg, endpoint, gate)}
	ctx, stop := context.WithTimeout(t.Context(), 60*time.Second)
	defer stop()
	r, err := Run(ctx, cfg)
	if err != nil || r.State != "succeeded" || r.BuildExitCode == nil || *r.BuildExitCode != 0 || !r.HeadRetained || r.HeadRecoveryRequired {
		t.Fatalf("%+v %v", r, err)
	}
	if !held.Load() {
		t.Fatal("the preparation did not reach the host front")
	}
	if r.Cleanup || r.CleanupError != "a preparation that failed may have left a workspace on its host" || len(r.Handles) != 2 || len(r.WorkerHosts) != 1 {
		t.Fatalf("cleanup %v %q handles %d hosts %d", r.Cleanup, r.CleanupError, len(r.Handles), len(r.WorkerHosts))
	}
	if _, err := cfg.Workspaces.Release(t.Context(), r.Handles[0]); err != nil {
		t.Fatal(err)
	}
}

// A host's error text and a joined release error can contain newlines. Each
// remote cleanup diagnostic stays one line of CleanupError, and the wrapped
// error keeps errors.Is and errors.As.
func TestRemoteCleanupDiagnosticIsOneLine(t *testing.T) {
	refused := &hostservice.StatusError{Code: http.StatusConflict, Text: "workspace in use\r\n  held by an unwinding preparation\n"}
	err := fmt.Errorf("release h: %w", oneLine(errors.Join(refused, context.DeadlineExceeded)))
	if want := "release h: host HTTP 409: workspace in use; held by an unwinding preparation; context deadline exceeded"; err.Error() != want {
		t.Fatalf("got %q, want %q", err.Error(), want)
	}
	var status *hostservice.StatusError
	if !errors.Is(err, context.DeadlineExceeded) || !errors.As(err, &status) || status != refused {
		t.Fatalf("lost the wrapped errors: %v", err)
	}
	if missing := oneLine(fmt.Errorf("%w: %w", os.ErrNotExist, refused)); !errors.Is(missing, os.ErrNotExist) {
		t.Fatalf("lost os.ErrNotExist: %v", missing)
	}
	if oneLine(nil) != nil {
		t.Fatal("nil error became an error")
	}
}

// Lake ends while the only remote preparation still runs. The host keeps the
// preparing workspace and refuses its release with a multi-line text until the
// release deadline. The joined refusal and deadline stay one cleanup line in
// the release form that the controller repairs.
func TestRefusedPreparingReleaseAtDeadlineIsOneCleanupLine(t *testing.T) {
	// Let the simulated Lake build end only after the remote preparation starts.
	started := filepath.Join(t.TempDir(), "preparing")
	cfg := asyncCacheConfig(t, fmt.Sprintf(`while ! test -f %q; do sleep 0.01; done; exit 0`, started))
	cfg.Output = OutputHead
	cfg.ReleaseTimeout = 500 * time.Millisecond
	unblock := make(chan struct{})
	endpoint, _, _, _ := remoteFixture(t, cfg, time.Minute, func(workspace.Materialize) workspace.Materialize {
		return func(context.Context, workspace.Spec, string) (buildcontext.Description, error) {
			if err := os.WriteFile(started, nil, 0600); err != nil {
				return buildcontext.Description{}, err
			}
			<-unblock
			return buildcontext.Description{}, errors.New("preparation ended by the test")
		}
	})
	t.Cleanup(func() { close(unblock) })
	var refusals atomic.Int32
	gate := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1/workspaces/") {
			refusals.Add(1)
			http.Error(w, "workspace in use\nheld by an unwinding preparation", http.StatusConflict)
			return false
		}
		return true
	}
	cfg.RemoteWorkers = []hostservice.Endpoint{front(t, cfg, endpoint, gate)}
	ctx, stop := context.WithTimeout(t.Context(), 60*time.Second)
	defer stop()
	r, err := Run(ctx, cfg)
	if err != nil || r.State != "succeeded" || !r.HeadRetained || len(r.Handles) != 2 || len(r.WorkerHosts) != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	want := "release " + r.Handles[1] + ": host HTTP 409: workspace in use; held by an unwinding preparation; context deadline exceeded"
	if r.Cleanup || r.CleanupError != want || refusals.Load() < 2 {
		t.Fatalf("cleanup %v %q after %d refusals, want %q", r.Cleanup, r.CleanupError, refusals.Load(), want)
	}
	if _, err := cfg.Workspaces.Release(t.Context(), r.Handles[0]); err != nil {
		t.Fatal(err)
	}
}

func TestFailedLateJoinAfterWorkerLossChecksRemainingCapacity(t *testing.T) {
	for _, tc := range []struct {
		name          string
		head          bool
		live, joining int
		cancel        bool
	}{
		{"no capacity", false, 1, 1, true},
		{"another live worker", false, 2, 1, false},
		{"another joining worker", false, 1, 2, false},
		{"head worker", true, 1, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			pool := &remotePool{head: tc.head, live: tc.live, joining: tc.joining, cancel: cancel}
			pool.lose("worker-1", "http://initial", errors.New("initial worker lost"))
			if ctx.Err() != nil {
				t.Fatal("cancelled while a worker still prepares")
			}
			pool.joined()
			failure := errors.New("late worker preparation failed")
			pool.failedJoin(failure)
			if got := context.Cause(ctx); (got != nil) != tc.cancel || tc.cancel && got != failure {
				t.Fatalf("cause %v, want cancellation %v", got, tc.cancel)
			}
		})
	}
}
