package worker_test

import (
	"context"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/mathlib-initiative/cuenca/go/internal/coord"
	"github.com/mathlib-initiative/cuenca/go/internal/worker"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

// TestHeartbeatReregistersAfterEviction runs the full liveness loop: a worker
// registers by its heartbeat, survives a sweep inside the window, is evicted
// after it is silent past the window, and registers again on its next
// heartbeat with a new ID, without a restart.
func TestHeartbeatReregistersAfterEviction(t *testing.T) {
	c := coord.NewWithOptions(nil, coord.Options{EvictAfter: 30 * time.Second})
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	c.Register(gs)
	go gs.Serve(lis)
	defer gs.Stop()

	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	w, err := worker.New(worker.Config{
		GRPCAddr:  "127.0.0.1:0",
		BlobAddr:  "127.0.0.1:0",
		Workspace: t.TempDir(), LakeDir: t.TempDir(),
		CoordinatorAddr:   lis.Addr().String(),
		ExternalGRPCAddr:  "w1:18100",
		ExternalBlobURL:   "http://w1:18101",
		Slots:             2,
		HeartbeatInterval: 50 * time.Millisecond,
	}, quiet)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	go w.Serve(ctx)

	waitFor := func(msg string, cond func(*pb.StatusResp) bool) *pb.StatusResp {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			st, err := c.Status(context.Background(), &pb.StatusReq{})
			if err == nil && cond(st) {
				return st
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timeout waiting for %s", msg)
		return nil
	}

	st := waitFor("initial registration", func(st *pb.StatusResp) bool {
		return len(st.Workers) == 1
	})
	firstID := st.Workers[0].Id

	// A sweep inside the window must keep the heartbeating worker.
	c.Sweep(time.Now().Add(10 * time.Second))
	st, err = c.Status(context.Background(), &pb.StatusReq{})
	if err != nil || len(st.Workers) != 1 || st.Workers[0].Id != firstID {
		t.Fatalf("in-window sweep disturbed the worker: %v %+v", err, st.GetWorkers())
	}

	// Sweep 31 s in the future to simulate silence: the worker is evicted,
	// and its next real heartbeat registers it under a new ID.
	c.Sweep(time.Now().Add(31 * time.Second))
	waitFor("re-registration with a fresh id", func(st *pb.StatusResp) bool {
		return len(st.Workers) == 1 && st.Workers[0].Id != firstID
	})
}
