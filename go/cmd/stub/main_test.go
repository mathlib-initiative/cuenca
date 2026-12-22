package main

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/mathlib-initiative/cuenca/go/internal/coord"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type diagnosticWorker struct {
	pb.UnimplementedWorkerServiceServer
	calls atomic.Int32
	exit  int32
}

func (w *diagnosticWorker) Run(context.Context, *pb.RunReq) (*pb.RunResp, error) {
	w.calls.Add(1)
	return &pb.RunResp{ExitCode: w.exit, Stdout: []byte("compiler stdout"), Stderr: []byte("compiler stderr")}, nil
}

func TestClosedLakePipeRecordsExecutorFault(t *testing.T) {
	for _, stream := range []string{"stdout", "stderr"} {
		t.Run(stream, func(t *testing.T) {
			lis, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			server := grpc.NewServer()
			c := coord.New(nil)
			c.Register(server)
			w := &diagnosticWorker{}
			pb.RegisterWorkerServiceServer(server, w)
			go server.Serve(lis)
			defer server.Stop()
			address := lis.Addr().String()
			if _, err := c.RegisterWorker(t.Context(), &pb.RegisterReq{GrpcAddress: address, BlobAddress: "http://" + address, Slots: 1}); err != nil {
				t.Fatal(err)
			}
			dir, _ := filepath.EvalSymlinks(t.TempDir())
			manifest := filepath.Join(dir, "job.json")
			faults := filepath.Join(dir, "faults")
			// A manifest of the pinned schema names a closure node without imports.
			node := filepath.Join(dir, ".lake", "dist", "closures", "test", "closed-pipe.json")
			if err := os.MkdirAll(filepath.Dir(node), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(node, []byte(`{"schema":1,"imports":[]}`), 0600); err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(map[string]any{"schema_version": 2, "job_id": "closed-pipe", "cmd": "/bin/sh", "args": []string{}, "env": map[string]string{}, "inputs": []string{}, "closure": node, "fill_setup": false, "outputs": []string{}})
			if err := os.WriteFile(manifest, raw, 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], manifest)
			cmd.Env = []string{"STUB_TEST_RUN_MAIN=1", "LAKE_DIST_COORDINATOR=" + address, "LAKE_DIST_HEAD_WORKER=" + address, "LAKE_DIST_HEAD_WORKSPACE=" + dir, "LAKE_DIST_HEAD_LAKE_DIR=" + dir, "LAKE_DIST_FAULT_LOG=" + faults}
			read, write, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			read.Close()
			defer write.Close()
			if stream == "stdout" {
				cmd.Stdout = write
			} else {
				cmd.Stderr = write
			}
			err = cmd.Run()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 71 || w.calls.Load() != 1 {
				t.Fatalf("closed %s: %v, calls=%d", stream, err, w.calls.Load())
			}
			if data, err := os.ReadFile(faults); err != nil || string(data) != "71 "+manifest+"\n" {
				t.Fatalf("missing fault: %q %v", data, err)
			}
		})
	}
}

// flakyCoordinator fails the first Assign calls as a closed connection does.
type flakyCoordinator struct {
	*coord.Server
	failures atomic.Int32
}

func (c *flakyCoordinator) Assign(ctx context.Context, req *pb.AssignReq) (*pb.AssignResp, error) {
	if c.failures.Add(-1) >= 0 {
		return nil, status.Error(codes.Unavailable, "closing transport due to: graceful_stop")
	}
	return c.Server.Assign(ctx, req)
}

// Lake keeps the stub's stderr as the compiler's output. The stub's own
// records reach stderr only when the job ends with an executor fault.
func TestStderrHoldsRecordsUntilExecutorFault(t *testing.T) {
	for _, c := range []struct {
		failures int32
		exit     int
		stderr   string
	}{
		{1, 0, "compiler stderr"},
		{1, 71, "compiler stderr"}, // A compiler can return the executor's exit code.
		{3, 71, `level=ERROR msg=assign component=stub error="rpc error: code = Unavailable`},
	} {
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		server := grpc.NewServer()
		coordinator := &flakyCoordinator{Server: coord.New(nil)}
		coordinator.failures.Store(c.failures)
		pb.RegisterCoordinatorServiceServer(server, coordinator)
		pb.RegisterWorkerServiceServer(server, &diagnosticWorker{exit: int32(c.exit)})
		go server.Serve(lis)
		address := lis.Addr().String()
		if _, err := coordinator.RegisterWorker(t.Context(), &pb.RegisterReq{GrpcAddress: address, BlobAddress: "http://" + address, Slots: 1}); err != nil {
			t.Fatal(err)
		}
		dir, _ := filepath.EvalSymlinks(t.TempDir())
		manifest := filepath.Join(dir, "job.json")
		node := filepath.Join(dir, ".lake", "dist", "closures", "test", "held.json")
		if err := os.MkdirAll(filepath.Dir(node), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(node, []byte(`{"schema":1,"imports":[]}`), 0600); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(map[string]any{"schema_version": 2, "job_id": "held", "cmd": "/bin/sh", "args": []string{}, "env": map[string]string{}, "inputs": []string{}, "closure": node, "fill_setup": false, "outputs": []string{}})
		if err := os.WriteFile(manifest, raw, 0600); err != nil {
			t.Fatal(err)
		}
		logFile := filepath.Join(dir, "stub.log")
		exit, stderr := runStub(t, []string{"LAKE_DIST_COORDINATOR=" + address, "LAKE_DIST_HEAD_WORKER=" + address, "LAKE_DIST_HEAD_WORKSPACE=" + dir, "LAKE_DIST_HEAD_LAKE_DIR=" + dir, "LAKE_DIST_LOG_FILE=" + logFile}, manifest)
		server.Stop()
		if exit != c.exit {
			t.Fatalf("%d failures: exit status %d, want %d; stderr: %s", c.failures, exit, c.exit, stderr)
		}
		if c.failures < 3 && stderr != c.stderr || c.failures == 3 && strings.Count(stderr, c.stderr) != 3 {
			t.Fatalf("%d failures: stderr %q", c.failures, stderr)
		}
		// The log file keeps every record.
		if log, err := os.ReadFile(logFile); err != nil || strings.Count(string(log), "msg=assign ") != int(c.failures) {
			t.Fatalf("%d failures: log file %q %v", c.failures, log, err)
		}
	}
}

// TestMain runs main when the test starts this test binary as the stub.
func TestMain(m *testing.M) {
	if os.Getenv("STUB_TEST_RUN_MAIN") == "1" {
		main()
		return
	}
	os.Exit(m.Run())
}

// runStub starts the stub with only the given environment and returns its
// exit status and standard error.
func runStub(t *testing.T, env []string, args ...string) (int, string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append([]string{"STUB_TEST_RUN_MAIN=1", "PATH=" + os.Getenv("PATH")}, env...)
	cmd.Dir = t.TempDir()
	var stderr strings.Builder
	cmd.Stderr = &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return cmd.ProcessState.ExitCode(), stderr.String()
}

func TestSetupFailureRecordsAFault(t *testing.T) {
	dir := t.TempDir()
	manifest := filepath.Join(dir, "missing-manifest.json")
	unopenable := "LAKE_DIST_LOG_FILE=" + filepath.Join(dir, "no-such-directory", "stub.log")
	for _, c := range []struct {
		name string
		env  []string
		args []string
	}{
		// The log file cannot be opened and the coordinator is not set.
		{"logger and coordinator", []string{unopenable}, []string{manifest}},
		// The configuration from the environment is invalid.
		{"invalid configuration", []string{"LAKE_DIST_COORDINATOR=127.0.0.1:1", "LAKE_DIST_ATTEMPT=not a name"}, []string{manifest}},
		// The log file cannot be opened; the stub goes on, and Run records
		// the fault of the missing manifest.
		{"logger only", []string{unopenable, "LAKE_DIST_COORDINATOR=127.0.0.1:1", "LAKE_DIST_ATTEMPT=s", "LAKE_DIST_HEAD_WORKSPACE=" + dir}, []string{manifest}},
		{"arguments", nil, []string{manifest, "extra"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			faults := filepath.Join(t.TempDir(), "faults.log")
			code, stderr := runStub(t, append(c.env, "LAKE_DIST_FAULT_LOG="+faults), c.args...)
			if code != 71 {
				t.Fatalf("exit status %d, want 71; stderr: %s", code, stderr)
			}
			b, err := os.ReadFile(faults)
			if want := "71 " + strings.Join(c.args, " ") + "\n"; err != nil || string(b) != want {
				t.Fatalf("fault log %q (%v), want %q; stderr: %s", b, err, want, stderr)
			}
		})
	}
	// A fault log that cannot be written leaves the message on stderr.
	code, stderr := runStub(t, []string{"LAKE_DIST_FAULT_LOG=" + filepath.Join(dir, "no-such-directory", "faults.log")}, manifest)
	if code != 71 || !strings.Contains(stderr, "record the executor fault") {
		t.Fatalf("exit status %d; stderr: %s", code, stderr)
	}
}
