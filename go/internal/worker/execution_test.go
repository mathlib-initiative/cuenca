package worker

import (
	"context"
	"errors"
	"fmt"
	"github.com/mathlib-initiative/cuenca/go/internal/execution"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func executionWorker(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	s, err := New(Config{Workspace: dir, LakeDir: dir, Slots: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

type announcementRecorder struct {
	pb.CoordinatorServiceClient
	request *pb.AnnounceReq
}

func (c *announcementRecorder) Announce(_ context.Context, req *pb.AnnounceReq, _ ...grpc.CallOption) (*pb.AnnounceResp, error) {
	c.request = req
	return &pb.AnnounceResp{}, nil
}

func TestWorkerAnnouncesArtifactProperties(t *testing.T) {
	s := executionWorker(t)
	c := &announcementRecorder{}
	s.coordCli = c
	s.workerID.Store(1)
	paths := []string{"/head/M.olean", "/head/M.setup.json", "/head/M.irsetup.json"}
	s.announce(t.Context(), paths)
	if c.request == nil || !reflect.DeepEqual(c.request.Paths, paths) || !reflect.DeepEqual(c.request.WorkerLocalPaths, paths[1:]) {
		t.Fatalf("incorrect artifact properties: %v", c.request)
	}
}

func TestWorkerCapturesEnvironmentAndDefaultsToWorkspace(t *testing.T) {
	t.Setenv("TEST_WORKER_VALUE", "before")
	s := executionWorker(t)
	t.Setenv("TEST_WORKER_VALUE", "after")
	if err := os.WriteFile(filepath.Join(s.cfg.Workspace, "asset"), []byte("captured"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := s.Run(t.Context(), &pb.RunReq{Manifest: &pb.Manifest{
		Cmd: "/bin/sh", Args: []string{"-c", `printf '%s:' "$TEST_WORKER_VALUE"; cat asset`},
	}})
	if err != nil || string(r.GetStdout()) != "before:captured" {
		t.Fatalf("output %q, error %v", r.GetStdout(), err)
	}
}

func TestRunSpawnFailureIsExecutorResult(t *testing.T) {
	s := executionWorker(t)
	r, err := s.Run(t.Context(), &pb.RunReq{Manifest: &pb.Manifest{
		Cmd: filepath.Join(t.TempDir(), "missing-compiler"),
	}})
	if err != nil || !strings.Contains(r.GetExecutorError(), "start command") || len(r.GetOutputs()) != 0 {
		t.Fatalf("got %v, %v, want executor failure", r, err)
	}
}

func TestRunRejectsMissingOrStaleOutputs(t *testing.T) {
	s := executionWorker(t)
	out := filepath.Join(t.TempDir(), "out")
	if err := os.WriteFile(out, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := s.Run(t.Context(), &pb.RunReq{Manifest: &pb.Manifest{
		Cmd: "/bin/sh", Args: []string{"-c", "printf 'missing output diagnostic' >&2"}, Outputs: []string{out},
	}})
	if err != nil || !strings.Contains(r.GetExecutorError(), "declared output") || string(r.GetStderr()) != "missing output diagnostic" || len(r.GetOutputs()) != 0 {
		t.Fatalf("lost missing-output diagnostics: %v, %v", r, err)
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale output remains: %v", err)
	}
}

func TestRunFailureRemovesPartialOutputs(t *testing.T) {
	s := executionWorker(t)
	out := filepath.Join(t.TempDir(), "out")
	resp, err := s.Run(t.Context(), &pb.RunReq{Manifest: &pb.Manifest{
		Cmd: "/bin/sh", Args: []string{"-c", `printf partial > "$1"; exit 42`, "sh", out}, Outputs: []string{out},
	}})
	if err != nil || resp.ExitCode != 42 {
		t.Fatalf("compiler exit not preserved: %v, %v", resp, err)
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial output remains: %v", err)
	}
}

func TestRunReturnsBoundedDiagnosticsOnOverflow(t *testing.T) {
	s := executionWorker(t)
	defer s.Close()
	out := filepath.Join(s.cfg.Workspace, "out")
	r, err := s.Run(t.Context(), &pb.RunReq{Manifest: &pb.Manifest{
		Cmd: "/bin/sh", Args: []string{"-c", fmt.Sprintf(`printf partial > out; printf 'overflow context' >&2; head -c %d /dev/zero`, execution.MaxCapturedOutput+1)}, Outputs: []string{out},
	}})
	if err != nil || !strings.Contains(r.GetExecutorError(), "capture limit") || len(r.GetStdout()) != execution.MaxCapturedOutput || !r.GetStdoutTruncated() || r.GetStderrTruncated() || string(r.GetStderr()) != "overflow context" || len(r.GetOutputs()) != 0 {
		t.Fatalf("lost overflow result: err=%v executor=%q stdout=%d stderr=%q truncated=%v/%v", err, r.GetExecutorError(), len(r.GetStdout()), r.GetStderr(), r.GetStdoutTruncated(), r.GetStderrTruncated())
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("overflow published output: %v", err)
	}
}

func TestRunEnforcesSlotsAndCancellation(t *testing.T) {
	s := executionWorker(t)
	started := filepath.Join(t.TempDir(), "started")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := make(chan error, 1)
	go func() {
		_, err := s.Run(ctx, &pb.RunReq{Manifest: &pb.Manifest{
			Cmd: "/bin/sh", Args: []string{"-c", `touch "$1"; sleep 60`, "sh", started},
		}})
		first <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first job did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	secondCtx, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer stop()
	_, err := s.Run(secondCtx, &pb.RunReq{Manifest: &pb.Manifest{Cmd: "/bin/sh", Args: []string{"-c", "true"}}})
	if status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("second job bypassed slot limit: %v", err)
	}
	cancel()
	select {
	case err := <-first:
		if status.Code(err) != codes.Canceled {
			t.Fatalf("cancellation: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("compiler descendant survived cancellation")
	}
	resp, err := s.Run(t.Context(), &pb.RunReq{Manifest: &pb.Manifest{Cmd: "/bin/sh", Args: []string{"-c", "true"}}})
	if err != nil || resp.ExitCode != 0 {
		t.Fatalf("slot not released: %v, %v", resp, err)
	}
}
