package controller

import (
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	"github.com/mathlib-initiative/cuenca/go/internal/preparation"
)

// A request that waits with a ready source keeps its source through one
// missed status poll; only a machine unreachable for longer than
// unreachableAfter gives it up.
func TestAPreparedSourceSurvivesOneMissedPoll(t *testing.T) {
	m1 := machine("m1", envA)
	h := start(t, config(), m1)
	m1.set(func(f *fake) { f.prepareHold = true })
	r := h.request("r")
	h.submit(r)
	h.step()
	// The source becomes ready while the machine is short of space: the request waits.
	m1.set(func(f *fake) {
		f.status.FreeBytes, f.status.MinFreeBytes = 1, 2
		f.preparations["r-p1"] = preparation.Status{Name: "r-p1", State: preparation.StateEnded,
			Result: &preparation.Result{State: preparation.Succeeded, Toolchain: pin, ToolchainSHA256: fixtureToolchains(envA)[pin].SHA256, SourceSHA256: sourceOf(r.Commit), SourceBytes: 100}}
	})
	h.step()
	if r := h.get("r"); r.Source == nil || r.Current() != nil {
		t.Fatalf("the request should wait with its source: %+v", r)
	}
	h.now = h.now.Add(10 * time.Minute)
	m1.set(func(f *fake) { f.unreachable = true })
	h.step()
	if r := h.get("r"); r.Source == nil || len(r.Preparations) != 1 {
		t.Fatalf("one missed poll gave up the source: %+v", r)
	}
	h.now = h.now.Add(unreachableAfter + time.Minute)
	h.step()
	if r := h.get("r"); r.Source != nil {
		t.Fatalf("a machine unreachable for longer than unreachableAfter keeps the source: %+v", r)
	}
}

// An attempt that could have published but ended without an output map
// marks the outboxes of its machines.
func TestAFailedBuildWithoutAMapMarksItsOutboxes(t *testing.T) {
	m := machine("head", envA)
	h := start(t, nativeConfig(), m)
	h.instances(map[string]string{"head": instance1})
	h.submit(h.request("one"))
	h.step()
	exit := 1
	raw, _ := json.Marshal(buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: "one-a1", State: StateFailed, Failure: buildrun.FailureBuild, BuildExitCode: &exit, Cleanup: true, HeadRetained: true})
	m.set(func(f *fake) { f.results["one-a1"] = raw; f.cacheError = os.ErrNotExist })
	h.step()
	if r := h.get("one"); r.State != StateFailed || r.Cache != nil {
		t.Fatal(r)
	}
	// The head is idle and its attempt released, so the mark is delivered in
	// the same step: either it waits, or the host was asked with it.
	marks := append(h.outboxMarks(), m.outboxCalls()...)
	if len(marks) != 1 || marks[0].Attempt != "one-a1" || marks[0].Machine != "head" || marks[0].InstanceID != instance1 {
		t.Fatalf("marks and calls %+v", marks)
	}
}

// A machine that a reload adds carries its installation identity, so
// its attempts get outbox marks without a restart.
func TestAReloadedMachineCarriesItsInstallation(t *testing.T) {
	h := start(t, nativeConfig(), machine("m1", envA))
	added := machine("m2", envA)
	added.instance = instance2
	if err := h.c.AddMachines([]Machine{added}); err != nil {
		t.Fatal(err)
	}
	h.m["m2"] = added
	record := Record{Request: h.request("r")}
	a := Attempt{Name: "r-a1", Machine: "m2", NativeCache: true, CacheKey: envA}
	if err := h.c.queueOutboxRelease(record, a); err != nil {
		t.Fatal(err)
	}
	if marks := h.outboxMarks(); len(marks) != 1 || marks[0].Machine != "m2" || marks[0].InstanceID != instance2 {
		t.Fatalf("marks %+v", marks)
	}
}

// A preparation release that gets no answer skips the machine's other marks
// in this step and sends no cancel; a refusal sends the cancel.
func TestPreparationReleaseSkipsAMachineWithoutAnswer(t *testing.T) {
	m1 := machine("m1", envA)
	h := start(t, config(), m1)
	for _, name := range []string{"a-p1", "b-p1", "c-p1"} {
		if err := h.store.AddPendingPreparationRelease(name, "m1"); err != nil {
			t.Fatal(err)
		}
	}
	m1.set(func(f *fake) { f.prepReleaseError = errors.New("connection reset") })
	if err := h.c.releasePreparations(h.t.Context(), map[string]*MachineStatus{"m1": {}}); err != nil {
		t.Fatal(err)
	}
	if m1.prepReleaseCalls != 1 || m1.prepCancels != 0 {
		t.Fatalf("calls %d cancels %d", m1.prepReleaseCalls, m1.prepCancels)
	}
	m1.set(func(f *fake) {
		f.prepReleaseError, f.prepReleaseCalls = &hostservice.StatusError{Code: 409, Text: "running"}, 0
		f.preparations["a-p1"] = preparation.Status{Name: "a-p1", State: preparation.StateRunning}
	})
	if err := h.c.releasePreparations(h.t.Context(), map[string]*MachineStatus{"m1": {}}); err != nil {
		t.Fatal(err)
	}
	if m1.prepReleaseCalls != 3 || m1.prepCancels != 3 {
		t.Fatalf("a refusal keeps the machine available and cancels: calls %d cancels %d", m1.prepReleaseCalls, m1.prepCancels)
	}
}
