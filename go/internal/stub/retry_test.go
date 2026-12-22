package stub_test

import (
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/grpc"

	"github.com/mathlib-initiative/cuenca/go/internal/coord"
	"github.com/mathlib-initiative/cuenca/go/internal/stub"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

// TestRetryExhaustionFailsJob registers a worker whose address points at a
// closed port. Every distributed try must fail at the first worker RPC;
// after maxTries the job must fail with the infrastructure exit code,
// record the executor fault and produce nothing.
func TestRetryExhaustionFailsJob(t *testing.T) {
	c := coord.New(nil)
	coordLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	c.Register(gs)
	go gs.Serve(coordLis)
	defer gs.Stop()

	deadLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadAddr := deadLis.Addr().String()
	deadLis.Close()
	if _, err := c.RegisterWorker(context.Background(), &pb.RegisterReq{
		GrpcAddress: deadAddr, BlobAddress: "http://" + deadAddr, Slots: 1,
	}); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	t.Setenv("LAKE_DIST_HEAD_WORKSPACE", dir)
	t.Setenv("LAKE_DIST_HEAD_LAKE_DIR", dir)
	out := filepath.Join(dir, "out.txt")
	manifestPath := filepath.Join(t.TempDir(), "m.json")
	stub.WriteTestManifest(t, dir, manifestPath, map[string]any{
		"job_id":  "retry-exhausted",
		"cmd":     "/bin/sh",
		"args":    []string{"-c", "echo nope > " + out},
		"env":     map[string]string{},
		"cwd":     "/tmp",
		"inputs":  []string{},
		"outputs": []string{out},
	})

	faults := filepath.Join(t.TempDir(), "faults.log")
	cfg := stub.Config{CoordinatorAddr: coordLis.Addr().String(), FaultLog: faults}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	exit, _ := stub.Run(context.Background(), cfg, nil, quiet, manifestPath, io.Discard, io.Discard)
	if exit != 71 {
		t.Fatalf("infrastructure exit = %d, want 71", exit)
	}
	// The job did not end with a result of the compiler, and the record says so.
	if record, err := os.ReadFile(faults); err != nil || string(record) != "71 "+manifestPath+"\n" {
		t.Fatalf("executor fault record: %q %v", record, err)
	}
	if _, err := os.Stat(out); err == nil {
		t.Fatal("output produced although every try failed")
	}
}
