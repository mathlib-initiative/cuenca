package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
)

// admittingHead is a head machine that takes late workers.
type admittingHead struct {
	*fake
	// onAdmit runs at each call; its error is the call's answer.
	onAdmit func(name string, workers []attempt.Admission) error
	admits  [][]attempt.Admission
}

func (m *admittingHead) Admit(_ context.Context, name string, workers []attempt.Admission) error {
	m.mu.Lock()
	m.admits = append(m.admits, slices.Clone(workers))
	onAdmit := m.onAdmit
	m.mu.Unlock()
	if onAdmit != nil {
		return onAdmit(name, workers)
	}
	return nil
}

func growthConfig() Config {
	return Config{Toolchains: fixtureToolchains(envA), Projects: map[string]Project{"tauceti": {SourceFormat: "git-recipe-v2", DeadlineSeconds: 600,
		MaxRemoteWorkers: 6, WorkerSlots: 24}}, ReserveBytes: 1}
}

func worker(name string, slots int) *fake {
	m := machine(name, envA)
	m.status.MaxRunningAttempts, m.status.HeadWorkerSlots, m.status.MaxWorkers, m.status.MaxSlots = 0, nil, 2, slots
	return m
}

// openGrowth opens a controller whose head takes late workers; a second call
// is a restart on the same store.
func (h *harness) openGrowth(cfg Config, head *admittingHead) {
	h.t.Helper()
	if h.store != nil {
		h.store.Close()
	}
	store, err := OpenStore(h.root)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { store.Close() })
	machines := []Machine{head}
	for name, m := range h.m {
		if name != head.name {
			machines = append(machines, m)
		}
	}
	c, err := New(store, cfg, machines, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	c.Now = func() time.Time { return h.now }
	store.Now = c.Now
	h.c, h.store = c, store
}

// A normal request starts on the workers that are free, and grows to its
// wish as new machines join: each reservation is in the record before the
// head hears of it, the head gets the whole list again after a restart, and
// the end of the attempt releases every reserved host.
func TestAttemptGrowsToItsWishAsMachinesJoin(t *testing.T) {
	head := &admittingHead{fake: machine("head", envA)}
	large, small := worker("large", 6), worker("small", 2)
	h := start(t, growthConfig(), head.fake, large, small)
	h.openGrowth(growthConfig(), head)
	// A targeted build grows too; only the scheduler needs a full build.
	r := h.request("r1")
	h.workers(6)
	h.submit(r)
	h.step()
	a := *h.get("r1").Current()
	if !slices.Equal(a.Workers, []string{"large", "small"}) || a.MaxLateWorkers != 4 || a.MaxLateSlots != 96 || a.LateWorkers != 0 {
		t.Fatalf("placement: %+v", a)
	}
	initial := head.specs["r1-a1"]
	if initial.MaxLateWorkers != 4 || initial.MaxLateSlots != 96 || fmt.Sprint(initial.WorkerSlotsByHost) != "map[large:6 small:2]" {
		t.Fatalf("the head's spec lacks the ceiling: %+v", initial)
	}
	// Four 32-core machines join the fleet.
	var fresh []Machine
	for i := 1; i <= 4; i++ {
		m := worker(fmt.Sprintf("new%d", i), 32)
		h.m[m.name] = m
		fresh = append(fresh, m)
	}
	if err := h.c.AddMachines(fresh); err != nil {
		t.Fatal(err)
	}
	// The first answer is lost: the head may hold the list or not.
	head.onAdmit = func(name string, workers []attempt.Admission) error {
		record, err := h.store.Load("r1")
		if err != nil || record.Current().LateWorkers != len(workers) {
			t.Errorf("the head heard of late workers before their reservation: %+v %v", record.Current(), err)
		}
		return errDown
	}
	h.step()
	a = *h.get("r1").Current()
	want := []attempt.Admission{{Name: "new1", Slots: 24}, {Name: "new2", Slots: 24}, {Name: "new3", Slots: 24}, {Name: "new4", Slots: 24}}
	if len(head.admits) != 1 || !slices.Equal(head.admits[0], want) || a.LateWorkers != 4 || a.LateAdmitted != 0 || len(a.Workers) != 6 {
		t.Fatalf("reservation: %+v, admits %v", a, head.admits)
	}
	slots := 0
	for _, s := range a.WorkerSlotsByHost {
		slots += s
	}
	if slots != 6+2+4*24 {
		t.Fatalf("slots %v", a.WorkerSlotsByHost)
	}
	// The reserved slots are held: a second request finds no room there.
	free := freeCapacity(map[string]*MachineStatus{"new1": &h.m["new1"].status}, []Record{*h.get("r1")}, nil)
	if free["new1"].slots != 8 || free["new1"].workers != 1 {
		t.Fatalf("free %+v", free["new1"])
	}
	// The spec of the attempt's start does not change.
	if got := h.c.spec(*h.get("r1"), a); fmt.Sprint(got) != fmt.Sprint(initial) {
		t.Fatalf("spec changed:\n%+v\n%+v", got, initial)
	}
	// A restart sends the same list again and reserves nothing new.
	head.onAdmit = nil
	h.openGrowth(growthConfig(), head)
	h.step()
	h.step()
	a = *h.get("r1").Current()
	if len(head.admits) != 2 || !slices.Equal(head.admits[1], want) || a.LateAdmitted != 4 || len(a.Workers) != 6 {
		t.Fatalf("after restart: %+v, admits %v", a, head.admits)
	}
	// The build could not prove its cleanup: every reserved host is released.
	raw, _ := json.Marshal(buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: "r1-a1", State: "succeeded", Cleanup: false, CleanupError: "release: lost"})
	head.set(func(f *fake) { f.results["r1-a1"] = raw })
	h.step()
	for _, name := range a.Workers {
		if !h.m[name].released["r1-a1"] {
			t.Fatalf("%s not released; pending %v", name, h.pendingReleases())
		}
	}
}

func TestConnectivityAcrossLargeFleet(t *testing.T) {
	heads := []*fake{machine("head-a", envA), machine("head-b", envA)}
	for i, head := range heads {
		head.status.Roster.Since = int64(i + 1)
		head.status.MaxWorkers = 0
		head.status.MaxRunningAttempts = 1
	}
	machines := slices.Clone(heads)
	for i := range 148 {
		w := worker(fmt.Sprintf("worker-%03d", i), 2)
		w.status.MaxWorkers = 1
		w.status.Roster.Through = 2
		if i < 20 {
			w.status.Roster.Through = 1
		}
		machines = append(machines, w)
	}
	h := start(t, growthConfig(), machines...)
	h.workers(48)
	for _, name := range []string{"first", "second"} {
		h.submit(h.request(name))
	}
	h.step()
	used := map[string]bool{}
	for _, name := range []string{"first", "second"} {
		a := h.get(name).Current()
		if a == nil || len(a.Workers) != 48 {
			t.Fatalf("%s did not get its workers: %+v", name, a)
		}
		for _, w := range a.Workers {
			if used[w] || !h.m[a.Machine].status.Roster.Connected(h.m[w].status.Roster) {
				t.Fatalf("invalid placement of %s on %s", w, a.Machine)
			}
			used[w] = true
		}
	}
}

// Without WorkerSlots a late worker takes at most defaultLateWorkerSlots.
func TestLateCeilingWithoutProjectWorkerSlots(t *testing.T) {
	var a Attempt
	a.Workers = []string{"remote"}
	lateCeiling(&a, Project{}, 5)
	if a.MaxLateWorkers != 4 || a.MaxLateSlots != 4*defaultLateWorkerSlots {
		t.Fatalf("%+v", a)
	}
	b := Attempt{Workers: []string{"a", "b"}}
	lateCeiling(&b, Project{WorkerSlots: 24}, 2)
	if b.MaxLateWorkers != 0 || b.MaxLateSlots != 0 {
		t.Fatalf("%+v", b)
	}
}

func TestConnectivityForPreparation(t *testing.T) {
	oldHead, newHead := machine("z-old", envA), machine("a-new", envA)
	oldHead.status.HeadWorkerSlots, newHead.status.HeadWorkerSlots = new(0), new(0)
	// Otherwise each head can also offer compiler slots to the other.
	oldHead.status.MaxWorkers, newHead.status.MaxWorkers = 0, 0
	oldHead.status.Roster.Since, newHead.status.Roster.Since = 1, 3
	owner := worker("owner", 6)
	owner.status.Roster.Through = 2
	h := start(t, growthConfig(), oldHead, newHead, owner)
	h.submit(h.request("old"))
	h.step()
	if a := h.get("old").Current(); a == nil || a.Machine != "z-old" || !slices.Equal(a.Workers, []string{"owner"}) {
		t.Fatalf("prepared on a head without a usable worker: %+v", a)
	}
}

func TestConnectivityAtPlacementAndGrowth(t *testing.T) {
	head := &admittingHead{fake: machine("new-head", envA)}
	head.status.Roster.Since = 3
	owner, managed := worker("owner", 6), worker("managed", 4)
	owner.status.Roster.Through = 2
	h := start(t, growthConfig(), head.fake, owner, managed)
	h.openGrowth(growthConfig(), head)
	h.submit(h.request("new"))
	h.step()
	h.step()
	if a := h.get("new").Current(); a == nil || !slices.Equal(a.Workers, []string{"managed"}) || len(head.admits) != 0 {
		t.Fatalf("reserved an unreachable worker: %+v", a)
	}
	owner.set(func(f *fake) { f.status.Roster.Through = 3 })
	h.step()
	if len(head.admits) != 1 || len(head.admits[0]) != 1 || head.admits[0][0].Name != "owner" {
		t.Fatalf("did not admit newly reachable worker: %v", head.admits)
	}
}
