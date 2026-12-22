package controller

import (
	"fmt"
	"testing"
)

func TestWorkerCachePlacementDoesNotRequireMatchingSeeds(t *testing.T) {
	cfg := nativeConfig()
	p := cfg.Projects["tauceti"]
	p.WorkerCache = true
	cfg.Projects["tauceti"] = p
	cfg.Projects["tauceti"] = p
	head := machine("m1", envA)
	cold := machine("m2", envA)
	different := machine("m3", envA)
	cold.status.MaxRunningAttempts, different.status.MaxRunningAttempts = 0, 0
	h := start(t, cfg, head, cold, different)
	r := h.request("cached")
	h.workers(2)
	h.submit(r)
	h.step()
	a := h.get("cached").Current()
	if a == nil || !a.WorkerCache || fmt.Sprint(a.Workers) != "[m2 m3]" {
		t.Fatalf("cache-only placement: %+v", a)
	}
	if !head.specs["cached-a1"].WorkerCache {
		t.Fatal("policy lost at machine boundary")
	}
	h.open(cfg)
	h.step()
	a = h.get("cached").Current()
	if !a.WorkerCache || fmt.Sprint(a.Workers) != "[m2 m3]" {
		t.Fatalf("restart changed placement: %+v", a)
	}
}
