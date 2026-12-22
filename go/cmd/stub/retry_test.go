package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/mathlib-initiative/cuenca/go/internal/coord"
	"github.com/mathlib-initiative/cuenca/go/internal/worker"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

// All three commands print diagnostics. The first omits a declared output.
// The second produces it, but its download fails. Lake must see only the third.
func TestOnlyFinalTryReachesLake(t *testing.T) {
	head, _ := filepath.EvalSymlinks(t.TempDir())
	remote, _ := filepath.EvalSymlinks(t.TempDir())
	w, err := worker.New(worker.Config{Workspace: remote, LakeDir: remote, Toolchain: "/bin", ToolchainRoot: "/"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	listen := func() net.Listener {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	rpc, blobs := listen(), listen()
	s := grpc.NewServer()
	c := coord.New(nil)
	c.Register(s)
	pb.RegisterWorkerServiceServer(s, w)
	go s.Serve(rpc)
	defer s.Stop()
	h := w.BlobServer()
	handler := h.Handler
	var downloads atomic.Int32
	h.Handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && downloads.Add(1) == 1 {
			http.Error(rw, "lost output", http.StatusServiceUnavailable)
			return
		}
		handler.ServeHTTP(rw, r)
	})
	go h.Serve(blobs)
	defer h.Close()
	address := rpc.Addr().String()
	if _, err := c.RegisterWorker(t.Context(), &pb.RegisterReq{GrpcAddress: address, BlobAddress: "http://" + blobs.Addr().String(), Slots: 1}); err != nil {
		t.Fatal(err)
	}

	node := filepath.Join(head, "node.json")
	if err := os.WriteFile(node, []byte(`{"schema":1,"imports":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	script := `if ! test -e ran; then
  touch ran
  echo incomplete; echo incomplete >&2
else
  echo stdout; echo stderr >&2
  echo ok > out
fi`
	out := filepath.Join(head, "out")
	raw, err := json.Marshal(map[string]any{"schema_version": 2, "job_id": "retry", "cmd": "/bin/sh",
		"args": []string{"-c", script}, "closure": node, "outputs": []string{out}})
	if err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(head, "job.json")
	if err := os.WriteFile(manifest, raw, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], manifest)
	cmd.Env = []string{"STUB_TEST_RUN_MAIN=1", "LAKE_DIST_COORDINATOR=" + address,
		"LAKE_DIST_HEAD_WORKSPACE=" + head, "LAKE_DIST_HEAD_LAKE_DIR=" + head,
		"GRPC_GO_LOG_SEVERITY_LEVEL=info", "GODEBUG=http2debug=1"}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	if err != nil || string(stdout) != "stdout\n" || stderr.String() != "stderr\n" {
		t.Fatalf("stub: %v, stdout %q, stderr %.500q", err, stdout, stderr.String())
	}
	if b, err := os.ReadFile(out); err != nil || string(b) != "ok\n" || downloads.Load() != 2 {
		t.Fatalf("output %q, %v, downloads %d", b, err, downloads.Load())
	}
}
