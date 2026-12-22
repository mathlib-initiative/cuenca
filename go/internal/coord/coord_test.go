package coord_test

import (
	"context"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/mathlib-initiative/cuenca/go/internal/coord"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

// startCoordinator brings up the gRPC server in-process and returns a
// connected client + a shutdown function.
func startCoordinator(t *testing.T) (pb.CoordinatorServiceClient, string, func()) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := coord.New(nil, grpc.WithTransportCredentials(insecure.NewCredentials()))
	grpcServer := grpc.NewServer()
	s.Register(grpcServer)

	go grpcServer.Serve(lis)
	addr := lis.Addr().String()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	cleanup := func() {
		conn.Close()
		grpcServer.GracefulStop()
	}
	return pb.NewCoordinatorServiceClient(conn), addr, cleanup
}

func TestRegisterAndStatus(t *testing.T) {
	cli, _, cleanup := startCoordinator(t)
	defer cleanup()
	ctx := context.Background()

	rr, err := cli.RegisterWorker(ctx, &pb.RegisterReq{
		GrpcAddress: "127.0.0.1:9001",
		BlobAddress: "http://127.0.0.1:9101",
	})
	if err != nil {
		t.Fatal(err)
	}
	if rr.WorkerId != 1 {
		t.Fatalf("worker_id: got %d want 1", rr.WorkerId)
	}
	st, err := cli.Status(ctx, &pb.StatusReq{})
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Workers) != 1 || st.Workers[0].GrpcAddr != "127.0.0.1:9001" {
		t.Fatalf("status: %+v", st)
	}
}

func TestAssignReleaseLeastLoaded(t *testing.T) {
	cli, _, cleanup := startCoordinator(t)
	defer cleanup()
	ctx := context.Background()
	for i := 1; i <= 3; i++ {
		if _, err := cli.RegisterWorker(ctx, &pb.RegisterReq{
			GrpcAddress: "127.0.0.1:900" + strconv.Itoa(i),
			BlobAddress: "http://127.0.0.1:910" + strconv.Itoa(i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[int32]*pb.AssignResp{}
	for range 3 {
		ar, err := cli.Assign(ctx, &pb.AssignReq{})
		if err != nil {
			t.Fatal(err)
		}
		seen[ar.WorkerId] = ar
	}
	if len(seen) != 3 || seen[1] == nil {
		t.Fatalf("expected 3 distinct assigns, got %v", seen)
	}
	if _, err := cli.Release(ctx, &pb.ReleaseReq{WorkerId: 1, AssignmentId: seen[1].AssignmentId}); err != nil {
		t.Fatal(err)
	}
	ar, err := cli.Assign(ctx, &pb.AssignReq{})
	if err != nil {
		t.Fatal(err)
	}
	if ar.WorkerId != 1 {
		t.Fatalf("expected worker 1 (the only free one), got %d", ar.WorkerId)
	}
}

func TestAssignBlocksUntilRelease(t *testing.T) {
	cli, _, cleanup := startCoordinator(t)
	defer cleanup()
	ctx := context.Background()
	if _, err := cli.RegisterWorker(ctx, &pb.RegisterReq{
		GrpcAddress: "127.0.0.1:9001", BlobAddress: "http://127.0.0.1:9101",
	}); err != nil {
		t.Fatal(err)
	}
	ar1, err := cli.Assign(ctx, &pb.AssignReq{})
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan int32, 1)
	go func() {
		ar, err := cli.Assign(ctx, &pb.AssignReq{})
		if err != nil {
			got <- -1
			return
		}
		got <- ar.WorkerId
	}()
	select {
	case g := <-got:
		t.Fatalf("Assign returned %d without a free worker", g)
	case <-time.After(150 * time.Millisecond):
	}
	if _, err := cli.Release(ctx, &pb.ReleaseReq{WorkerId: ar1.WorkerId, AssignmentId: ar1.AssignmentId}); err != nil {
		t.Fatal(err)
	}
	select {
	case g := <-got:
		if g != ar1.WorkerId {
			t.Errorf("expected worker %d, got %d", ar1.WorkerId, g)
		}
	case <-time.After(time.Second):
		t.Fatal("Assign never returned after release")
	}
}

// TestAssignContextCancellation checks that a cancelled context unblocks a
// waiting Assign even when no worker becomes free.
func TestAssignContextCancellation(t *testing.T) {
	cli, _, cleanup := startCoordinator(t)
	defer cleanup()
	// One worker, one slot, immediately taken.
	if _, err := cli.RegisterWorker(context.Background(), &pb.RegisterReq{
		GrpcAddress: "127.0.0.1:9001", BlobAddress: "http://127.0.0.1:9101",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.Assign(context.Background(), &pb.AssignReq{}); err != nil {
		t.Fatal(err)
	}
	// Second Assign should block, then unblock when its ctx is cancelled.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := cli.Assign(ctx, &pb.AssignReq{})
		done <- err
	}()
	// Give the call time to block.
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected Assign to return an error after ctx cancellation")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Assign did not return after ctx cancellation")
	}
}

func TestAnnounceLocateAndWorkerLocalFilter(t *testing.T) {
	cli, _, cleanup := startCoordinator(t)
	defer cleanup()
	ctx := context.Background()

	register := func(grpcAddr, blobAddr string) int32 {
		r, err := cli.RegisterWorker(ctx, &pb.RegisterReq{GrpcAddress: grpcAddr, BlobAddress: blobAddr})
		if err != nil {
			t.Fatal(err)
		}
		return r.WorkerId
	}
	w1 := register("127.0.0.1:9001", "http://127.0.0.1:9101")
	w2 := register("127.0.0.1:9002", "http://127.0.0.1:9102")

	if _, err := cli.Announce(ctx, &pb.AnnounceReq{
		WorkerId: w1, Paths: []string{
			"/workspace/.lake/build/lib/lean/X.olean",
			"/workspace/.lake/build/ir/private.config",
		},
		WorkerLocalPaths: []string{"/workspace/.lake/build/ir/private.config"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.Announce(ctx, &pb.AnnounceReq{
		WorkerId: w2, Paths: []string{"/workspace/.lake/build/lib/lean/X.olean"},
	}); err != nil {
		t.Fatal(err)
	}
	loc, err := cli.Locate(ctx, &pb.LocateReq{Paths: []string{
		"/workspace/.lake/build/lib/lean/X.olean",
		"/workspace/.lake/build/ir/private.config",
		"/never/announced",
	}})
	if err != nil {
		t.Fatal(err)
	}
	peerList := loc.PeersByPath["/workspace/.lake/build/lib/lean/X.olean"]
	if peerList == nil || len(peerList.Peers) != 2 {
		t.Fatalf("expected 2 peers, got %+v", peerList)
	}
	if _, ok := loc.PeersByPath["/workspace/.lake/build/ir/private.config"]; ok {
		t.Fatal("worker-local artifact should never be in locate response")
	}
	if _, ok := loc.PeersByPath["/never/announced"]; ok {
		t.Fatal("unannounced path should not be in locate response")
	}
}

func TestReportAggregation(t *testing.T) {
	cli, _, cleanup := startCoordinator(t)
	defer cleanup()
	ctx := context.Background()
	for i := range 3 {
		if _, err := cli.Report(ctx, &pb.JobReport{
			JobId:         "job_" + strconv.Itoa(i),
			WorkerId:      int32(i%2 + 1),
			BytesUploaded: int64(100 * (i + 1)),
			TRunS:         float64(i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	m, err := cli.Metrics(ctx, &pb.MetricsReq{})
	if err != nil {
		t.Fatal(err)
	}
	if m.Totals.Jobs != 3 {
		t.Errorf("jobs: got %d want 3", m.Totals.Jobs)
	}
	if m.Totals.BytesUploaded != 600 {
		t.Errorf("bytes: got %d want 600", m.Totals.BytesUploaded)
	}
}

func TestConcurrentAssign(t *testing.T) {
	cli, _, cleanup := startCoordinator(t)
	defer cleanup()
	ctx := context.Background()
	if _, err := cli.RegisterWorker(ctx, &pb.RegisterReq{
		GrpcAddress: "127.0.0.1:9001", BlobAddress: "http://127.0.0.1:9101",
	}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			ar, err := cli.Assign(ctx, &pb.AssignReq{})
			if err != nil {
				t.Errorf("assign: %v", err)
				return
			}
			time.Sleep(20 * time.Millisecond)
			if _, err := cli.Release(ctx, &pb.ReleaseReq{WorkerId: ar.WorkerId, AssignmentId: ar.AssignmentId}); err != nil {
				t.Errorf("release: %v", err)
			}
		})
	}
	wg.Wait()
}
