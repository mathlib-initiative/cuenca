package attemptrun

import (
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
)

// The build finds a late worker host that joined the cluster after its
// start: each read takes the peers file again.
func TestAdmissionReadsThePeersFileAgain(t *testing.T) {
	layout, store, cfg := machine(t, "true", func(s *attempt.Spec) {
		s.Workers, s.WorkerSlots, s.MaxLateWorkers, s.MaxLateSlots = []string{"remote"}, 6, 4, 96
	})
	record, err := store.Load("r-a1")
	if err != nil {
		t.Fatal(err)
	}
	peers := filepath.Join(t.TempDir(), "peers.json")
	file(t, peers, peersJSON(t, map[string]string{"remote": "https://10.0.0.2:8090"}))
	loaded, err := LoadPeers(peers)
	if err != nil {
		t.Fatal(err)
	}
	cfg.HeadWorkerSlots, cfg.Workers = 0, 0
	build, err := Configure(cfg, layout, store, record, loaded, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	build.Admission = Admission(store, record.Spec, peers)
	if build.MaxLateWorkers != 4 || build.MaxLateSlots != 96 {
		t.Fatalf("ceilings: %d %d", build.MaxLateWorkers, build.MaxLateSlots)
	}
	// The scheduler and Lake's job pool cover the permitted capacity.
	if got := buildrun.CriticalPathSlots(build); got != 6+96 {
		t.Fatal(got)
	}
	if got := LakeThreads(build); got != max(6+96, runtime.NumCPU()) {
		t.Fatal(got)
	}
	if list, err := build.Admission(); err != nil || len(list) != 0 {
		t.Fatal(list, err)
	}
	if err := store.Admit("r-a1", []attempt.Admission{{Name: "new1", Slots: 24}}); err != nil {
		t.Fatal(err)
	}
	if _, err := build.Admission(); err == nil {
		t.Fatal("a host outside the peers file was admitted")
	}
	file(t, peers, peersJSON(t, map[string]string{"remote": "https://10.0.0.2:8090", "new1": "https://10.0.0.5:8090"}))
	list, err := build.Admission()
	if err != nil || len(list) != 1 || list[0].Endpoint.URL != "https://10.0.0.5:8090" || list[0].Endpoint.Certificate == "" || list[0].Slots != 24 {
		t.Fatal(list, err)
	}
}
