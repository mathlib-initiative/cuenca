package controller

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

// offlineWorkerEnd ends a native attempt as a build does when one worker
// host was not reached at its end: the build succeeded on the remaining
// capacity, and the stop, the log capture and the release of that worker
// failed.
func offlineWorkerEnd(h *harness, head *fake, name string) json.RawMessage {
	a := h.get(name).Current()
	result := buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: a.Name, State: StateSucceeded, BuildExitCode: new(int), HeadRetained: true}
	result.Handles = append(result.Handles, (workspace.Spec{AttemptID: a.Name, ParticipantID: workspace.HeadParticipant}).Handle())
	for i := range a.Workers {
		result.Handles = append(result.Handles, (workspace.Spec{AttemptID: a.Name, ParticipantID: workspace.WorkerParticipant(i + 1)}).Handle())
		result.WorkerHosts = append(result.WorkerHosts, "http://"+a.Workers[i])
	}
	result.CleanupError = "stop remote worker: Delete \"http://worker/v1/workers/x\": dial tcp: connection refused\n" +
		"capture remote log: Get \"http://worker/v1/workers/x/log\": dial tcp: connection refused\n" +
		"release " + result.Handles[len(result.Handles)-1] + ": Delete \"http://worker/v1/workspaces/x\": dial tcp: connection refused"
	raw, _ := json.Marshal(result)
	head.set(func(f *fake) { f.results[a.Name] = raw })
	return raw
}

func TestUnconfirmedWorkerCleanupBecomesPendingReleaseAfterDeadline(t *testing.T) {
	cfg := nativeConfig()
	cfg.CachePublicationWaitSeconds = 60
	head, worker := machine("head", envA), machine("worker", envA)
	worker.status.MaxRunningAttempts, worker.status.MaxWorkers = 0, 1
	h := start(t, cfg, head, worker)
	one := h.request("one")
	h.workers(1)
	h.submit(one)
	h.step()
	if a := h.get("one").Current(); a == nil || !reflect.DeepEqual(a.Workers, []string{"worker"}) {
		t.Fatal(h.get("one"))
	}
	raw := offlineWorkerEnd(h, head, "one")
	worker.set(func(f *fake) { f.unreachable = true })
	two := h.request("two")
	h.workers(1)
	h.submit(two)
	h.step()
	r := h.get("one")
	deadline := r.Current().CachePublicationDeadline
	if r.State != StateFinalizing || r.Cache != nil || head.starts["two-a1"] != 0 {
		t.Fatal("before the deadline, the request waits for the worker's confirmation", r, head.starts)
	}
	h.now = deadline.Add(-time.Second)
	h.step()
	if r = h.get("one"); r.State != StateFinalizing || head.starts["two-a1"] != 0 {
		t.Fatal(r)
	}
	// The host answers status again but cannot release the workspace yet.
	worker.set(func(f *fake) { f.unreachable, f.releaseError = false, errors.New("maintenance lock held") })
	h.now = deadline
	// The first step builds the publisher's job; the next one defers it.
	h.step()
	h.step()
	r = h.get("one")
	a := r.Attempts[0]
	if r.State != StateSucceeded || a.CleanupReconciliation == nil || !reflect.DeepEqual(a.CleanupDeferredWorkers, []string{"worker"}) {
		t.Fatal("the deadline did not hand the worker to a pending release", r)
	}
	if h.pendingReleases()["one-a1"] != "worker" {
		t.Fatal("the deferred worker has no pending release", h.pendingReleases())
	}
	// The head stays retained with its unpublished evidence; the original
	// compiler result stays as it was; no build ran again.
	if head.released["one-a1"] || r.Cache == nil || r.Cache.State != "pending" || !sameJSON(a.Result, raw) || head.starts["one-a1"] != 1 {
		t.Fatal("deferral released the head or changed the result", r, head.released)
	}
	if !reflect.DeepEqual(r.Cache.CleanupReconciliation.Workers, []string{"worker"}) {
		t.Fatal(r.Cache.CleanupReconciliation)
	}
	// The project's next request runs, but not on the worker that its
	// pending release still holds.
	r = h.get("two")
	if r.Current() == nil || head.starts["two-a1"] != 1 || len(r.Current().Workers) != 0 {
		t.Fatal("the held worker was reused or the project stayed blocked", r)
	}
	leftovers, err := h.c.heldByPendingReleases()
	if err != nil || len(leftovers) != 1 || !reflect.DeepEqual(leftovers[0].Workers, []string{"worker"}) {
		t.Fatal(leftovers, err)
	}
	// A restart keeps the hold and the receipt.
	h.open(cfg)
	h.step()
	if r = h.get("one"); h.pendingReleases()["one-a1"] != "worker" || r.Attempts[0].CleanupReconciliation.VerifiedAt != a.CleanupReconciliation.VerifiedAt {
		t.Fatal(r, h.pendingReleases())
	}
	// The host comes back: its release is confirmed and frees the worker.
	worker.set(func(f *fake) { f.releaseError = nil })
	h.step()
	if !worker.released["one-a1"] || h.pendingReleases()["one-a1"] != "" {
		t.Fatal(worker.released, h.pendingReleases())
	}
	if leftovers, err = h.c.heldByPendingReleases(); err != nil || len(leftovers) != 0 {
		t.Fatal(leftovers, err)
	}
	// Publication then releases the head as before.
	if _, err := h.c.AckCache(publisher(h), "one", acknowledgment(h.get("one").Cache, "published")); err != nil {
		t.Fatal(err)
	}
	h.step()
	h.step()
	if !head.released["one-a1"] || h.get("one").State != StateSucceeded {
		t.Fatal(head.released, h.get("one"))
	}
}

// Before the deadline, the worker must still confirm. A worker that answers
// in time gives no deferred release.
func TestReachableWorkerCleanupNeedsNoDeferral(t *testing.T) {
	cfg := nativeConfig()
	cfg.CachePublicationWaitSeconds = 60
	head, worker := machine("head", envA), machine("worker", envA)
	worker.status.MaxRunningAttempts = 0
	h := start(t, cfg, head, worker)
	one := h.request("one")
	h.workers(1)
	h.submit(one)
	h.step()
	offlineWorkerEnd(h, head, "one")
	h.step()
	r := h.get("one")
	if r.Cache == nil || len(r.Current().CleanupDeferredWorkers) != 0 || !worker.released["one-a1"] {
		t.Fatal(r)
	}
}

func TestRetireMachineResolvesOnlyRetiredHeadRecoveryHold(t *testing.T) {
	cfg := nativeConfig()
	head, other := machine("head", envA), machine("other", envA)
	h := start(t, cfg, head, other)
	h.submit(h.request("one"))
	h.step()
	if h.get("one").Current().Machine != "head" {
		t.Fatal("placement chose another head")
	}
	// The attempt has not ended: its head cannot be retired yet.
	if _, err := RetireMachine(h.store, []string{"other"}, "head", h.now); err == nil {
		t.Fatal("retired the head of a running attempt")
	}
	code := 0
	raw, _ := json.Marshal(buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: "one-a1", State: StateSucceeded, BuildExitCode: &code, Cleanup: false, HeadRecoveryRequired: true, Error: "keep the head workspace: no space left on device"})
	head.set(func(f *fake) { f.results["one-a1"] = raw })
	h.step()
	r := h.get("one")
	if !r.Attempts[0].HeadRecoveryRequired {
		t.Fatal(r)
	}
	active, _, _ := h.store.Active()
	if owned, err := h.c.unpublishedAttempts(active, nil); err != nil || len(owned) != 1 {
		t.Fatal("the hold does not hold admission", owned, err)
	}
	// A machine still in the configuration is not retired.
	if _, err := RetireMachine(h.store, []string{"head", "other"}, "head", h.now); err == nil {
		t.Fatal("retired a configured machine")
	}
	// Another machine's retirement leaves the hold.
	done, err := RetireMachine(h.store, []string{"head"}, "other", h.now)
	if err != nil || len(done.Resolved) != 0 || !h.get("one").Attempts[0].HeadRecoveryRequired {
		t.Fatal(done, err)
	}
	done, err = RetireMachine(h.store, []string{"other"}, "head", h.now)
	if err != nil || !reflect.DeepEqual(done.Resolved, []string{"one-a1"}) {
		t.Fatal(done, err)
	}
	r = h.get("one")
	a := r.Attempts[0]
	if a.HeadRecoveryRequired || a.HeadRecoveryResolution == nil || a.HeadRecoveryResolution.Machine != "head" || r.State != StateSucceeded || !sameJSON(a.Result, raw) {
		t.Fatal("the resolution changed the outcome or kept the hold", r)
	}
	// The retirement deleted nothing on the head and frees admission.
	if head.released["one-a1"] {
		t.Fatal("retirement released the head")
	}
	active, _, _ = h.store.Active()
	if owned, err := h.c.unpublishedAttempts(active, nil); err != nil || len(owned) != 0 {
		t.Fatal(owned, err)
	}
}

func TestRetireMachineDropsItsPendingReleasesAndReportsUnpublishedWork(t *testing.T) {
	cfg := nativeConfig()
	cfg.CachePublicationWaitSeconds = 60
	head, worker := machine("head", envA), machine("worker", envA)
	worker.status.MaxRunningAttempts = 0
	h := start(t, cfg, head, worker)
	one := h.request("one")
	h.workers(1)
	h.submit(one)
	h.step()
	offlineWorkerEnd(h, head, "one")
	worker.set(func(f *fake) { f.unreachable = true })
	h.step()
	// The worker is lost for good while the attempt finalizes.
	if _, err := RetireMachine(h.store, []string{"head"}, "worker", h.now); err == nil {
		t.Fatal("retired a worker of an attempt that has not ended")
	}
	h.now = h.now.Add(time.Hour)
	h.step()
	h.step()
	if h.pendingReleases()["one-a1"] != "worker" || h.get("one").Cache == nil {
		t.Fatal(h.pendingReleases(), h.get("one"))
	}
	done, err := RetireMachine(h.store, []string{"head"}, "worker", h.now)
	if err != nil || len(done.Released) != 1 || done.Released[0] != (PendingRelease{"one-a1", "worker"}) || len(done.Unpublished) != 0 {
		t.Fatal(done, err)
	}
	if h.pendingReleases()["one-a1"] != "" {
		t.Fatal(h.pendingReleases())
	}
	// The unpublished head stays; retiring it reports the work and keeps it.
	done, err = RetireMachine(h.store, []string{"worker"}, "head", h.now)
	if err != nil || !reflect.DeepEqual(done.Unpublished, []string{"one"}) || h.get("one").Cache.State != "pending" {
		t.Fatal(done, err)
	}
	// The retired worker leaves the configuration. Publication then releases
	// the head and must not write the retired worker's release again.
	delete(h.m, "worker")
	h.open(cfg)
	if _, err := h.c.AckCache(publisher(h), "one", acknowledgment(h.get("one").Cache, "published")); err != nil {
		t.Fatal(err)
	}
	h.step()
	h.step()
	if !head.released["one-a1"] || len(h.pendingReleases()) != 0 {
		t.Fatal("publication resurrected a retired worker's release", head.released, h.pendingReleases())
	}
	active, _, err := h.store.Active()
	if err != nil {
		t.Fatal(err)
	}
	if owned, err := h.c.unpublishedAttempts(active, nil); err != nil || len(owned) != 0 {
		t.Fatal("admission still held after retirement and publication", owned, err)
	}
	if leftovers, err := h.c.heldByPendingReleases(); err != nil || len(leftovers) != 0 {
		t.Fatal(leftovers, err)
	}
}

// uncertainPreparationEnd ends a native attempt as a build does when Lake
// finished while a worker host still prepared: the build succeeded on the
// head, and the cancelled remote preparation left an uncertain workspace.
func uncertainPreparationEnd(h *harness, head *fake, name string) json.RawMessage {
	a := h.get(name).Current()
	result := buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: a.Name, State: StateSucceeded, BuildExitCode: new(int), HeadRetained: true, CleanupError: remotePreparationUncertain}
	result.Handles = append(result.Handles, (workspace.Spec{AttemptID: a.Name, ParticipantID: workspace.HeadParticipant}).Handle())
	for i := range a.Workers {
		result.Handles = append(result.Handles, (workspace.Spec{AttemptID: a.Name, ParticipantID: workspace.WorkerParticipant(i + 1)}).Handle())
		result.WorkerHosts = append(result.WorkerHosts, "http://"+a.Workers[i])
	}
	raw, _ := json.Marshal(result)
	head.set(func(f *fake) { f.results[a.Name] = raw })
	return raw
}

func TestPendingRemotePreparationAtBuildEndReconcilesWithItsWorker(t *testing.T) {
	cfg := nativeConfig()
	cfg.CachePublicationWaitSeconds = 60
	head, worker := machine("head", envA), machine("worker", envA)
	worker.status.MaxRunningAttempts = 0
	h := start(t, cfg, head, worker)
	one := h.request("one")
	h.workers(1)
	h.submit(one)
	h.step()
	raw := uncertainPreparationEnd(h, head, "one")
	h.step()
	r := h.get("one")
	a := r.Current()
	if r.State != StateFinalizing || r.Cache == nil || a.CleanupReconciliation == nil || len(a.CleanupDeferredWorkers) != 0 || !worker.released["one-a1"] || head.released["one-a1"] {
		t.Fatal("the worker's release did not repair the uncertain preparation", r, worker.released, head.released)
	}
	if _, err := h.c.AckCache(publisher(h), "one", acknowledgment(r.Cache, "published")); err != nil {
		t.Fatal(err)
	}
	h.step()
	h.step()
	r = h.get("one")
	if r.State != StateSucceeded || !head.released["one-a1"] || len(h.pendingReleases()) != 0 || !sameJSON(r.Attempts[0].Result, raw) || head.starts["one-a1"] != 1 {
		t.Fatal(r, head.released, h.pendingReleases())
	}
}

func TestPendingRemotePreparationWithUnreachableWorker(t *testing.T) {
	for _, end := range []string{"returns", "retired"} {
		t.Run(end, func(t *testing.T) {
			cfg := nativeConfig()
			cfg.CachePublicationWaitSeconds = 60
			head, worker := machine("head", envA), machine("worker", envA)
			worker.status.MaxRunningAttempts, worker.status.MaxWorkers = 0, 1
			h := start(t, cfg, head, worker)
			one := h.request("one")
			h.workers(1)
			h.submit(one)
			h.step()
			raw := uncertainPreparationEnd(h, head, "one")
			worker.set(func(f *fake) { f.unreachable = true })
			two := h.request("two")
			h.workers(1)
			h.submit(two)
			h.step()
			r := h.get("one")
			if r.State != StateFinalizing || r.Cache != nil || head.starts["two-a1"] != 0 {
				t.Fatal("before the deadline the worker must confirm", r)
			}
			// The host answers again at the deadline, but cannot release yet.
			worker.set(func(f *fake) { f.unreachable, f.releaseError = false, errors.New("prepare still holds the use lock") })
			h.now = r.Current().CachePublicationDeadline
			h.step()
			h.step()
			r = h.get("one")
			if r.State != StateSucceeded || r.Cache == nil || r.Cache.State != "pending" || !reflect.DeepEqual(r.Attempts[0].CleanupDeferredWorkers, []string{"worker"}) ||
				h.pendingReleases()["one-a1"] != "worker" || head.released["one-a1"] || !sameJSON(r.Attempts[0].Result, raw) {
				t.Fatal("deferral lost the hold or the unpublished head", r, h.pendingReleases(), head.released)
			}
			// The project goes on, but not on the held worker.
			if a := h.get("two").Current(); a == nil || len(a.Workers) != 0 || head.starts["two-a1"] != 1 {
				t.Fatal("the held worker was reused or the project stayed blocked", h.get("two"))
			}
			switch end {
			case "returns":
				worker.set(func(f *fake) { f.releaseError = nil })
				h.step()
				if !worker.released["one-a1"] || h.pendingReleases()["one-a1"] != "" {
					t.Fatal(worker.released, h.pendingReleases())
				}
			case "retired":
				delete(h.m, "worker")
				h.open(cfg)
				done, err := RetireMachine(h.store, []string{"head"}, "worker", h.now)
				if err != nil || len(done.Released) != 1 || len(done.Unpublished) != 0 {
					t.Fatal(done, err)
				}
			}
			if head.released["one-a1"] {
				t.Fatal("the unpublished head was released")
			}
			if _, err := h.c.AckCache(publisher(h), "one", acknowledgment(h.get("one").Cache, "published")); err != nil {
				t.Fatal(err)
			}
			h.step()
			h.step()
			if !head.released["one-a1"] || h.pendingReleases()["one-a1"] != "" {
				t.Fatal("publication left or resurrected a release", head.released, h.pendingReleases())
			}
			active, _, err := h.store.Active()
			if err != nil {
				t.Fatal(err)
			}
			owned, err := h.c.unpublishedAttempts(active, nil)
			if _, held := owned["one-a1"]; err != nil || held {
				t.Fatal("one-a1 still holds admission", owned, err)
			}
		})
	}
}

// A worker host that confirmed its release during reconciliation and was then
// retired before publication gets no new pending release from publication.
func TestRetiredConfirmedWorkerIsNotQueuedAgainAtPublication(t *testing.T) {
	cfg := nativeConfig()
	head, worker := machine("head", envA), machine("worker", envA)
	worker.status.MaxRunningAttempts = 0
	h := start(t, cfg, head, worker)
	one := h.request("one")
	h.workers(1)
	h.submit(one)
	h.step()
	offlineWorkerEnd(h, head, "one")
	h.step()
	r := h.get("one")
	if r.Cache == nil || r.Current().CleanupReconciliation == nil || len(r.Current().CleanupDeferredWorkers) != 0 || !worker.released["one-a1"] {
		t.Fatal(r)
	}
	// While the attempt finalizes, its worker cannot be retired. After the
	// deadline the request ends with publication still pending.
	if _, err := RetireMachine(h.store, []string{"head"}, "worker", h.now); err == nil {
		t.Fatal("retired a worker of a finalizing attempt")
	}
	h.now = r.Current().CachePublicationDeadline
	h.step()
	if r = h.get("one"); r.State != StateSucceeded || r.Cache.State != "pending" || len(h.pendingReleases()) != 0 {
		t.Fatal(r, h.pendingReleases())
	}
	delete(h.m, "worker")
	h.open(cfg)
	if done, err := RetireMachine(h.store, []string{"head"}, "worker", h.now); err != nil || len(done.Released) != 0 {
		t.Fatal(done, err)
	}
	if _, err := h.c.AckCache(publisher(h), "one", acknowledgment(r.Cache, "published")); err != nil {
		t.Fatal(err)
	}
	h.step()
	h.step()
	if !head.released["one-a1"] || len(h.pendingReleases()) != 0 || h.get("one").State != StateSucceeded {
		t.Fatal("publication queued a retired worker again", head.released, h.pendingReleases())
	}
}
