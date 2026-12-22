package coord

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

const gib = int64(1) << 30

func registerMemory(t *testing.T, s *Server, addr string, slots int32, limit int64) int32 {
	t.Helper()
	r, err := s.RegisterWorker(t.Context(), &pb.RegisterReq{GrpcAddress: addr, BlobAddress: "http://" + addr, Slots: slots, MemoryLimitBytes: limit})
	if err != nil {
		t.Fatal(err)
	}
	return r.WorkerId
}

func measured(peak int64) *pb.ExecutionTry {
	return &pb.ExecutionTry{OwnCgroup: true, MemoryPeakBytes: peak}
}

func report(t *testing.T, s *Server, job string, tries ...*pb.ExecutionTry) {
	t.Helper()
	if _, err := s.Report(t.Context(), &pb.JobReport{JobId: job, Tries: tries}); err != nil {
		t.Fatal(err)
	}
}

func assignJob(ctx context.Context, s *Server, job string) (*pb.AssignResp, error) {
	return s.Assign(ctx, &pb.AssignReq{JobId: job})
}

func TestReportsUpdateEstimates(t *testing.T) {
	s := New(nil)
	report(t, s, "A", measured(3*gib), &pb.ExecutionTry{MemoryPeakBytes: 50 * gib}) // no own cgroup: launcher only
	report(t, s, "A", &pb.ExecutionTry{OwnCgroup: true, MemoryPeakBytes: 40 * gib, ExecutorFailed: true}, &pb.ExecutionTry{OwnCgroup: true, MemoryPeakBytes: 30 * gib, ExitCode: 1})
	if est, _ := s.memory.estimate("A"); est != 3*gib {
		t.Fatalf("estimate %d, want the own-cgroup peak", est)
	}
	report(t, s, "B", &pb.ExecutionTry{OwnCgroup: true, Exclusive: true, OomKills: 1, MemoryPeakBytes: 8 * gib, MemoryLimitBytes: 10 * gib})
	// A kill beside other jobs is no lower bound for the victim.
	report(t, s, "B", &pb.ExecutionTry{OwnCgroup: true, OomKilled: true, OomKills: 1, MemoryPeakBytes: 9 * gib, MemoryLimitBytes: 10 * gib, Signal: 9, ExitCode: 137})
	if est, failed := s.memory.estimate("B"); est != 0 || failed != 0 {
		t.Fatalf("shared kill counted: %d %d", est, failed)
	}
	// A kill alone on the host bounds the job from below, until a try
	// without a kill measures it.
	report(t, s, "B", &pb.ExecutionTry{OwnCgroup: true, OomKilled: true, OomKills: 1, Exclusive: true, MemoryPeakBytes: 9 * gib, MemoryLimitBytes: 10 * gib, Signal: 9, ExitCode: 137})
	if est, failed := s.memory.estimate("B"); est != 9*gib || failed != 10*gib {
		t.Fatalf("isolated kill: %d %d", est, failed)
	}
	report(t, s, "B", measured(12*gib))
	if est, failed := s.memory.estimate("B"); est != 12*gib || failed != 0 {
		t.Fatalf("measured run after kill: %d %d", est, failed)
	}
	// Samples are bounded and the estimate is their maximum.
	for range maxHistoryPeaks + 2 {
		report(t, s, "C", measured(gib))
	}
	report(t, s, "C", measured(2*gib))
	if m := s.memory.jobs["C"]; len(m.Peaks) != maxHistoryPeaks || m.estimate() != 2*gib {
		t.Fatalf("peaks %v", m.Peaks)
	}
}

func TestAssignPlacesByMeasuredMemory(t *testing.T) {
	s := New(nil)
	small := registerMemory(t, s, "small:1", 4, 8*gib)
	large := registerMemory(t, s, "large:1", 4, 32*gib)
	report(t, s, "Big", measured(20*gib))
	for range 3 {
		a, err := assignJob(t.Context(), s, "Big")
		if err != nil {
			t.Fatal(err)
		}
		if a.WorkerId != large || a.MemoryEstimateBytes != 20*gib {
			t.Fatalf("big job on worker %d with estimate %d", a.WorkerId, a.MemoryEstimateBytes)
		}
		if _, err := s.Release(t.Context(), &pb.ReleaseReq{WorkerId: a.WorkerId, AssignmentId: a.AssignmentId}); err != nil {
			t.Fatal(err)
		}
	}
	// An unknown job keeps the usual choice, without a reservation.
	seen := map[int32]bool{}
	for range 8 {
		a, err := assignJob(t.Context(), s, "Unknown")
		if err != nil {
			t.Fatal(err)
		}
		if a.MemoryEstimateBytes != 0 {
			t.Fatal("unknown job got an estimate")
		}
		seen[a.WorkerId] = true
	}
	if !seen[small] || !seen[large] {
		t.Fatal("unknown jobs did not use every slot")
	}
	st, _ := s.Status(t.Context(), &pb.StatusReq{})
	for _, w := range st.Workers {
		if w.MemoryReservedBytes != 0 || w.MemoryLimitBytes == 0 {
			t.Fatalf("status %+v", w)
		}
	}
}

func TestAssignReservesUntilReleaseOrExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewWithOptions(nil, Options{AssignTTL: time.Minute, EvictAfter: -1})
		registerMemory(t, s, "w:1", 4, 10*gib)
		report(t, s, "M", measured(6*gib))
		first, err := assignJob(t.Context(), s, "M")
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan *pb.AssignResp, 1)
		go func() {
			a, err := assignJob(t.Context(), s, "M")
			if err != nil {
				t.Error(err)
			}
			done <- a
		}()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("second job admitted beyond the worker's memory")
		default:
		}
		st, _ := s.Status(t.Context(), &pb.StatusReq{})
		if st.Workers[0].MemoryReservedBytes != 6*gib {
			t.Fatalf("reserved %d", st.Workers[0].MemoryReservedBytes)
		}
		if _, err := s.Release(t.Context(), &pb.ReleaseReq{WorkerId: first.WorkerId, AssignmentId: first.AssignmentId}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		second := <-done
		// Expiry returns the reservation like a release.
		go func() {
			a, err := assignJob(t.Context(), s, "M")
			if err != nil {
				t.Error(err)
			}
			done <- a
		}()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("third job admitted beyond the worker's memory")
		default:
		}
		s.Sweep(time.Now().Add(2 * time.Minute))
		synctest.Wait()
		if third := <-done; third.AssignmentId == second.AssignmentId {
			t.Fatal("reused an assignment")
		}
	})
}

func TestOversizedJobRunsAloneWithoutDeadlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(nil)
		id := registerMemory(t, s, "w:1", 3, 4*gib)
		report(t, s, "Huge", measured(16*gib))
		// Small has no measurement.
		// Alone on an idle worker, a job larger than every worker runs.
		huge, err := assignJob(t.Context(), s, "Huge")
		if err != nil {
			t.Fatal(err)
		}
		if s.workers[id].fits(0, nil) {
			t.Fatal("unmeasured job bypassed reservation")
		}
		if _, err := s.Release(t.Context(), &pb.ReleaseReq{WorkerId: huge.WorkerId, AssignmentId: huge.AssignmentId}); err != nil {
			t.Fatal(err)
		}
		small, err := assignJob(t.Context(), s, "Small")
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { _, err := assignJob(t.Context(), s, "Huge"); done <- err }()
		synctest.Wait()
		if s.workers[id].fits(0, nil) {
			t.Fatal("unmeasured job bypassed waiter")
		}
		select {
		case <-done:
			t.Fatal("oversized job ran beside another reservation")
		default:
		}
		if _, err := s.Release(t.Context(), &pb.ReleaseReq{WorkerId: small.WorkerId, AssignmentId: small.AssignmentId}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("oversized job never ran")
		}
	})
}

func TestWaitingJobIsNotStarved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(nil)
		registerMemory(t, s, "w:1", 4, 10*gib)
		report(t, s, "Small", measured(3*gib))
		report(t, s, "Big", measured(8*gib))
		small, err := assignJob(t.Context(), s, "Small")
		if err != nil {
			t.Fatal(err)
		}
		big := make(chan *pb.AssignResp, 1)
		go func() {
			a, err := assignJob(t.Context(), s, "Big")
			if err != nil {
				t.Error(err)
			}
			big <- a
		}()
		synctest.Wait()
		// The waiting big job claims its room: a later small job that
		// would fit beside the first one waits behind it.
		later := make(chan *pb.AssignResp, 1)
		go func() {
			a, err := assignJob(t.Context(), s, "Small")
			if err != nil {
				t.Error(err)
			}
			later <- a
		}()
		synctest.Wait()
		select {
		case <-later:
			t.Fatal("a later small job overtook the waiting big job")
		default:
		}
		if _, err := s.Release(t.Context(), &pb.ReleaseReq{WorkerId: small.WorkerId, AssignmentId: small.AssignmentId}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		var b *pb.AssignResp
		select {
		case b = <-big:
		default:
			t.Fatal("big job still waits")
		}
		select {
		case <-later:
			t.Fatal("small job ran beyond the memory of the big one")
		default:
		}
		if _, err := s.Release(t.Context(), &pb.ReleaseReq{WorkerId: b.WorkerId, AssignmentId: b.AssignmentId}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		select {
		case <-later:
		default:
			t.Fatal("small job never ran")
		}
	})
}

func TestCancelledWaiterReleasesClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(nil)
		registerMemory(t, s, "w:1", 4, 10*gib)
		report(t, s, "Small", measured(3*gib))
		report(t, s, "Big", measured(8*gib))
		if _, err := assignJob(t.Context(), s, "Small"); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { _, err := assignJob(ctx, s, "Big"); done <- err }()
		synctest.Wait()
		cancel()
		synctest.Wait()
		if err := <-done; err == nil {
			t.Fatal("cancelled waiter was assigned")
		}
		if _, err := assignJob(t.Context(), s, "Small"); err != nil {
			t.Fatal("claim outlived its waiter", err)
		}
	})
}

func TestIsolatedFailurePrefersLargerWorker(t *testing.T) {
	// The preferred worker takes every job that fits; a job killed alone
	// under its memory goes to a larger worker instead.
	s := NewWithOptions(nil, Options{Prefer: "small:1"})
	registerMemory(t, s, "small:1", 4, 8*gib)
	large := registerMemory(t, s, "large:1", 4, 16*gib)
	report(t, s, "M", &pb.ExecutionTry{OwnCgroup: true, OomKilled: true, Exclusive: true, MemoryPeakBytes: 7 * gib, MemoryLimitBytes: 8 * gib, Signal: 9, ExitCode: 137})
	a, err := assignJob(t.Context(), s, "M")
	if err != nil {
		t.Fatal(err)
	}
	if a.WorkerId != large {
		t.Fatalf("killed job placed on worker %d", a.WorkerId)
	}
	if b, err := assignJob(t.Context(), s, "Other"); err != nil || b.GrpcAddress != "small:1" {
		t.Fatalf("usual preference lost: %v %v", b, err)
	}
}

func TestMemoryHistoryPersists(t *testing.T) {
	dir := t.TempDir()
	scope := MemoryScope{Project: "p", Toolchain: "t", Platform: "linux/amd64", CacheKey: "k"}
	save := func(job string, peak int64) {
		t.Helper()
		// A damaged history still gives a usable, empty one.
		h, _ := LoadMemoryHistory(dir, scope)
		s := NewWithOptions(nil, Options{MemoryHistory: h})
		report(t, s, job, measured(peak))
		if err := s.SaveMemoryHistory(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	save("A", 2*gib)
	save("B", 3*gib)
	h, err := LoadMemoryHistory(dir, scope)
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := h.estimate("A"); a != 2*gib {
		t.Fatalf("A %d", a)
	}
	if b, _ := h.estimate("B"); b != 3*gib {
		t.Fatalf("B %d", b)
	}
	// Another scope shares nothing.
	other := scope
	other.Toolchain = "u"
	if h, _ := LoadMemoryHistory(dir, other); len(h.jobs) != 0 {
		t.Fatal("history crossed scopes")
	}
	// An incomplete scope keeps the history in memory.
	h, _ = LoadMemoryHistory(dir, MemoryScope{Project: "p"})
	s := NewWithOptions(nil, Options{MemoryHistory: h})
	report(t, s, "C", measured(gib))
	if err := s.SaveMemoryHistory(t.Context()); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	files := 0
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".json" {
			files++
		}
	}
	if files != 1 {
		t.Fatalf("%d history files", files)
	}
	// A damaged file is reported, ignored and replaced.
	path := filepath.Join(dir, scope.fileName())
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadMemoryHistory(dir, scope); err == nil {
		t.Fatal("damaged history read")
	}
	save("D", gib)
	if h, err := LoadMemoryHistory(dir, scope); err != nil || len(h.jobs) != 1 {
		t.Fatalf("replaced history: %v", err)
	}
}

func TestHistoryIsBounded(t *testing.T) {
	jobs := map[string]*jobMemory{}
	for i := range maxHistoryJobs + 10 {
		jobs[string(rune('a'+i%26))+time.Duration(i).String()] = &jobMemory{Peaks: []int64{gib}, Seen: int64(i)}
	}
	jobs["late-heavy"] = &jobMemory{Floor: 16 * gib}
	bound(jobs, maxHistoryJobs)
	if jobs["late-heavy"] == nil {
		t.Fatal("lost the isolated OOM after the history filled")
	}
	if len(jobs) != maxHistoryJobs {
		t.Fatalf("%d jobs", len(jobs))
	}
	for _, m := range jobs {
		if m.Seen < 10 && m.Floor == 0 {
			t.Fatal("kept an old job")
		}
	}
}

func TestEvictionKeepsCorrectionToPersistedOOM(t *testing.T) {
	dir := t.TempDir()
	scope := MemoryScope{Project: "p", Toolchain: "t", Platform: "linux/amd64", CacheKey: "k"}
	h, err := LoadMemoryHistory(dir, scope)
	if err != nil {
		t.Fatal(err)
	}
	s := NewWithOptions(nil, Options{MemoryHistory: h})
	report(t, s, "A", &pb.ExecutionTry{OwnCgroup: true, OomKilled: true, Exclusive: true, ExitCode: 137, MemoryLimitBytes: 16 * gib})
	if err := s.SaveMemoryHistory(t.Context()); err != nil {
		t.Fatal(err)
	}
	h, err = LoadMemoryHistory(dir, scope)
	if err != nil {
		t.Fatal(err)
	}
	s = NewWithOptions(nil, Options{MemoryHistory: h})
	report(t, s, "A", measured(gib))
	for i := range maxHistoryJobs {
		h.jobs[time.Duration(i).String()] = &jobMemory{Peaks: []int64{2 * gib}}
	}
	report(t, s, "B", measured(3*gib))
	if h.jobs["A"] != nil {
		t.Fatal("test did not evict A")
	}
	if err := s.SaveMemoryHistory(t.Context()); err != nil {
		t.Fatal(err)
	}
	h, err = LoadMemoryHistory(dir, scope)
	if err != nil {
		t.Fatal(err)
	}
	if est, failed := h.estimate("A"); est != gib || failed != 0 {
		t.Fatalf("restored stale OOM: %d %d", est, failed)
	}
}

func TestUnmeasuredWaiterClaimsSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(nil)
		id := registerMemory(t, s, "w:1", 3, 8*gib)
		report(t, s, "Huge", measured(8*gib))
		huge, err := assignJob(t.Context(), s, "Huge")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan string, 3)
		start := func(job string) {
			go func() {
				if _, err := assignJob(ctx, s, job); err == nil {
					done <- job
				}
			}()
			synctest.Wait()
		}
		start("Unknown")
		if claim := s.workers[id].claim; claim == nil || claim.need != 0 {
			t.Fatal("missing unmeasured claim")
		}
		start("Huge")
		start("Huge")
		if _, err := s.Release(ctx, &pb.ReleaseReq{WorkerId: id, AssignmentId: huge.AssignmentId}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		select {
		case job := <-done:
			if job != "Unknown" {
				t.Fatalf("%s overtook unmeasured job", job)
			}
		default:
			t.Fatal("unmeasured job still waiting")
		}
	})
}

func TestMemoryHistoryReverseSaveOrder(t *testing.T) {
	dir := t.TempDir()
	scope := MemoryScope{Project: "p", Toolchain: "t", Platform: "linux/amd64", CacheKey: "k"}
	load := func() *MemoryHistory {
		t.Helper()
		h, err := LoadMemoryHistory(dir, scope)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	early, late := load(), load()
	at := time.Unix(100, 0)
	oom := func(limit int64) *pb.ExecutionTry {
		return &pb.ExecutionTry{OwnCgroup: true, OomKilled: true, Exclusive: true, ExitCode: 137, MemoryLimitBytes: limit}
	}
	cases := []struct {
		job              string
		first, second    *pb.ExecutionTry
		estimate, failed int64
	}{
		{"success then OOM", measured(gib), oom(8 * gib), 8 * gib, 8 * gib},
		{"OOM then success", oom(8 * gib), measured(gib), gib, 0},
		{"two peaks", measured(12 * gib), measured(3 * gib), 12 * gib, 0},
		{"two OOMs", oom(12 * gib), oom(3 * gib), 12 * gib, 12 * gib},
	}
	for _, tc := range cases {
		early.observe(tc.job, []*pb.ExecutionTry{tc.first}, at)
		late.observe(tc.job, []*pb.ExecutionTry{tc.second}, at.Add(time.Millisecond))
	}
	for _, h := range []*MemoryHistory{late, early} {
		s := NewWithOptions(nil, Options{MemoryHistory: h})
		if err := s.SaveMemoryHistory(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	merged := load()
	for _, tc := range cases {
		if est, failed := merged.estimate(tc.job); est != tc.estimate || failed != tc.failed {
			t.Errorf("%s: got (%d, %d), want (%d, %d)", tc.job, est, failed, tc.estimate, tc.failed)
		}
	}
}
