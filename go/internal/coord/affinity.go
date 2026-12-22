package coord

// The worker chooser of Server.Assign. The coordinator calls it only through
// the Chooser type. A Chooser reads the free workers and the artifact map
// under Server.mu, which Assign holds; it takes no lock of its own.

import "sync/atomic"

// Chooser picks a worker from `free`, which is never empty (Assign checks
// it), given the optional `inputs` hint and the artifact map `artifact[path]`
// -> set of worker IDs. A Chooser must not be nil.
type Chooser func(free []*workerEntry, inputs []string, artifact map[string]map[int32]struct{}) *workerEntry

// OverlapAwareChooser counts, for each free worker, how many of `inputs` the
// worker has announced (Announce), and picks the worker with the highest
// count. A tie goes to the worker with the lower in-use/capacity ratio, so
// that workers with the same closure share the load.
//
// If `inputs` is empty, every count is zero and the worker with the lowest
// ratio wins; with equal ratios, the first one in `free`.
func OverlapAwareChooser(free []*workerEntry, inputs []string, artifact map[string]map[int32]struct{}) *workerEntry {
	// Count the overlap per free worker ID. The map of free IDs keeps the
	// path loop O(paths × avg_owners_per_path), not O(paths × all_workers).
	freeIDs := make(map[int32]int, len(free))
	for _, w := range free {
		freeIDs[w.id] = 0
	}
	for _, p := range inputs {
		set, ok := artifact[p]
		if !ok {
			continue
		}
		for wid := range set {
			if _, isFree := freeIDs[wid]; isFree {
				freeIDs[wid]++
			}
		}
	}
	var best *workerEntry
	var bestHits int
	var bestLoad float64
	for _, w := range free {
		hits := freeIDs[w.id]
		load := float64(w.inUse()) / float64(w.capacity)
		if best == nil ||
			hits > bestHits ||
			(hits == bestHits && load < bestLoad) {
			best, bestHits, bestLoad = w, hits, load
		}
	}
	return best
}

// affinityMetrics tracks the cost and selectivity of the chooser. Assign
// updates the counters and Metrics reads them, both under s.mu.
//
// chooserName is set once at construction.
type affinityMetrics struct {
	chooserName string
	calls       int64
	hintedCalls int64
	totalNs     int64
	maxNs       atomic.Int64
}
