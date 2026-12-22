package coord

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestBuildsSeparateSchedulingAndArtifactLocations(t *testing.T) {
	s := New(nil)
	ids := map[string]int32{}
	path := "/head/.lake/build/Same.olean"
	for _, id := range []string{"edit-a", "edit-b", ""} {
		r, err := s.RegisterWorker(t.Context(), &pb.RegisterReq{GrpcAddress: "worker:" + id, BlobAddress: "http://worker/" + id, AttemptId: id, InstanceId: "process"})
		if err != nil {
			t.Fatal(err)
		}
		ids[id] = r.WorkerId
		if r.AttemptId != id {
			t.Fatal("registration lost build")
		}
		if _, err := s.Announce(t.Context(), &pb.AnnounceReq{WorkerId: r.WorkerId, Paths: []string{path}, AttemptId: id}); err != nil {
			t.Fatal(err)
		}
	}
	for attemptID, wid := range ids {
		a, err := s.Assign(t.Context(), &pb.AssignReq{AttemptId: attemptID, InputPaths: []string{path}})
		if err != nil || a.WorkerId != wid || a.AttemptId != attemptID {
			t.Fatalf("wrong assignment: %v, %v", a, err)
		}
		loc, err := s.Locate(t.Context(), &pb.LocateReq{AttemptId: attemptID, Paths: []string{path}})
		if err != nil {
			t.Fatal(err)
		}
		peers := loc.PeersByPath[path].Peers
		if len(peers) != 1 || peers[0].WorkerId != wid {
			t.Fatalf("cross-build peers: %v", peers)
		}
		if _, err := s.Release(t.Context(), &pb.ReleaseReq{WorkerId: wid, AssignmentId: a.AssignmentId, AttemptId: "wrong"}); status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("cross-build release: %v", err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if _, err := s.Assign(ctx, &pb.AssignReq{AttemptId: "unknown"}); status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("unknown build dispatched: %v", err)
	}
	if _, err := s.Announce(t.Context(), &pb.AnnounceReq{WorkerId: ids["edit-a"], AttemptId: "edit-b", Paths: []string{path}}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("cross-build announcement: %v", err)
	}
}

func TestArtifactVisibilityComesFromProperties(t *testing.T) {
	s := New(nil)
	w, err := s.RegisterWorker(t.Context(), &pb.RegisterReq{GrpcAddress: "worker:1", BlobAddress: "http://worker", AttemptId: "build", InstanceId: "process"})
	if err != nil {
		t.Fatal(err)
	}
	// The registry must not infer a policy from a build-system filename.
	path := "/head/opaque.setup.json"
	for _, local := range []bool{false, true} {
		r := &pb.AnnounceReq{WorkerId: w.WorkerId, AttemptId: "build", Paths: []string{path}}
		if local {
			r.WorkerLocalPaths = []string{path}
		}
		if _, err := s.Announce(t.Context(), r); err != nil {
			t.Fatal(err)
		}
		locations, err := s.Locate(t.Context(), &pb.LocateReq{AttemptId: "build", Paths: []string{path}})
		if err != nil {
			t.Fatal(err)
		}
		_, found := locations.PeersByPath[path]
		if found == local {
			t.Fatalf("worker-local=%v, discoverable=%v", local, found)
		}
	}
}

func TestBuildStartupWaitAndBusyPool(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewWithOptions(nil, Options{EmptyPoolWait: time.Second})
		register(t, s, "other-build:1", 1)
		done := make(chan *pb.AssignResp, 1)
		go func() {
			a, err := s.Assign(t.Context(), &pb.AssignReq{AttemptId: "new"})
			if err != nil {
				t.Error(err)
			}
			done <- a
		}()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("other builds caused premature failure")
		default:
		}
		_, err := s.RegisterWorker(t.Context(), &pb.RegisterReq{AttemptId: "new", InstanceId: "process", GrpcAddress: "new:1", BlobAddress: "http://new"})
		if err != nil {
			t.Fatal(err)
		}
		a := <-done
		if a == nil || a.AttemptId != "new" {
			t.Fatal("incorrect assignment")
		}
		go func() {
			a, err := s.Assign(t.Context(), &pb.AssignReq{AttemptId: "new"})
			if err != nil {
				t.Error(err)
			}
			done <- a
		}()
		time.Sleep(2 * time.Second)
		select {
		case <-done:
			t.Fatal("busy build timed out")
		default:
		}
		_, err = s.Release(t.Context(), &pb.ReleaseReq{WorkerId: a.WorkerId, AssignmentId: a.AssignmentId, AttemptId: "new"})
		if err != nil {
			t.Fatal(err)
		}
		if b := <-done; b == nil || b.AttemptId != "new" {
			t.Fatal("busy waiter failed")
		}
		if _, err := s.Assign(t.Context(), &pb.AssignReq{AttemptId: "absent"}); status.Code(err) != codes.Unavailable {
			t.Fatalf("empty build did not expire: %v", err)
		}
	})
}

func TestNewWorkerProcessCannotInheritReservationsOrLocations(t *testing.T) {
	s := New(nil)
	req := &pb.RegisterReq{GrpcAddress: "worker:1", BlobAddress: "http://worker", AttemptId: "live-edit", InstanceId: "first"}
	first, err := s.RegisterWorker(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.Assign(t.Context(), &pb.AssignReq{AttemptId: req.AttemptId})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Announce(t.Context(), &pb.AnnounceReq{WorkerId: first.WorkerId, AttemptId: req.AttemptId, Paths: []string{"/artifact"}})
	if err != nil {
		t.Fatal(err)
	}
	heartbeat, err := s.RegisterWorker(t.Context(), req)
	if err != nil || heartbeat.WorkerId != first.WorkerId {
		t.Fatal("heartbeat replaced worker")
	}
	req.InstanceId = "restarted"
	second, err := s.RegisterWorker(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if first.WorkerId == second.WorkerId {
		t.Fatal("reused worker identity after process restart")
	}
	loc, err := s.Locate(t.Context(), &pb.LocateReq{Paths: []string{"/artifact"}, AttemptId: req.AttemptId})
	if err != nil || len(loc.PeersByPath) != 0 {
		t.Fatal("retained stale artifact location")
	}
	current, err := s.Assign(t.Context(), &pb.AssignReq{AttemptId: req.AttemptId})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Release(t.Context(), &pb.ReleaseReq{WorkerId: first.WorkerId, AssignmentId: a.AssignmentId, AttemptId: req.AttemptId})
	if err != nil {
		t.Fatal(err)
	}
	if s.workers[current.WorkerId].inUse() != 1 {
		t.Fatal("old release affected new process")
	}
}
