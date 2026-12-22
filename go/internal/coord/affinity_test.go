package coord

import (
	"testing"
	"time"
)

func mkArtifact(t *testing.T, ownership map[string][]int32) map[string]map[int32]struct{} {
	t.Helper()
	out := make(map[string]map[int32]struct{}, len(ownership))
	for path, owners := range ownership {
		set := make(map[int32]struct{}, len(owners))
		for _, id := range owners {
			set[id] = struct{}{}
		}
		out[path] = set
	}
	return out
}

func mkFree(t *testing.T, specs ...struct{ id, cap, inUse int32 }) []*workerEntry {
	t.Helper()
	out := make([]*workerEntry, len(specs))
	for i, s := range specs {
		assigned := make([]assignment, s.inUse)
		now := time.Now()
		for j := range assigned {
			assigned[j] = assignment{at: now}
		}
		out[i] = &workerEntry{id: s.id, capacity: s.cap, assigned: assigned}
	}
	return out
}

func TestOverlapAwareChooser_PicksHighestOverlap(t *testing.T) {
	free := mkFree(t,
		struct{ id, cap, inUse int32 }{1, 4, 1},
		struct{ id, cap, inUse int32 }{2, 4, 1},
		struct{ id, cap, inUse int32 }{3, 4, 1},
	)
	// Worker 2 has 3 of the 4 inputs; worker 1 has 1; worker 3 has 0.
	art := mkArtifact(t, map[string][]int32{
		"a": {1, 2},
		"b": {2},
		"c": {2, 3},
		"d": {3},
	})
	got := OverlapAwareChooser(free, []string{"a", "b", "c"}, art)
	if got == nil || got.id != 2 {
		t.Fatalf("want worker 2 (3 hits), got %v", got)
	}
}

func TestOverlapAwareChooser_TieBreakByLowerLoad(t *testing.T) {
	free := mkFree(t,
		struct{ id, cap, inUse int32 }{1, 4, 3}, // 75%
		struct{ id, cap, inUse int32 }{2, 4, 1}, // 25%
	)
	// Both workers have all the inputs.
	art := mkArtifact(t, map[string][]int32{
		"a": {1, 2},
		"b": {1, 2},
	})
	got := OverlapAwareChooser(free, []string{"a", "b"}, art)
	if got == nil || got.id != 2 {
		t.Fatalf("want worker 2 (same hits, lower load), got %v", got)
	}
}

func TestOverlapAwareChooser_EmptyInputsDegradesToLeastLoad(t *testing.T) {
	free := mkFree(t,
		struct{ id, cap, inUse int32 }{1, 4, 3},
		struct{ id, cap, inUse int32 }{2, 4, 1},
	)
	got := OverlapAwareChooser(free, nil, nil)
	if got == nil || got.id != 2 {
		t.Fatalf("want worker 2 from least-load fallback, got %v", got)
	}
}

func TestOverlapAwareChooser_IgnoresBusyWorkersOutsideFree(t *testing.T) {
	// A busy worker (not in `free`) holds every input but must not win: the
	// caller excluded it from the free pool.
	free := mkFree(t,
		struct{ id, cap, inUse int32 }{1, 4, 0},
		struct{ id, cap, inUse int32 }{2, 4, 0},
	)
	art := mkArtifact(t, map[string][]int32{
		"a": {99}, // busy worker, not in free
		"b": {99},
		"c": {1}, // worker 1 has c
	})
	got := OverlapAwareChooser(free, []string{"a", "b", "c"}, art)
	if got == nil || got.id != 1 {
		t.Fatalf("want worker 1 (only free worker with any hit), got %v", got)
	}
}

func TestPreferredWorkerTakesJobsWhileFree(t *testing.T) {
	s := NewWithOptions(nil, Options{Prefer: "10.0.0.1:7000"})
	local := &workerEntry{id: 1, grpcAddr: "10.0.0.1:7000", capacity: 2}
	remote := &workerEntry{id: 2, grpcAddr: "10.0.0.2:7000", capacity: 8}
	// The remote worker holds every input; the preferred worker still wins.
	artifact := map[string]map[int32]struct{}{"a": {2: {}}, "b": {2: {}}}
	if got := s.chooser([]*workerEntry{remote, local}, []string{"a", "b"}, artifact); got != local {
		t.Fatalf("picked worker %d", got.id)
	}
	// Without a free slot on the preferred worker the chooser decides.
	if got := s.chooser([]*workerEntry{remote}, []string{"a", "b"}, artifact); got != remote {
		t.Fatalf("picked worker %d", got.id)
	}
}
