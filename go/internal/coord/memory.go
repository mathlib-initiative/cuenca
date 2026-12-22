package coord

// Memory-aware placement. The head keeps a bounded history of the measured
// peak memory of each job (module and action, by manifest job ID) per
// project, toolchain, platform and cache key. Assign reserves a job's
// estimate on a worker that has room for it; Release and expiry return it.
// The history only orders and spaces jobs. It is never an authority for the
// cache or for Lake: with a missing, stale or unreadable history, the
// coordinator places jobs by slots alone.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"golang.org/x/sys/unix"

	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

const (
	memoryHistoryVersion = 1
	// Bounds of the history: jobs per scope, samples per job, events of one
	// build per job, and the size of the file that is read.
	maxHistoryJobs    = 50_000
	maxHistoryPeaks   = 4
	maxBuildEvents    = 8
	maxHistoryBytes   = 32 << 20
	maxHistoryJobID   = 1024
	maxPlausibleBytes = int64(1) << 50
)

// MemoryScope names the builds whose jobs share a history. Every field is
// required for a persistent history.
type MemoryScope struct {
	Project   string `json:"project"`
	Toolchain string `json:"toolchain"`
	Platform  string `json:"platform"`
	CacheKey  string `json:"cache_key"`
}

func (s MemoryScope) complete() bool {
	return s.Project != "" && s.Toolchain != "" && s.Platform != "" && s.CacheKey != ""
}

// fileName is the scope's history file name: a digest, so that no field
// can name another path.
func (s MemoryScope) fileName() string {
	b, _ := json.Marshal(s)
	sum := sha256.Sum256(b)
	return "memory-history-" + hex.EncodeToString(sum[:16]) + ".json"
}

// jobMemory is what the history knows of one job.
type jobMemory struct {
	// Peaks are own-cgroup memory.peak values of tries that ended without
	// an OOM kill, most recently merged first.
	Peaks []int64 `json:"peaks,omitempty"`
	// Floor is a lower bound from a try that the OOM killer ended while it
	// ran alone on its host, and FailedLimit the memory limit of that try.
	// A kill beside other jobs is no bound: a victim need not be the job
	// that used the memory. A later sample without a kill clears both.
	Floor       int64 `json:"floor,omitempty"`
	FailedLimit int64 `json:"failed_limit,omitempty"`
	// Seen is the last observation in Unix nanoseconds. Older files use
	// seconds, which sort before new observations.
	Seen        int64 `json:"seen"`
	LastSuccess int64 `json:"last_success_ns,omitempty"`
}

func (m jobMemory) estimate() int64 {
	e := m.Floor
	for _, p := range m.Peaks {
		e = max(e, p)
	}
	return e
}

// memoryEvent is one try of a job that the history counts.
type memoryEvent struct {
	observed    int64
	peak        int64 // a sample without an OOM kill
	floor       int64 // an isolated OOM kill
	failedLimit int64
}

func (m *jobMemory) apply(e memoryEvent) {
	// Save order can differ from observation order. Keep peak samples
	// from both builds, but only a later success clears an OOM bound.
	if e.peak > 0 {
		m.Peaks = append([]int64{e.peak}, m.Peaks...)
		if len(m.Peaks) > maxHistoryPeaks {
			m.Peaks = m.Peaks[:maxHistoryPeaks]
		}
		m.LastSuccess = max(m.LastSuccess, e.observed)
		if e.observed >= m.Seen {
			m.Floor, m.FailedLimit = 0, 0
		}
	} else if e.observed >= m.LastSuccess {
		m.Floor = max(m.Floor, e.floor)
		m.FailedLimit = max(m.FailedLimit, e.failedLimit)
	}
	m.Seen = max(m.Seen, e.observed)
}

// tryEvent reads one try of a job report. Only a try in its own cgroup
// measured the job itself: the launcher and every child.
func tryEvent(t *pb.ExecutionTry) (memoryEvent, bool) {
	if t == nil || !t.GetOwnCgroup() || t.GetExecutorFailed() {
		return memoryEvent{}, false
	}
	peak, limit := t.GetMemoryPeakBytes(), t.GetMemoryLimitBytes()
	if peak < 0 || peak > maxPlausibleBytes || limit < 0 || limit > maxPlausibleBytes {
		return memoryEvent{}, false
	}
	killed := t.GetOomKilled() || t.GetOomKills() > 0
	switch {
	case killed && t.GetExclusive() && (t.GetExitCode() != 0 || t.GetSignal() != 0):
		// Alone on the host, the job itself exhausted its memory.
		floor := peak
		if floor == 0 {
			floor = limit
		}
		if floor == 0 {
			return memoryEvent{}, false
		}
		return memoryEvent{floor: floor, failedLimit: limit}, true
	case killed, t.GetSignal() != 0:
		// A shared kill or another signal cut the try short.
		return memoryEvent{}, false
	case peak > 0 && t.GetExitCode() == 0:
		return memoryEvent{peak: peak}, true
	}
	return memoryEvent{}, false
}

// MemoryHistory is the memory history of one coordinator. Methods other
// than Save run under the coordinator's lock.
type MemoryHistory struct {
	// path is the history file; empty keeps the history in memory only.
	path  string
	scope MemoryScope
	jobs  map[string]*jobMemory
	// Keep updates to persisted jobs until the merge, even after eviction.
	persisted map[string]bool
	// events are this build's observations, replayed onto the file's
	// current contents by Save.
	events map[string][]memoryEvent
}

// NewMemoryHistory returns an empty history that is never saved. A build
// still learns from its own reports.
func NewMemoryHistory() *MemoryHistory {
	return &MemoryHistory{jobs: map[string]*jobMemory{}, events: map[string][]memoryEvent{}}
}

// LoadMemoryHistory reads the history of scope from dir. An incomplete
// scope or an empty dir gives a history in memory only. A file that cannot
// be read gives an empty history with the error; Save then replaces it.
func LoadMemoryHistory(dir string, scope MemoryScope) (*MemoryHistory, error) {
	h := NewMemoryHistory()
	if dir == "" || !scope.complete() {
		return h, nil
	}
	if !filepath.IsAbs(dir) {
		return h, fmt.Errorf("memory history directory must be absolute")
	}
	h.path, h.scope = filepath.Join(dir, scope.fileName()), scope
	jobs, err := readHistory(h.path, scope)
	if jobs != nil {
		h.jobs = jobs
		h.persisted = make(map[string]bool, len(jobs))
		for id := range jobs {
			h.persisted[id] = true
		}
	}
	return h, err
}

type historyFile struct {
	Version int                   `json:"version"`
	Scope   MemoryScope           `json:"scope"`
	Jobs    map[string]*jobMemory `json:"jobs"`
}

func readHistory(path string, scope MemoryScope) (map[string]*jobMemory, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxHistoryBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxHistoryBytes {
		return nil, fmt.Errorf("memory history %s is larger than %d bytes", path, maxHistoryBytes)
	}
	var file historyFile
	if err := json.Unmarshal(b, &file); err != nil {
		return nil, fmt.Errorf("memory history %s: %w", path, err)
	}
	if file.Version != memoryHistoryVersion || file.Scope != scope {
		return nil, fmt.Errorf("memory history %s has another version or scope", path)
	}
	jobs := make(map[string]*jobMemory, len(file.Jobs))
	for id, m := range file.Jobs {
		if m == nil || id == "" || len(id) > maxHistoryJobID {
			continue
		}
		if len(m.Peaks) > maxHistoryPeaks {
			m.Peaks = m.Peaks[:maxHistoryPeaks]
		}
		valid := m.Floor >= 0 && m.Floor <= maxPlausibleBytes && m.FailedLimit >= 0 && m.FailedLimit <= maxPlausibleBytes
		for _, p := range m.Peaks {
			valid = valid && p > 0 && p <= maxPlausibleBytes
		}
		if valid {
			jobs[id] = m
		}
	}
	bound(jobs, maxHistoryJobs)
	return jobs, nil
}

// Keep the largest jobs when a build exceeds the history limit. Among
// equal estimates prefer recent measurements.
func bound(jobs map[string]*jobMemory, limit int) {
	if len(jobs) <= limit {
		return
	}
	ids := make([]string, 0, len(jobs))
	for id := range jobs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if a, b := jobs[ids[i]].estimate(), jobs[ids[j]].estimate(); a != b {
			return a < b
		}
		if jobs[ids[i]].Seen != jobs[ids[j]].Seen {
			return jobs[ids[i]].Seen < jobs[ids[j]].Seen
		}
		return ids[i] < ids[j]
	})
	for _, id := range ids[:len(ids)-limit] {
		delete(jobs, id)
	}
}

// estimate returns the job's estimated peak memory and the memory limit
// under which it was killed alone. Zero: unknown.
func (h *MemoryHistory) estimate(jobID string) (int64, int64) {
	if h == nil || jobID == "" {
		return 0, 0
	}
	m := h.jobs[jobID]
	if m == nil {
		return 0, 0
	}
	return m.estimate(), m.FailedLimit
}

// observe counts the tries of one job report.
func (h *MemoryHistory) observe(jobID string, tries []*pb.ExecutionTry, now time.Time) {
	if h == nil || jobID == "" || len(jobID) > maxHistoryJobID {
		return
	}
	for _, t := range tries {
		e, ok := tryEvent(t)
		if !ok {
			continue
		}
		m := h.jobs[jobID]
		if m == nil {
			if len(h.jobs) >= maxHistoryJobs {
				// Make room in batches. A scan per new job stalls large builds.
				bound(h.jobs, maxHistoryJobs*9/10)
				for id := range h.events {
					if h.jobs[id] == nil && !h.persisted[id] {
						delete(h.events, id)
					}
				}
			}
			m = &jobMemory{}
			h.jobs[jobID] = m
		}
		e.observed = now.UnixNano()
		m.apply(e)
		// Every entry belongs to either the bounded active set or the
		// bounded persisted set. Replay the most recent events at save.
		events := h.events[jobID]
		if len(events) == maxBuildEvents {
			events = events[1:]
		}
		h.events[jobID] = append(events, e)
	}
}

// SaveMemoryHistory merges this build's observations into the history file
// under an exclusive file lock and replaces the file atomically. The caller
// saves only the history of a trusted build. A history in memory only, or
// one without observations, writes nothing.
func (s *Server) SaveMemoryHistory(ctx context.Context) error {
	s.mu.Lock()
	h := s.memory
	if h == nil || h.path == "" || len(h.events) == 0 {
		s.mu.Unlock()
		return nil
	}
	path, scope := h.path, h.scope
	events := make(map[string][]memoryEvent, len(h.events))
	for id, e := range h.events {
		events[id] = append([]memoryEvent(nil), e...)
	}
	s.mu.Unlock()
	return saveHistory(ctx, path, scope, events)
}

func saveHistory(ctx context.Context, path string, scope MemoryScope, events map[string][]memoryEvent) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	for {
		err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	// A file that another version wrote, or that is damaged, is replaced.
	jobs, _ := readHistory(path, scope)
	if jobs == nil {
		jobs = map[string]*jobMemory{}
	}
	ids := make([]string, 0, len(events))
	for id := range events {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		m := jobs[id]
		if m == nil {
			m = &jobMemory{}
			jobs[id] = m
		}
		for _, e := range events[id] {
			m.apply(e)
		}
	}
	bound(jobs, maxHistoryJobs)
	b, err := json.Marshal(historyFile{Version: memoryHistoryVersion, Scope: scope, Jobs: jobs})
	if err != nil {
		return err
	}
	if len(b) > maxHistoryBytes {
		return fmt.Errorf("memory history exceeds %d bytes", maxHistoryBytes)
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Placement.

// memoryClaim is a job that waits for memory on a worker. While it holds
// the claim, other jobs leave it a slot and its memory there, so that it
// cannot starve; it holds at most one claim.
type memoryClaim struct{ need int64 }

// need is the reservation of a job with estimate est on w: at most the
// worker's memory, so that a job larger than every worker still runs alone.
func (w *workerEntry) need(est int64) int64 {
	if est <= 0 {
		return 0
	}
	if w.memLimit > 0 {
		return min(est, w.memLimit)
	}
	return est
}

func (w *workerEntry) reserved() int64 {
	var n int64
	for _, a := range w.assigned {
		n += a.memory
	}
	return n
}

// fits reports whether w can take a job that needs need now, beside its
// reservations and another job's claim.
func (w *workerEntry) fits(need int64, own *memoryClaim) bool {
	if w.inUse() >= w.capacity {
		return false
	}
	other := w.claim != nil && w.claim != own
	if other && w.inUse()+1 >= w.capacity {
		return false
	}
	if w.memLimit <= 0 {
		return true
	}
	reserved := w.reserved()
	// An unmeasured job still occupies a slot. A whole-worker claim
	// must drain those slots too, in either order.
	if reserved >= w.memLimit || need >= w.memLimit && w.inUse() > 0 {
		return false
	}
	if other {
		if w.claim.need >= w.memLimit || reserved+need >= w.memLimit {
			return false
		}
		return reserved+need+w.claim.need <= w.memLimit
	}
	return reserved+need <= w.memLimit
}

// largest keeps the workers with the largest known memory.
func largest(workers []*workerEntry) []*workerEntry {
	var top int64
	for _, w := range workers {
		top = max(top, w.memLimit)
	}
	if top == 0 {
		return workers
	}
	out := make([]*workerEntry, 0, len(workers))
	for _, w := range workers {
		if w.memLimit == top {
			out = append(out, w)
		}
	}
	return out
}

// memoryTargets narrows the eligible workers to those that should run a
// job with estimate est, killed alone under failedLimit: workers with more
// memory than that limit when the build has any, then workers whose memory
// holds the estimate, or else the largest. Unknown memory holds any job.
func memoryTargets(eligible []*workerEntry, est, failedLimit int64) []*workerEntry {
	targets := eligible
	if failedLimit > 0 {
		var larger []*workerEntry
		for _, w := range targets {
			if w.memLimit > failedLimit {
				larger = append(larger, w)
			}
		}
		if len(larger) > 0 {
			targets = larger
		}
	}
	if est > 0 {
		var holds []*workerEntry
		for _, w := range targets {
			if w.memLimit <= 0 || w.memLimit >= est {
				holds = append(holds, w)
			}
		}
		if len(holds) > 0 {
			targets = holds
		} else {
			targets = largest(targets)
		}
	}
	return targets
}

// claimTarget is the worker on which a waiting job claims memory: the
// largest known worker among the targets that holds no other claim, with
// the fewest reservations.
func claimTarget(targets []*workerEntry, own *memoryClaim) *workerEntry {
	var best *workerEntry
	for _, w := range targets {
		if w.memLimit <= 0 || (w.claim != nil && w.claim != own) {
			continue
		}
		if best == nil || w.memLimit > best.memLimit || (w.memLimit == best.memLimit && (w.reserved() < best.reserved() || w.reserved() == best.reserved() && w.id < best.id)) {
			best = w
		}
	}
	return best
}
