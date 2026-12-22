package controller

import (
	"fmt"
	"testing"
)

//go:fix inline
func headCapacity(slots int) *int { return new(slots) }

func TestExecutionCapacityWaitsForReservedRemoteWorker(t *testing.T) {
	h, head, _ := reserveCapacity(t, 16)
	head.status.HeadWorkerSlots = new(0)
	first := h.wide("first")
	if len(first.Workers) != 1 || first.HeadWorkerSlots == nil || *first.HeadWorkerSlots != 0 {
		t.Fatalf("first placement: %+v", first)
	}
	r := h.request("second")
	h.workers(1)
	h.submit(r)
	h.step()
	if got := h.get("second"); got.State != StateQueued || len(got.Attempts) != 0 {
		t.Fatalf("busy workers consumed an attempt: %+v", got)
	}
	head.end(first.Name, StateSucceeded, "", "")
	h.step()
	h.step() // Capacity stays reserved until the preceding release is confirmed.
	got := h.get("second")
	if got.State != StateRunning || len(got.Attempts) != 1 || fmt.Sprint(got.Current().Workers) != "[m2]" {
		t.Fatalf("did not start after capacity returned: %+v", got)
	}
}

func TestExecutionCapacityRequiresOnlyOneAvailableRemote(t *testing.T) {
	h, head, _ := reserveCapacity(t, 8)
	head.status.HeadWorkerSlots = new(0)
	r := h.request("one")
	h.workers(2)
	h.submit(r)
	h.step()
	if a := h.get("one").Current(); a == nil || len(a.Workers) != 1 || a.WorkerSlots != 8 {
		t.Fatalf("one remote should suffice: %+v", a)
	}
}

func TestExecutionCapacityUnknownOrZeroHeadWaitsUntilAdvertised(t *testing.T) {
	for _, known := range []bool{false, true} {
		t.Run(fmt.Sprint(known), func(t *testing.T) {
			head := machine("head", envA)
			head.status.HeadWorkerSlots = nil
			if known {
				head.status.HeadWorkerSlots = new(0)
			}
			h := start(t, config(), head)
			h.submit(h.request("one"))
			h.step()
			if got := h.get("one"); got.State != StateQueued || len(got.Attempts) != 0 {
				t.Fatalf("invented head capacity: %+v", got)
			}
			view, err := h.c.Overview()
			if err != nil || len(view.Machines) != 1 || (view.Machines[0].HeadWorkerSlots != nil) != known {
				t.Fatalf("unknown/zero capability is not visible: %+v, %v", view, err)
			}
			head.set(func(f *fake) { f.status.HeadWorkerSlots = new(4) })
			h.step()
			a := h.get("one").Current()
			if a == nil || len(a.Workers) != 0 || a.HeadWorkerSlots == nil || *a.HeadWorkerSlots != 4 {
				t.Fatalf("head-only placement: %+v", a)
			}
		})
	}
}

func TestExecutionCapacityUnknownHeadCanUseKnownRemote(t *testing.T) {
	h, head, _ := reserveCapacity(t, 8)
	head.status.HeadWorkerSlots = nil
	if a := h.wide("one"); a.HeadWorkerSlots != nil || len(a.Workers) != 1 {
		t.Fatalf("remote execution should not invent head capacity: %+v", a)
	}
}

func TestExecutionCapacityChoosesCapableAlternativeHead(t *testing.T) {
	zero, capable := machine("a", envA), machine("b", envA)
	zero.status.HeadWorkerSlots = new(0)
	capable.status.HeadWorkerSlots = new(2)
	h := start(t, config(), zero, capable)
	h.submit(h.request("one"))
	h.step()
	if a := h.get("one").Current(); a == nil || a.Machine != "b" {
		t.Fatalf("incapable first head blocked a valid alternative: %+v", a)
	}
}
