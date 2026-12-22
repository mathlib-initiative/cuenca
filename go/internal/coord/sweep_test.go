package coord

// Liveness tests: the upsert semantics of RegisterWorker, eviction after
// missed heartbeats, and the reclaim of expired assignments. They call the
// Server methods directly (no gRPC) and run Sweep at chosen instants, so no
// test sleeps.

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

func register(t *testing.T, s *Server, grpcAddr string, slots int32) int32 {
	t.Helper()
	r, err := s.RegisterWorker(context.Background(), &pb.RegisterReq{
		GrpcAddress: grpcAddr,
		BlobAddress: "http://" + grpcAddr,
		Slots:       slots,
	})
	if err != nil {
		t.Fatalf("RegisterWorker(%s): %v", grpcAddr, err)
	}
	return r.WorkerId
}

func TestRegisterWorker_UpsertByAddress(t *testing.T) {
	s := New(nil)
	id1 := register(t, s, "w1:1", 2)
	id2 := register(t, s, "w1:1", 4) // same address: heartbeat + capacity bump
	if id1 != id2 {
		t.Fatalf("re-register got new id %d, want %d", id2, id1)
	}
	other := register(t, s, "w2:1", 2)
	if other == id1 {
		t.Fatalf("distinct address got same id %d", other)
	}
	st, err := s.Status(context.Background(), &pb.StatusReq{})
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Workers) != 2 {
		t.Fatalf("want 2 workers, got %d", len(st.Workers))
	}
	for _, w := range st.Workers {
		if w.Id == id1 && w.Capacity != 4 {
			t.Fatalf("capacity not updated on upsert: %d", w.Capacity)
		}
	}
}

func TestSweep_EvictsSilentWorker(t *testing.T) {
	s := NewWithOptions(nil, Options{EvictAfter: 30 * time.Second})
	id := register(t, s, "w1:1", 1)
	if _, err := s.Announce(context.Background(), &pb.AnnounceReq{
		WorkerId: id, Paths: []string{"/lake/a.olean"},
	}); err != nil {
		t.Fatal(err)
	}

	// Within the window: nothing happens.
	s.Sweep(time.Now().Add(10 * time.Second))
	st, _ := s.Status(context.Background(), &pb.StatusReq{})
	if len(st.Workers) != 1 {
		t.Fatalf("premature eviction: %d workers", len(st.Workers))
	}

	// Past the window: worker and its artifact-map entries go away.
	s.Sweep(time.Now().Add(31 * time.Second))
	st, _ = s.Status(context.Background(), &pb.StatusReq{})
	if len(st.Workers) != 0 {
		t.Fatalf("worker not evicted: %d workers", len(st.Workers))
	}
	loc, _ := s.Locate(context.Background(), &pb.LocateReq{Paths: []string{"/lake/a.olean"}})
	if len(loc.PeersByPath) != 0 {
		t.Fatalf("artifact map not cleaned: %v", loc.PeersByPath)
	}

	// The address is free to register again, and gets a new ID.
	id2 := register(t, s, "w1:1", 1)
	if id2 == id {
		t.Fatalf("evicted worker re-registered with stale id %d", id)
	}
}

func TestSweep_ReclaimsExpiredAssignment(t *testing.T) {
	// EvictAfter is disabled: the sweep two minutes later must reclaim the
	// assignment without evicting the worker, which sends no heartbeats.
	s := NewWithOptions(nil, Options{AssignTTL: time.Minute, EvictAfter: -1})
	register(t, s, "w1:1", 1)

	if _, err := s.Assign(context.Background(), &pb.AssignReq{}); err != nil {
		t.Fatal(err)
	}
	// A stub that never sends Release (killed) now holds the single slot. A
	// second Assign must block.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := s.Assign(ctx, &pb.AssignReq{}); err == nil {
		t.Fatal("Assign succeeded while the only slot was held")
	}

	// The sweep reclaims the leaked slot.
	s.Sweep(time.Now().Add(2 * time.Minute))
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	if _, err := s.Assign(ctx2, &pb.AssignReq{}); err != nil {
		t.Fatalf("Assign after reclaim: %v", err)
	}
}

func TestSweep_DisabledWindows(t *testing.T) {
	s := NewWithOptions(nil, Options{EvictAfter: -1, AssignTTL: -1})
	register(t, s, "w1:1", 1)
	if _, err := s.Assign(context.Background(), &pb.AssignReq{}); err != nil {
		t.Fatal(err)
	}
	s.Sweep(time.Now().Add(1000 * time.Hour))
	st, _ := s.Status(context.Background(), &pb.StatusReq{})
	if len(st.Workers) != 1 || st.Workers[0].InUse != 1 {
		t.Fatalf("disabled sweep still mutated state: %+v", st.Workers)
	}
}

func TestAssignExcludesFailedWorker(t *testing.T) {
	s := New(nil)
	failed, err := s.RegisterWorker(t.Context(), &pb.RegisterReq{GrpcAddress: "dead:1", BlobAddress: "http://dead:2", Slots: 1})
	if err != nil {
		t.Fatal(err)
	}
	healthy, err := s.RegisterWorker(t.Context(), &pb.RegisterReq{GrpcAddress: "live:1", BlobAddress: "http://live:2", Slots: 1})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Assign(t.Context(), &pb.AssignReq{ExcludedGrpcAddresses: []string{"dead:1"}})
	if err != nil || got.WorkerId != healthy.WorkerId {
		t.Fatalf("assigned failed worker %d: %v, %v", failed.WorkerId, got, err)
	}
	// When every worker failed the job once, the job tries them again.
	if _, err := s.Release(t.Context(), &pb.ReleaseReq{WorkerId: got.WorkerId, AssignmentId: got.AssignmentId}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Assign(t.Context(), &pb.AssignReq{ExcludedGrpcAddresses: []string{"dead:1", "live:1"}}); err != nil {
		t.Fatalf("all excluded: %v", err)
	}
}

func TestAssignCancellationDoesNotReserveFreeSlot(t *testing.T) {
	s := New(nil)
	_, err := s.RegisterWorker(t.Context(), &pb.RegisterReq{GrpcAddress: "w:1", BlobAddress: "http://w:2", Slots: 1})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = s.Assign(ctx, &pb.AssignReq{})
	if status.Code(err) != codes.Canceled {
		t.Fatalf("cancelled assignment: %v", err)
	}
	snapshot, _ := s.Status(t.Context(), &pb.StatusReq{})
	if snapshot.Workers[0].InUse != 0 {
		t.Fatal("cancelled assignment retained a slot")
	}
}

func TestSweepWakesRetryWhenLastEligibleWorkerIsEvicted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewWithOptions(nil, Options{EvictAfter: time.Minute, AssignTTL: -1})
		register(t, s, "busy:1", 1)
		if _, err := s.Assign(t.Context(), &pb.AssignReq{}); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := s.Assign(t.Context(), &pb.AssignReq{ExcludedGrpcAddresses: []string{"failed:1"}})
			done <- err
		}()
		synctest.Wait()
		s.Sweep(time.Now().Add(2 * time.Minute))
		synctest.Wait()
		select {
		case err := <-done:
			if status.Code(err) != codes.Unavailable {
				t.Fatalf("evicted last eligible worker: %v", err)
			}
		default:
			t.Fatal("retry still waits after its last eligible worker is evicted")
		}
	})
}
