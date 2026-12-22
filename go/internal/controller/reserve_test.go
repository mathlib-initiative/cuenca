package controller

import (
	"encoding/json"
	"fmt"
	"maps"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
)

// reserveCapacity starts a controller with one machine that takes attempts and
// one that gives workers only.
func reserveCapacity(t *testing.T, workerSlots int) (*harness, *fake, *fake) {
	head, host := machine("m1", envA), machine("m2", envA)
	head.status.MaxRunningAttempts, head.status.MaxWorkers = 8, 0
	host.status.MaxRunningAttempts, host.status.MaxWorkers, host.status.MaxSlots = 0, 4, 16
	cfg := config()
	project := cfg.Projects["tauceti"]
	project.WorkerSlots = workerSlots
	cfg.Projects["tauceti"] = project
	return start(t, cfg, head, host), head, host
}

func (h *harness) wide(name string) *Attempt {
	h.t.Helper()
	r := h.request(name)
	h.workers(1)
	h.submit(r)
	h.step()
	a := h.get(name).Current()
	if a == nil {
		h.t.Fatalf("%s was not placed: %+v", name, h.get(name))
	}
	return a
}

func TestAnAttemptHoldsItsWorkerHostUntilItEnds(t *testing.T) {
	h, head, host := reserveCapacity(t, 0)
	// Without a count of its own the project takes a whole worker host.
	first := h.wide("first")
	if fmt.Sprint(first.Workers) != "[m2]" || first.WorkerSlots != 16 || head.specs["first-a1"].WorkerSlots != 16 {
		t.Fatalf("first: %+v, spec %+v", first, head.specs["first-a1"])
	}
	// The machine reports no worker yet: the build has not started it.
	// The place is held all the same, and the next attempt runs without a
	// worker host and is not abandoned on a refusal.
	if second := h.wide("second"); len(second.Workers) != 0 || second.WorkerSlots != 0 {
		t.Fatalf("second: %+v", second)
	}
	// The worker is reported; it is the first attempt's and counts once.
	host.set(func(f *fake) { f.status.Workers = []WorkerUse{{Attempt: "first-a1", Slots: 16}} })
	if third := h.wide("third"); len(third.Workers) != 0 {
		t.Fatalf("third: %+v", third)
	}
	// The attempt ends and its worker is gone: the host is free again.
	host.set(func(f *fake) { f.status.Workers = nil })
	head.end("first-a1", "succeeded", "", "")
	h.step()
	if fourth := h.wide("fourth"); fmt.Sprint(fourth.Workers) != "[m2]" {
		t.Fatalf("fourth: %+v", fourth)
	}
}

func TestAttemptsShareAWorkerHostByTheProjectsSlots(t *testing.T) {
	h, _, _ := reserveCapacity(t, 8)
	for _, name := range []string{"a", "b"} {
		if got := h.wide(name); fmt.Sprint(got.Workers) != "[m2]" || got.WorkerSlots != 8 {
			t.Fatalf("%s: %+v", name, got)
		}
	}
	if got := h.wide("c"); len(got.Workers) != 0 {
		t.Fatalf("c: %+v", got)
	}
	if view, err := h.c.Overview(); err != nil || view.Machines[1].MaxSlots != 16 || view.Machines[1].MaxWorkers != 4 {
		t.Fatalf("%+v %v", view, err)
	}
	// The count of workers bounds too: with capacity for one worker, slots are left over.
	h2, _, host2 := reserveCapacity(t, 4)
	host2.status.MaxWorkers = 1
	if got := h2.wide("a"); fmt.Sprint(got.Workers) != "[m2]" {
		t.Fatalf("a: %+v", got)
	}
	if got := h2.wide("b"); len(got.Workers) != 0 {
		t.Fatalf("b: %+v", got)
	}
}

func TestDifferentWorkerHostsReserveTheirOwnSlots(t *testing.T) {
	for _, ceiling := range []int{0, 24} {
		t.Run(fmt.Sprint(ceiling), func(t *testing.T) {
			head, small, large := machine("m1", envA), machine("m2", envA), machine("m3", envA)
			head.status.MaxRunningAttempts, head.status.HeadWorkerSlots = 8, new(0)
			small.status.MaxRunningAttempts, small.status.MaxSlots = 0, 8
			large.status.MaxRunningAttempts, large.status.MaxSlots = 0, 36
			cfg := config()
			project := cfg.Projects["tauceti"]
			project.WorkerSlots = ceiling
			cfg.Projects["tauceti"] = project
			h := start(t, cfg, head, small, large)

			r := h.request("mixed")
			h.workers(2)
			h.submit(r)
			h.step()
			largeSlots := 36
			if ceiling > 0 {
				largeSlots = ceiling
			}
			want := map[string]int{"m2": 8, "m3": largeSlots}
			record := h.get("mixed")
			placed, spec := record.Current(), head.specs["mixed-a1"]
			if placed == nil || fmt.Sprint(placed.Workers) != "[m2 m3]" || placed.WorkerSlots != 0 || !maps.Equal(placed.WorkerSlotsByHost, want) || !maps.Equal(spec.WorkerSlotsByHost, want) {
				t.Fatalf("placement %+v, start spec %+v", placed, spec)
			}
			statuses := map[string]*MachineStatus{"m2": &small.status, "m3": &large.status}
			free := freeCapacity(statuses, []Record{*record}, nil)
			if free["m2"].slots != 0 || free["m3"].slots != 36-largeSlots {
				t.Fatalf("free slots after placement: small=%d large=%d", free["m2"].slots, free["m3"].slots)
			}
			leftover := *placed
			leftover.Workers = []string{"m3"}
			free = freeCapacity(statuses, nil, []Attempt{leftover})
			if free["m2"].slots != 8 || free["m3"].slots != 36-largeSlots {
				t.Fatalf("free slots during cleanup: small=%d large=%d", free["m2"].slots, free["m3"].slots)
			}
		})
	}
}

func TestWorkerHostShortOfFreeSpaceIsNotChosen(t *testing.T) {
	h, _, host := reserveCapacity(t, 8)
	host.set(func(f *fake) { f.status.FreeBytes, f.status.MinFreeBytes = 10<<30, 20<<30 })
	if got := h.wide("a"); len(got.Workers) != 0 {
		t.Fatalf("a: %+v", got)
	}
	host.set(func(f *fake) { f.status.FreeBytes = 30 << 30 })
	if got := h.wide("b"); fmt.Sprint(got.Workers) != "[m2]" {
		t.Fatalf("b: %+v", got)
	}
}

func TestWorkersOfOtherBuildsTakeCapacity(t *testing.T) {
	h, head, host := reserveCapacity(t, 8)
	// A build that the controller did not place holds 12 of the 16 slots.
	host.set(func(f *fake) { f.status.Workers = []WorkerUse{{Attempt: "operator-build", Slots: 12}} })
	if got := h.wide("a"); len(got.Workers) != 0 {
		t.Fatalf("a: %+v", got)
	}
	host.set(func(f *fake) { f.status.Workers = []WorkerUse{{Attempt: "operator-build", Slots: 8}} })
	if got := h.wide("b"); fmt.Sprint(got.Workers) != "[m2]" {
		t.Fatalf("b: %+v", got)
	}
	// The controller holds capacity for the worker of an attempt that it
	// abandoned until it releases the attempt on the worker host. After that
	// the worker takes capacity while the machine reports it.
	host.set(func(f *fake) { f.status.Workers = []WorkerUse{{Attempt: "b-a1", Slots: 8}} })
	head.set(func(f *fake) { delete(f.specs, "b-a1") })
	h.step()
	if got := h.get("b"); got.Attempts[0].Outcome != OutcomeAbandoned {
		t.Fatalf("b: %+v", got)
	}
	// b's second attempt holds 8 slots; the abandoned attempt's worker 8 more.
	if got := h.get("b").Current(); got == nil || fmt.Sprint(got.Workers) != "[m2]" {
		t.Fatalf("b again: %+v", h.get("b"))
	}
	if got := h.wide("c"); len(got.Workers) != 0 {
		t.Fatalf("c: %+v", got)
	}
}

func TestAnAttemptWithoutRecordedSlotsHoldsTheWholeHost(t *testing.T) {
	h, _, _ := reserveCapacity(t, 4)
	a := h.wide("old")
	// The attempt's record names no worker slots.
	record := *h.get("old")
	record.Attempts[0].WorkerSlots = 0
	if err := h.store.Save(record); err != nil {
		t.Fatal(err)
	}
	if got := h.wide("new"); len(got.Workers) != 0 {
		t.Fatalf("new: %+v after %+v", got, a)
	}
}

func TestWorkerHostsAreChosenByLoadAndFreeCapacity(t *testing.T) {
	head, busy, idle, full := machine("m1", envA), machine("m2", envA), machine("m3", envA), machine("m4", envA)
	head.status.MaxRunningAttempts = 8
	for _, m := range []*fake{busy, idle, full} {
		m.status.MaxRunningAttempts, m.status.MaxWorkers, m.status.MaxSlots = 0, 4, 16
	}
	busy.status.Attempts, busy.status.MaxRunningAttempts = 3, 0
	full.status.Workers = []WorkerUse{{Attempt: "x", Slots: 12}}
	cfg := config()
	project := cfg.Projects["tauceti"]
	project.WorkerSlots = 8
	cfg.Projects["tauceti"] = project
	h := start(t, cfg, head, busy, idle, full)
	if got := h.wide("a"); fmt.Sprint(got.Workers) != "[m3]" {
		t.Fatalf("a: %+v", got)
	}
	r := h.request("b")
	h.workers(2)
	h.submit(r)
	h.step()
	// The idle host has capacity for one more; the full one has none.
	if got := h.get("b").Current(); fmt.Sprint(got.Workers) != "[m2 m3]" {
		t.Fatalf("b: %+v", got)
	}
}

func TestEndedAttemptHoldsItsWorkerHostUntilTheHostIsCleanedUp(t *testing.T) {
	h, head, host := reserveCapacity(t, 0)
	if got := h.wide("first"); fmt.Sprint(got.Workers) != "[m2]" {
		t.Fatalf("%+v", got)
	}
	// The build ends and reports that it could not clean up. Its worker
	// may still run on the worker host, which does not answer at this time.
	b, _ := json.Marshal(buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: "first-a1", State: "succeeded", Cleanup: false})
	head.set(func(f *fake) { f.results["first-a1"] = b })
	host.set(func(f *fake) { f.unreachable = true })
	h.step()
	if h.get("first").State != StateSucceeded || h.pendingReleases()["first-a1"] != "m2" {
		t.Fatal(h.get("first"), h.pendingReleases())
	}
	// The host answers again, and its report is older than the worker's
	// start. The controller has not released the attempt there yet: the
	// capacity is still the attempt's.
	host.set(func(f *fake) { f.unreachable = false })
	leftovers, err := h.c.heldByPendingReleases()
	if err != nil || len(leftovers) != 1 || fmt.Sprint(leftovers[0].Workers) != "[m2]" {
		t.Fatal(leftovers, err)
	}
	status, _ := host.Status(t.Context())
	if free := freeCapacity(map[string]*MachineStatus{"m2": &status}, nil, leftovers)["m2"]; free.slots != 0 || free.workers != 3 {
		t.Fatalf("%+v", free)
	}
	// After the release the host is free.
	h.step()
	if len(h.pendingReleases()) != 0 || !host.released["first-a1"] {
		t.Fatal(h.pendingReleases())
	}
	if got := h.wide("second"); fmt.Sprint(got.Workers) != "[m2]" {
		t.Fatalf("%+v", got)
	}
}
