package controller

import "testing"

func TestCriticalPathIsFrozenForAllBuilds(t *testing.T) {
	head := machine("m1", envA)
	head.status.MaxRunningAttempts, head.status.MaxPreparations = 4, 4
	h := start(t, config(), head)
	for name, targets := range map[string][]string{
		"full":   nil,
		"flags":  nil,
		"target": {"TauCeti"},
	} {
		r := h.request(name)
		r.Targets, r.WarningsAsErrors = targets, name == "flags"
		h.submit(r)
	}
	h.step()
	for name, want := range map[string]bool{"full": true, "flags": true, "target": true} {
		a := h.get(name).Current()
		if a == nil || a.CriticalPath != want || head.specs[a.Name].CriticalPath != want {
			t.Fatalf("%s: critical path %v, want %v (%+v)", name, a != nil && a.CriticalPath, want, a)
		}
	}
}
