package buildrun

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

func TestProgressSplitsHeadAndKeepsEvictedCompletions(t *testing.T) {
	p := newProgressSampler("10.0.0.1:7000")
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	status := func(workers ...*pb.WorkerStatus) *pb.StatusResp { return &pb.StatusResp{Workers: workers} }
	head := func(done int32) *pb.WorkerStatus {
		return &pb.WorkerStatus{Id: 1, GrpcAddr: "10.0.0.1:7000", Capacity: 8, InUse: 2, JobsDone: done}
	}
	got := p.sample(status(head(5),
		&pb.WorkerStatus{Id: 2, GrpcAddr: "10.0.0.2:7000", Capacity: 16, InUse: 16, JobsDone: 10},
		&pb.WorkerStatus{Id: 3, GrpcAddr: "10.0.0.3:7000", Capacity: 16, InUse: 4, JobsDone: 20}), now)
	if got.Head != (attempt.ProgressGroup{Workers: 1, Capacity: 8, Assigned: 2, JobsDone: 5}) ||
		got.Workers != (attempt.ProgressGroup{Workers: 2, Capacity: 32, Assigned: 20, JobsDone: 30}) || !got.ObservedAt.Equal(now) {
		t.Fatalf("%+v", got)
	}
	// Worker 2 is evicted and comes back under a new ID with a fresh count.
	got = p.sample(status(head(6),
		&pb.WorkerStatus{Id: 3, GrpcAddr: "10.0.0.3:7000", Capacity: 16, InUse: 1, JobsDone: 21},
		&pb.WorkerStatus{Id: 4, GrpcAddr: "10.0.0.2:7000", Capacity: 16, JobsDone: 1}), now)
	if got.Workers != (attempt.ProgressGroup{Workers: 2, Capacity: 32, Assigned: 1, JobsDone: 32}) || got.Head.JobsDone != 6 {
		t.Fatalf("%+v", got)
	}
	// Everything is evicted: the totals stay.
	got = p.sample(status(), now)
	if got.Head != (attempt.ProgressGroup{JobsDone: 6}) || got.Workers != (attempt.ProgressGroup{JobsDone: 32}) || len(p.done) != 0 {
		t.Fatalf("%+v", got)
	}
}

func TestProgressWithoutHeadWorkerCountsOnlyWorkers(t *testing.T) {
	p := newProgressSampler("")
	got := p.sample(&pb.StatusResp{Workers: []*pb.WorkerStatus{{Id: 1, GrpcAddr: "", Capacity: 4, JobsDone: 3}}}, time.Now())
	if got.Head != (attempt.ProgressGroup{}) || got.Workers.Workers != 1 || got.Workers.JobsDone != 3 {
		t.Fatalf("%+v", got)
	}
}

func TestProgressWriteFailureIsDropped(t *testing.T) {
	dir := t.TempDir()
	// A directory where the snapshot goes makes the rename fail.
	if err := os.Mkdir(filepath.Join(dir, attempt.ProgressFile), 0700); err != nil {
		t.Fatal(err)
	}
	result := filepath.Join(dir, "result.json")
	if err := os.WriteFile(result, []byte(`{"state":"building"}`), 0600); err != nil {
		t.Fatal(err)
	}
	p := newProgressSampler("")
	p.write(dir, &pb.StatusResp{})
	p.write(filepath.Join(dir, "missing"), &pb.StatusResp{})
	var nilSampler *progressSampler
	nilSampler.write(dir, &pb.StatusResp{})
	p.write(dir, nil)
	if b, err := os.ReadFile(result); err != nil || string(b) != `{"state":"building"}` {
		t.Fatalf("result changed: %q %v", b, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("temporary files left: %v %v", entries, err)
	}
}
