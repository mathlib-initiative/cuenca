package coord

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mathlib-initiative/cuenca/go/internal/peer"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

func registerParticipant(t *testing.T, s *Server, grpcAddr, instance, participant string) int32 {
	t.Helper()
	r, err := s.RegisterWorker(context.Background(), &pb.RegisterReq{
		GrpcAddress: grpcAddr, BlobAddress: "http://" + grpcAddr, Slots: 2,
		AttemptId: "s1", InstanceId: instance, ParticipantId: participant,
	})
	if err != nil {
		t.Fatalf("RegisterWorker(%s): %v", grpcAddr, err)
	}
	return r.WorkerId
}

func TestParticipantTotalsSumReportsByParticipant(t *testing.T) {
	s := New(nil)
	head := registerParticipant(t, s, "h:1", "a", "head")
	first := registerParticipant(t, s, "w:1", "b", "worker-1")
	// A restarted worker process gets a new ID but keeps its participant.
	restarted := registerParticipant(t, s, "w:1", "c", "worker-1")
	if restarted == first {
		t.Fatalf("a new worker process kept ID %d", first)
	}
	anonymous := register(t, s, "x:1", 1)
	st, _ := s.Status(context.Background(), &pb.StatusReq{})
	participants := map[int32]string{}
	for _, w := range st.Workers {
		participants[w.Id] = w.ParticipantId
	}
	if participants[head] != "head" || participants[restarted] != "worker-1" {
		t.Fatalf("status participants = %v", participants)
	}
	for _, r := range []*pb.JobReport{
		{WorkerId: head, BytesDownloaded: 1, TRunS: 1},
		{WorkerId: first, BytesUploaded: 10, BytesPeerFetched: 5, BytesDownloaded: 7, TRunS: 2},
		{WorkerId: restarted, BytesUploaded: 20, TRunS: 3},
		{WorkerId: anonymous, BytesUploaded: 100},
		{WorkerId: 999},
	} {
		if _, err := s.Report(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
	got := s.ParticipantTotals()
	if w := got["worker-1"]; w.GetJobs() != 2 || w.GetBytesUploaded() != 30 || w.GetBytesPeerFetched() != 5 || w.GetBytesDownloaded() != 7 || w.GetTRunS() != 5 {
		t.Fatalf("worker-1 = %v", w)
	}
	if h := got["head"]; h.GetJobs() != 1 || h.GetBytesDownloaded() != 1 {
		t.Fatalf("head = %v", h)
	}
	if u := got[""]; u.GetJobs() != 2 || u.GetBytesUploaded() != 100 {
		t.Fatalf("unattributed = %v", u)
	}
	// The copy does not alias the coordinator's sums.
	got["head"].Jobs = 99
	if s.ParticipantTotals()["head"].GetJobs() != 1 {
		t.Fatal("ParticipantTotals returned shared state")
	}
}

func TestRegisterWorkerRejectsInvalidParticipant(t *testing.T) {
	s := New(nil)
	_, err := s.RegisterWorker(context.Background(), &pb.RegisterReq{
		GrpcAddress: "w:1", BlobAddress: "http://w:1", AttemptId: "s1", InstanceId: "a", ParticipantId: "../x",
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("err = %v, want InvalidArgument", err)
	}
}

func TestLocateFiltersBothDirectionsBeforePeerLimit(t *testing.T) {
	s := New(nil)
	add := func(name string, since, through int64) int32 {
		s.SetRoster(name, peer.Roster{Since: since, Through: through})
		id := registerParticipant(t, s, name+":1", "a", name)
		_, err := s.Announce(t.Context(), &pb.AnnounceReq{AttemptId: "s1", WorkerId: id, Paths: []string{name, "common"}})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	owner := add("worker-1", 2, 2)
	managed := add("worker-2", 3, 0)
	old := add("worker-3", 1, 0)
	newer := add("worker-4", 4, 4)
	check := func(id int32, path string, want int32) {
		t.Helper()
		resp, err := s.Locate(t.Context(), &pb.LocateReq{AttemptId: "s1", ExcludeWorkerId: id, Paths: []string{path}, MaxPeers: 1})
		if err != nil {
			t.Fatal(err)
		}
		got := resp.PeersByPath[path].GetPeers()
		if want == 0 && len(got) != 0 || want != 0 && (len(got) != 1 || got[0].WorkerId != want) {
			t.Fatalf("worker %d path %s: got %v, want peer %d", id, path, got, want)
		}
	}
	check(owner, "worker-2", 0)
	check(managed, "worker-1", 0)
	check(newer, "worker-1", 0)
	check(owner, "common", old)
	check(old, "worker-1", owner)
	check(newer, "worker-2", managed)
	check(managed, "worker-4", newer)
	check(999, "common", 0)
	unknown := add("worker-5", 1, -1)
	check(old, "worker-5", 0)
	check(unknown, "common", 0)
}
