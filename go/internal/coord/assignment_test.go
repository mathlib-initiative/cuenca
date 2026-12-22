package coord

import (
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

func reserve(t *testing.T, s *Server) *pb.AssignResp {
	t.Helper()
	a, err := s.Assign(t.Context(), &pb.AssignReq{})
	if err != nil {
		t.Fatal(err)
	}
	if a.AssignmentId == "" {
		t.Fatal("assignment has no identity")
	}
	return a
}

func release(t *testing.T, s *Server, a *pb.AssignResp) {
	t.Helper()
	if _, err := s.Release(t.Context(), &pb.ReleaseReq{WorkerId: a.WorkerId, AssignmentId: a.AssignmentId}); err != nil {
		t.Fatal(err)
	}
}

func checkReservations(t *testing.T, s *Server, inUse, done int32) {
	t.Helper()
	st, err := s.Status(t.Context(), &pb.StatusReq{})
	if err != nil || len(st.Workers) != 1 {
		t.Fatalf("status: %v, %v", st, err)
	}
	w := st.Workers[0]
	if w.InUse != inUse || w.JobsDone != done {
		t.Fatalf("in_use=%d jobs_done=%d; want %d, %d", w.InUse, w.JobsDone, inUse, done)
	}
}

func TestReleaseOutOfOrderKeepsOriginalExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewWithOptions(nil, Options{AssignTTL: time.Minute, EvictAfter: -1})
		register(t, s, "worker:1", 2)
		first := reserve(t, s)
		time.Sleep(30 * time.Second)
		second := reserve(t, s)
		if first.AssignmentId == second.AssignmentId {
			t.Fatal("assignments share an identity")
		}
		release(t, s, second)
		release(t, s, second)
		checkReservations(t, s, 1, 1)
		time.Sleep(31 * time.Second)
		s.Sweep(time.Now())
		checkReservations(t, s, 0, 1)
	})
}

func TestLateReleaseDoesNotRetireNewReservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewWithOptions(nil, Options{AssignTTL: time.Minute, EvictAfter: -1})
		register(t, s, "worker:1", 1)
		expired := reserve(t, s)
		time.Sleep(2 * time.Minute)
		s.Sweep(time.Now())
		current := reserve(t, s)
		release(t, s, expired)
		release(t, s, expired)
		checkReservations(t, s, 1, 1)
		release(t, s, current)
		release(t, s, current)
		checkReservations(t, s, 0, 2)
	})
}

func TestReleaseAfterCoordinatorRestart(t *testing.T) {
	original := New(nil)
	register(t, original, "worker:1", 1)
	old := reserve(t, original)

	restarted := New(nil)
	register(t, restarted, "worker:1", 1)
	current := reserve(t, restarted)
	if old.WorkerId != current.WorkerId || old.AssignmentId == current.AssignmentId {
		t.Fatal("restart must reuse the worker ID without reusing the assignment ID")
	}
	release(t, restarted, old)
	checkReservations(t, restarted, 1, 0)
	release(t, restarted, current)
	checkReservations(t, restarted, 0, 1)

	release(t, New(nil), old) // A forgotten assignment is already released.
}

func TestUnknownReleaseDoesNotCount(t *testing.T) {
	s := New(nil)
	register(t, s, "worker:1", 1)
	current := reserve(t, s)
	release(t, s, &pb.AssignResp{WorkerId: current.WorkerId, AssignmentId: "unknown"})
	checkReservations(t, s, 1, 0)
	release(t, s, current)
	checkReservations(t, s, 0, 1)
}

func TestExpiredAssignmentsKeepAccountingUntilRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewWithOptions(nil, Options{AssignTTL: time.Minute, EvictAfter: -1})
		register(t, s, "worker:1", 1)
		old := reserve(t, s)
		time.Sleep(2 * time.Minute)
		s.Sweep(time.Now())
		checkReservations(t, s, 0, 0)
		release(t, s, old)
		release(t, s, old)
		checkReservations(t, s, 0, 1)
		if len(s.workers[old.WorkerId].unreleased) != 0 {
			t.Fatal("completion identity leaked")
		}
	})
}

func TestReleaseRequiresAssignmentID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewWithOptions(nil, Options{AssignTTL: time.Minute, EvictAfter: -1})
		register(t, s, "worker:1", 1)
		old := reserve(t, s)
		time.Sleep(2 * time.Minute)
		s.Sweep(time.Now())
		current := reserve(t, s)
		if _, err := s.Release(t.Context(), &pb.ReleaseReq{WorkerId: old.WorkerId}); err == nil {
			t.Fatal("release without an assignment ID accepted")
		}
		checkReservations(t, s, 1, 0)
		release(t, s, old)
		release(t, s, current)
		checkReservations(t, s, 0, 2)
	})
}

func TestRenewalPreservesLiveJobWithoutHidingOtherExpiredSlots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewWithOptions(nil, Options{AssignTTL: time.Minute, EvictAfter: -1})
		register(t, s, "worker:1", 2)
		live := reserve(t, s)
		abandoned := reserve(t, s)
		if live.LeaseTtlNs != int64(time.Minute) {
			t.Fatal("lease duration missing")
		}
		time.Sleep(40 * time.Second)
		if _, err := s.Renew(t.Context(), &pb.ReleaseReq{WorkerId: live.WorkerId, AssignmentId: live.AssignmentId}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(30 * time.Second)
		s.Sweep(time.Now())
		checkReservations(t, s, 1, 0)
		if _, err := s.Renew(t.Context(), &pb.ReleaseReq{WorkerId: abandoned.WorkerId, AssignmentId: abandoned.AssignmentId}); err == nil {
			t.Fatal("expired lease resurrected")
		}
		if _, err := s.Renew(t.Context(), &pb.ReleaseReq{WorkerId: live.WorkerId, AssignmentId: live.AssignmentId, AttemptId: "wrong"}); err == nil {
			t.Fatal("cross-build renewal accepted")
		}
		release(t, s, live)
		release(t, s, abandoned)
		checkReservations(t, s, 0, 2)
		if _, err := s.Renew(t.Context(), &pb.ReleaseReq{WorkerId: live.WorkerId, AssignmentId: live.AssignmentId}); err == nil {
			t.Fatal("released lease renewed")
		}
	})
}
