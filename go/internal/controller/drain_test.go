package controller

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
)

func (h *harness) view(name string) MachineView {
	h.t.Helper()
	v, err := h.c.Overview()
	if err != nil {
		h.t.Fatal(err)
	}
	for _, m := range v.Machines {
		if m.Name == name {
			return m
		}
	}
	h.t.Fatalf("machine %s is not in the overview", name)
	return MachineView{}
}

func TestADrainingMachineTakesNoNewWorkAndFinishesItsAttempt(t *testing.T) {
	m1, m2 := machine("m1", envA), machine("m2", envA)
	h := start(t, config(), m1, m2)
	if err := h.c.SetDrain([]string{"m1"}); err != nil {
		t.Fatal(err)
	}
	// m1 neither prepares, nor heads, nor gives a worker host.
	a := h.wide("a")
	if a.Machine != "m2" || len(a.Workers) != 0 || h.get("a").Preparations[0].Machine != "m2" {
		t.Fatalf("placed on a draining machine: %+v %+v", a, h.get("a").Preparations)
	}
	if v := h.view("m1"); !v.Draining || !v.Empty {
		t.Fatalf("m1: %+v", v)
	}
	// m2 drains while it runs the attempt: the attempt continues and ends.
	if err := h.c.SetDrain([]string{"m2"}); err != nil {
		t.Fatal(err)
	}
	h.step()
	if v := h.view("m2"); !v.Draining || v.Empty || v.Work.HeadAttempts != 1 {
		t.Fatalf("m2 while it runs: %+v", v)
	}
	if err := h.c.RemoveMachines([]string{"m2"}); err == nil || !strings.Contains(err.Error(), "still has work") {
		t.Fatalf("removed a machine with a running attempt: %v", err)
	}
	m2.end(a.Name, "succeeded", "", "")
	h.step()
	h.step()
	if h.get("a").State != StateSucceeded {
		t.Fatalf("the attempt on the draining machine did not end: %+v", h.get("a"))
	}
	if v := h.view("m2"); !v.Empty {
		t.Fatalf("m2 after its attempt: %+v", v)
	}
	// m1 no longer drains; it is not removable.
	if err := h.c.RemoveMachines([]string{"m1"}); err == nil || !strings.Contains(err.Error(), "not draining") {
		t.Fatalf("removed a machine that does not drain: %v", err)
	}
	if err := h.c.RemoveMachines([]string{"m2"}); err != nil {
		t.Fatal(err)
	}
	if names := h.c.machineNames(); !slices.Equal(names, []string{"m1"}) {
		t.Fatalf("machines after the removal: %v", names)
	}
	// The next request runs on the remaining machine.
	if b := h.wide("b"); b.Machine != "m1" {
		t.Fatalf("b: %+v", b)
	}
}

func TestAHeadTakesWorkerHostsOfItsOwnRevisionOnly(t *testing.T) {
	head, same, other := machine("m1", envA), machine("m2", envA), machine("m3", envA)
	head.status.CuencaRevision, same.status.CuencaRevision, other.status.CuencaRevision = "r1", "r1", "r2"
	for _, m := range []*fake{same, other} {
		m.status.MaxRunningAttempts = 0
	}
	h := start(t, config(), head, same, other)
	h.workers(2)
	h.submit(h.request("a"))
	h.step()
	if a := h.get("a").Current(); a == nil || a.Machine != "m1" || fmt.Sprint(a.Workers) != "[m2]" {
		t.Fatalf("a: %+v", a)
	}
}

func TestAHeadAttemptHoldsItsHeadSlotsOnItsMachine(t *testing.T) {
	head := machine("m1", envA)
	slots := 8
	head.status.HeadWorkerSlots, head.status.MaxSlots = &slots, 16
	statuses := map[string]*MachineStatus{"m1": &head.status}
	running := Record{Attempts: []Attempt{{Name: "r-a1", Machine: "m1", HeadWorkerSlots: &slots}}}
	if free := freeCapacity(statuses, []Record{running}, nil); free["m1"].slots != 8 {
		t.Fatalf("free slots %d, want 8", free["m1"].slots)
	}
}

func TestReloadAcceptsDrainMarksAndTheRemovalOfDrainingMachines(t *testing.T) {
	dir := t.TempDir()
	token := func(name string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(strings.Repeat(name[:1], 40)+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	ci := token("ci")
	tlsFields, h1 := configTLS(t)
	_, h2 := configTLS(t)
	policy := filepath.Join(dir, "policy.json")
	if err := os.WriteFile(policy, []byte(`{"version":1,"projects":{"tauceti":{"package_dir":".","prepare":"locked","repository":"https://github.com/TauCetiProject/TauCeti",
		"build":{"deadline_seconds":600}}},"access":{"principals":{"ci":{"projects":["tauceti"],"priority":2}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	m1 := `{"name":"m1","url":"https://10.0.0.2:8090","certificate":` + h1 + `}`
	m2 := `{"name":"m2","url":"https://10.0.0.3:8090","certificate":` + h2 + `%s}`
	file := func(machines ...string) File {
		path := filepath.Join(dir, "controller.json")
		content := `{"reserve_bytes":1,"policy_file":"` + policy + `",` + tlsFields + `,"toolchains":{"` + pin + `":{"cache_key":"` + envA + `","sha256":"` + strings.Repeat("d", 64) + `"}},"machines":[` + strings.Join(machines, ",") +
			`],"credentials":{"principals":{"ci":"` + ci + `"}}}`
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		f, err := ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	tracked := func(rev int64, data string) File {
		f := file(m1)
		f.Machines[0].Topology = "public"
		f.Topologies = map[string]*hostservice.Topology{"public": {Revision: rev, Data: []byte(data), Signature: []byte("signature"), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(data)))}}
		return f
	}
	if advance, err := tracked(1, "first").Reload(tracked(3, "third")); err != nil || len(advance.refreshed) != 1 {
		t.Fatalf("topology reload: %+v, %v", advance, err)
	}
	for _, bad := range []File{tracked(2, "earlier"), tracked(3, "different")} {
		if _, err := tracked(3, "third").Reload(bad); err == nil {
			t.Fatal("accepted conflicting topology")
		}
	}
	running := file(m1, fmt.Sprintf(m2, ""))
	// A drain mark is a change that a reload accepts.
	draining := file(m1, fmt.Sprintf(m2, `,"drain":true`))
	change, err := running.Reload(draining)
	if err != nil || len(change.Added) != 0 || len(change.Removed) != 0 || !slices.Equal(change.Draining, []string{"m2"}) {
		t.Fatalf("drain: %+v %v", change, err)
	}
	if !slices.Equal(draining.Drained(), []string{"m2"}) {
		t.Fatal(draining.Drained())
	}
	// A draining machine can leave; one that does not drain cannot.
	if change, err = draining.Reload(file(m1)); err != nil || !slices.Equal(change.Removed, []string{"m2"}) {
		t.Fatalf("removal: %+v %v", change, err)
	}
	if _, err = running.Reload(file(m1)); err == nil {
		t.Fatal("a machine that does not drain left the configuration")
	}
	// Other changes of a machine still need a restart.
	if _, err = running.Reload(file(m1, strings.Replace(fmt.Sprintf(m2, ""), "10.0.0.3", "10.0.0.4", 1))); err == nil {
		t.Fatal("a reload changed a machine's address")
	}
	if _, err = running.Reload(file(m1, fmt.Sprintf(m2, `,"head":true`))); err == nil {
		t.Fatal("a reload changed a machine's head mark")
	}
	// A new certificate of a machine is a rotation: apply --full restarts the controller.
	if _, err = running.Reload(file(m1, strings.Replace(fmt.Sprintf(m2, ""), h2, h1, 1))); err == nil {
		t.Fatal("a reload changed a machine's certificate")
	}
}

func TestAFleetChangeWithARefusedRemovalChangesNothing(t *testing.T) {
	m1, m2 := machine("m1", envA), machine("m2", envA)
	h := start(t, config(), m1, m2)
	added := machine("m3", envA)
	// m2 does not drain, so the change is refused as a whole.
	if err := h.c.ApplyFleet(FleetChange{Added: []Machine{added}, Draining: []string{"m1"}, Removed: []string{"m2"}}); err == nil {
		t.Fatal("removed a machine that does not drain")
	}
	if names := h.c.machineNames(); !slices.Equal(names, []string{"m1", "m2"}) || h.c.isDraining("m1") {
		t.Fatalf("a refused change applied a part: %v draining m1 %v", names, h.c.isDraining("m1"))
	}
	if err := h.c.SetDrain([]string{"m2"}); err != nil {
		t.Fatal(err)
	}
	if err := h.c.ApplyFleet(FleetChange{Added: []Machine{added}, Removed: []string{"m2"}}); err != nil {
		t.Fatal(err)
	}
	if names := h.c.machineNames(); !slices.Equal(names, []string{"m1", "m3"}) {
		t.Fatalf("machines: %v", names)
	}
}

func TestADrainingMachineKeepsASourceUntilAnotherHeadCanPrepareIt(t *testing.T) {
	m1, m2 := machine("m1", envA), machine("m2", envA)
	// m1 prepares but has no free attempt place; m2 prepares nothing yet.
	m1.status.Attempts, m1.status.MaxRunningAttempts = 2, 2
	m2.status.MaxPreparations = 0
	h := start(t, config(), m1, m2)
	h.submit(h.request("r"))
	h.step()
	h.step()
	if r := h.get("r"); r.Source == nil || r.Source.Machine != "m1" || r.Current() != nil {
		t.Fatalf("the source is not waiting on m1: %+v", r)
	}
	if err := h.c.SetDrain([]string{"m1"}); err != nil {
		t.Fatal(err)
	}
	// No other machine can prepare: the source stays.
	h.step()
	if r := h.get("r"); r.Source == nil || r.Source.Machine != "m1" || len(r.Preparations) != 1 {
		t.Fatalf("the source moved without another head: %+v", r)
	}
	// Another head can prepare: the source moves, and the drained preparation costs no try.
	m2.set(func(f *fake) { f.status.MaxPreparations = 2 })
	h.step()
	h.step()
	r := h.get("r")
	if len(r.Preparations) != 2 || !r.Preparations[0].Drained || r.Preparations[1].Machine != "m2" {
		t.Fatalf("preparations: %+v", r.Preparations)
	}
}

func TestAPlacedHeadAttemptRecordsItsHeadSlots(t *testing.T) {
	head := machine("m1", envA)
	slots := 8
	head.status.HeadWorkerSlots, head.status.MaxSlots, head.status.MaxWorkers = &slots, 16, 2
	h := start(t, config(), head)
	h.submit(h.request("a"))
	h.step()
	a := h.get("a").Current()
	if a == nil || a.HeadWorkerSlots == nil || *a.HeadWorkerSlots != 8 {
		t.Fatalf("a: %+v", a)
	}
}

func TestTheOverviewAnswersWithUnreadableRecordsAndReportsReloads(t *testing.T) {
	h := start(t, config(), machine("m1", envA))
	h.submit(h.request("a"))
	h.step()
	h.c.RecordReload(nil)
	h.c.RecordReload(fmt.Errorf("reload changes existing machine"))
	// A damaged active record: the work is unknown, never empty.
	if err := os.WriteFile(filepath.Join(h.store.requestDir("a"), "record.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	v, err := h.c.Overview()
	if err != nil {
		t.Fatal(err)
	}
	if m := v.Machines[0]; m.Empty || !m.WorkUnknown {
		t.Fatalf("machine view: %+v", m)
	}
	if v.Reload.Generation != 2 || v.Reload.Error == "" {
		t.Fatalf("reload: %+v", v.Reload)
	}
}
