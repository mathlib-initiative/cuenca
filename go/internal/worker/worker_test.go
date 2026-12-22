package worker_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/mathlib-initiative/cuenca/go/internal/closure"
	"github.com/mathlib-initiative/cuenca/go/internal/h2cutil"
	"github.com/mathlib-initiative/cuenca/go/internal/missing"
	"github.com/mathlib-initiative/cuenca/go/internal/worker"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// h2cClient returns an HTTP/2-cleartext client for the worker blob endpoint.
func h2cClient() *http.Client {
	return h2cutil.NewClient(0)
}

// startWorker starts gRPC and blob listeners on dynamic ports and returns a
// connected gRPC client, the base blob URL and a shutdown function.
func startWorker(t *testing.T) (*worker.Server, pb.WorkerServiceClient, string, *http.Client, func()) {
	t.Helper()
	dir := t.TempDir()
	cfg := worker.Config{
		GRPCAddr:      "127.0.0.1:0",
		BlobAddr:      "127.0.0.1:0",
		Workspace:     filepath.Join(dir, "ws"),
		LakeDir:       filepath.Join(dir, "lh"),
		Toolchain:     "/usr/bin",
		ToolchainRoot: "/usr",
	}
	if err := os.MkdirAll(cfg.Workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.LakeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := worker.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	grpcLis, _ := net.Listen("tcp", "127.0.0.1:0")
	blobLis, _ := net.Listen("tcp", "127.0.0.1:0")
	grpcSrv := grpc.NewServer()
	pb.RegisterWorkerServiceServer(grpcSrv, s)
	go grpcSrv.Serve(grpcLis)
	blobSrv := s.BlobServer()
	go blobSrv.Serve(blobLis)

	conn, err := grpc.NewClient(grpcLis.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	cleanup := func() {
		conn.Close()
		grpcSrv.GracefulStop()
		shut, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = blobSrv.Shutdown(shut)
	}
	return s, pb.NewWorkerServiceClient(conn), "http://" + blobLis.Addr().String(), h2cClient(), cleanup
}

func TestHealthz(t *testing.T) {
	_, _, base, client, cleanup := startWorker(t)
	defer cleanup()
	r, err := client.Get(base + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		t.Fatalf("status: %d", r.StatusCode)
	}
	b, _ := io.ReadAll(r.Body)
	if string(b) != "ok" {
		t.Fatalf("body: %q", b)
	}
}

func TestArtifactPutGetUncompressed(t *testing.T) {
	_, _, base, client, cleanup := startWorker(t)
	defer cleanup()
	rel := "build/lib/lean/Foo.olean"
	payload := []byte{0x00, 0x01, 'h', 'i', 0xFF, 'b', 'y', 'e'}

	// PUT
	req, _ := http.NewRequest(http.MethodPut, base+"/artifact/"+rel,
		bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/octet-stream")
	r, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode/100 != 2 {
		t.Fatalf("PUT status: %d", r.StatusCode)
	}

	// GET
	r, err = client.Get(base + "/artifact/" + rel)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if !bytes.Equal(body, payload) {
		t.Fatalf("body mismatch: got %v want %v", body, payload)
	}
}

func TestArtifactURLDecodedOnce(t *testing.T) {
	s, _, base, client, cleanup := startWorker(t)
	defer cleanup()
	rel := "build/literal%2Fname%file"
	req, err := http.NewRequest(http.MethodPut, base+"/artifact/"+url.PathEscape(rel), strings.NewReader("data"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusNoContent {
		t.Fatalf("PUT status %d", r.StatusCode)
	}
	if got, err := os.ReadFile(filepath.Join(s.WorkerRoots().LakeDir, rel)); err != nil || string(got) != "data" {
		t.Fatalf("URL changed the filename: %q, %v", got, err)
	}
}

func TestArtifactGetWithZstd(t *testing.T) {
	_, _, base, client, cleanup := startWorker(t)
	defer cleanup()
	rel := "build/x.dat"
	payload := bytes.Repeat([]byte("AAABBBCCC"), 1024) // 9 KiB, compressible

	// PUT uncompressed.
	req, _ := http.NewRequest(http.MethodPut, base+"/artifact/"+rel, bytes.NewReader(payload))
	r, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode/100 != 2 {
		t.Fatalf("PUT status: %d", r.StatusCode)
	}

	// GET with Accept-Encoding: zstd: the server compresses the body.
	req, _ = http.NewRequest(http.MethodGet, base+"/artifact/"+rel, nil)
	req.Header.Set("Accept-Encoding", "zstd")
	r, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if r.Header.Get("Content-Encoding") != "zstd" {
		t.Fatalf("expected zstd encoding, got %q", r.Header.Get("Content-Encoding"))
	}
	dec, err := zstd.NewReader(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(dec)
	dec.Close()
	r.Body.Close()
	if !bytes.Equal(got, payload) {
		t.Fatalf("zstd round-trip mismatch")
	}
}

func TestArtifactPutWithZstd(t *testing.T) {
	_, _, base, client, cleanup := startWorker(t)
	defer cleanup()
	rel := "build/y.dat"
	payload := bytes.Repeat([]byte("XYZ"), 4096)

	var compressed bytes.Buffer
	enc, _ := zstd.NewWriter(&compressed)
	_, _ = enc.Write(payload)
	enc.Close()

	req, _ := http.NewRequest(http.MethodPut, base+"/artifact/"+rel, &compressed)
	req.Header.Set("Content-Encoding", "zstd")
	r, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode/100 != 2 {
		t.Fatalf("PUT status: %d", r.StatusCode)
	}
	// GET uncompressed and compare.
	r, err = client.Get(base + "/artifact/" + rel)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if !bytes.Equal(got, payload) {
		t.Fatal("compressed PUT did not round-trip")
	}
}

func TestArtifactPath_RejectsTraversal(t *testing.T) {
	_, _, base, client, cleanup := startWorker(t)
	defer cleanup()
	r, err := client.Get(base + "/artifact/" + "../etc/passwd")
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode < 400 {
		t.Fatalf("expected 4xx for traversal, got %d", r.StatusCode)
	}
}

func TestPrecheck(t *testing.T) {
	s, cli, _, _, cleanup := startWorker(t)
	defer cleanup()
	ctx := context.Background()
	headRoots := &pb.HeadRoots{
		Workspace: "/head/ws", LakeHome: "/head/lh",
		Toolchain: "/head/tc/bin", ToolchainRoot: "/head/tc",
	}
	// Place a file under worker's lake_dir corresponding to /head/lh/foo.
	got := filepath.Join(s.WorkerRoots().LakeDir, "foo")
	if err := os.WriteFile(got, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	node := []byte(`{"schema":1,"imports":[]}`)
	if err := os.WriteFile(filepath.Join(s.WorkerRoots().LakeDir, "node.json"), node, 0600); err != nil {
		t.Fatal(err)
	}
	req := &pb.PrecheckReq{HeadRoots: headRoots, Paths: []string{"/head/lh/foo", "/head/lh/nope"},
		Closure: "/head/lh/node.json", ClosureDigest: closure.Digest(node)}
	for _, v := range []uint32{0, 1, 2, 4} {
		req.InventoryVersion = v
		if _, err := cli.Precheck(ctx, req); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("inventory version %d: %v", v, err)
		}
	}
	req.InventoryVersion = missing.VerifiedVersion
	resp, err := cli.Precheck(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	paths, err := missing.Decode(resp.PackedMissing)
	if err != nil || len(paths) != 1 || paths[0] != "/head/lh/nope" {
		t.Fatalf("missing: %+v %v", paths, err)
	}
	req.Closure = ""
	if _, err := cli.Precheck(ctx, req); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("missing closure: %v", err)
	}
}

func TestRun_RealProcWithOutputs(t *testing.T) {
	s, cli, _, _, cleanup := startWorker(t)
	defer cleanup()
	ctx := context.Background()
	headLake := "/head/lh"
	outHead := headLake + "/out.txt"
	workerOut := filepath.Join(s.WorkerRoots().LakeDir, "out.txt")
	cwd := "/tmp"
	m := &pb.Manifest{
		JobId:     "test",
		Cmd:       "/bin/sh",
		Args:      []string{"-c", "printf SO; printf SE 1>&2; echo body > " + workerOut},
		Env:       map[string]string{},
		Cwd:       &cwd,
		Outputs:   []string{outHead},
		Workspace: "/head/ws", LakeHome: headLake,
		Toolchain: "/head/tc/bin", ToolchainRoot: "/head/tc",
	}
	resp, err := cli.Run(ctx, &pb.RunReq{Manifest: m})
	if err != nil {
		t.Fatal(err)
	}
	if resp.ExitCode != 0 {
		t.Fatalf("exit: %d  stderr=%q", resp.ExitCode, resp.Stderr)
	}
	if string(resp.Stdout) != "SO" {
		t.Errorf("stdout: %q", resp.Stdout)
	}
	if string(resp.Stderr) != "SE" {
		t.Errorf("stderr: %q", resp.Stderr)
	}
	if len(resp.Outputs) != 1 || resp.Outputs[0] != outHead {
		t.Fatalf("outputs: %v", resp.Outputs)
	}
	if data, err := os.ReadFile(workerOut); err != nil {
		t.Fatalf("output file: %v", err)
	} else if !strings.HasPrefix(string(data), "body") {
		t.Fatalf("content: %q", string(data))
	}
}

func TestRun_NonZeroExitPropagates(t *testing.T) {
	_, cli, _, _, cleanup := startWorker(t)
	defer cleanup()
	cwd := "/tmp"
	resp, err := cli.Run(context.Background(), &pb.RunReq{Manifest: &pb.Manifest{
		JobId: "fail", Cmd: "/bin/sh", Args: []string{"-c", "exit 42"},
		Cwd: &cwd, Workspace: "/h/ws", LakeHome: "/h/lh",
		Toolchain: "/h/tc/bin", ToolchainRoot: "/h/tc",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.ExitCode != 42 {
		t.Errorf("exit: got %d want 42", resp.ExitCode)
	}
}

func TestMetrics(t *testing.T) {
	_, cli, _, _, cleanup := startWorker(t)
	defer cleanup()
	ctx := context.Background()
	cwd := "/tmp"
	for range 2 {
		_, err := cli.Run(ctx, &pb.RunReq{Manifest: &pb.Manifest{
			JobId: "noop", Cmd: "/bin/sh", Args: []string{"-c", "true"},
			Cwd: &cwd, Workspace: "/h/ws", LakeHome: "/h/lh",
			Toolchain: "/h/tc/bin", ToolchainRoot: "/h/tc",
		}})
		if err != nil {
			t.Fatal(err)
		}
	}
	snap, err := cli.GetMetrics(ctx, &pb.GetMetricsReq{})
	if err != nil {
		t.Fatal(err)
	}
	if snap.JobsRun != 2 {
		t.Errorf("jobs_run: got %d want 2", snap.JobsRun)
	}
}
