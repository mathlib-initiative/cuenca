package controller

import (
	"fmt"
	"sync"
	"testing"
)

func TestNewBuilderParticipatesInSubsequentBuild(t *testing.T) {
	head := machine("head", envA)
	head.status.MaxRunningAttempts = 8
	h := start(t, config(), head)
	first := h.wide("first")
	if len(first.Workers) != 0 {
		t.Fatal(first)
	}
	worker := machine("joined", envA)
	worker.status.MaxRunningAttempts = 0
	if err := h.c.AddMachines([]Machine{worker}); err != nil {
		t.Fatal(err)
	}
	second := h.wide("second")
	if fmt.Sprint(second.Workers) != "[joined]" {
		t.Fatal(second)
	}
	if got := h.get("first").Current(); got.Name != first.Name || len(got.Workers) != 0 {
		t.Fatal(got)
	}
}

func TestAdmissionIsAtomicAndConcurrentWithStatus(t *testing.T) {
	h := start(t, config(), machine("head", envA))
	if err := h.c.AddMachines([]Machine{machine("new", envA), machine("head", envA)}); err == nil {
		t.Fatal("accepted duplicate")
	}
	if h.c.machine("new") != nil {
		t.Fatal("partial admission")
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 100 {
			_, _ = h.c.Overview()
			h.c.poll(t.Context())
		}
	})
	for i := range 20 {
		if err := h.c.AddMachines([]Machine{machine(fmt.Sprintf("worker-%d", i), envA)}); err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()
}
