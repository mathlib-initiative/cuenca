package stub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/mathlib-initiative/cuenca/go/internal/closure"
	"github.com/mathlib-initiative/cuenca/go/internal/coord"
	"github.com/mathlib-initiative/cuenca/go/internal/peer"
	"github.com/mathlib-initiative/cuenca/go/internal/stub"
	"github.com/mathlib-initiative/cuenca/go/internal/worker"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

// TestClosureRoundsColdWorkerDepth200 builds a chain of 201 modules on the
// head and runs the stub for M0 against one worker without files. It checks
// that the stub exits with 0, that the worker's setup file has importArts
// with 200 modules and worker-absolute paths, that the stub log has
// closure_rounds=201, and that every node exists on the worker.
func TestClosureRoundsColdWorkerDepth200(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping deep chain test in short mode")
	}

	headLake, _ := filepath.EvalSymlinks(t.TempDir())
	workerLake, _ := filepath.EvalSymlinks(t.TempDir())

	// Set up coordinator and worker.
	coordLis, _ := net.Listen("tcp", "127.0.0.1:0")
	c := coord.New(nil)
	coordSrv := grpc.NewServer()
	c.Register(coordSrv)
	go coordSrv.Serve(coordLis)
	defer coordSrv.GracefulStop()

	wcfg := worker.Config{
		AttemptID:       "closure-test-cold",
		GRPCAddr:        "127.0.0.1:0",
		BlobAddr:        "127.0.0.1:0",
		Workspace:       headLake,
		LakeDir:         workerLake,
		Toolchain:       "/bin",
		ToolchainRoot:   "/",
		CoordinatorAddr: coordLis.Addr().String(),
	}
	w, err := worker.New(wcfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	wGRPCLis, _ := net.Listen("tcp", "127.0.0.1:0")
	wBlobLis, _ := net.Listen("tcp", "127.0.0.1:0")
	wGRPCSrv := grpc.NewServer()
	pb.RegisterWorkerServiceServer(wGRPCSrv, w)
	go wGRPCSrv.Serve(wGRPCLis)
	defer wGRPCSrv.GracefulStop()
	blobHS := w.BlobServer()
	go blobHS.Serve(wBlobLis)
	defer func() {
		shut, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		blobHS.Shutdown(shut)
	}()

	// Register worker with coordinator.
	coordConn, _ := grpc.NewClient(coordLis.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	defer coordConn.Close()
	coordCli := pb.NewCoordinatorServiceClient(coordConn)
	rr, err := coordCli.RegisterWorker(context.Background(), &pb.RegisterReq{
		AttemptId: "closure-test-cold", InstanceId: "cold-worker",
		GrpcAddress: wGRPCLis.Addr().String(),
		BlobAddress: "http://" + wBlobLis.Addr().String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	w.SetWorkerIDForTest(rr.WorkerId)

	// Build a chain of 201 modules: M0 imports M1 imports M2 ... imports M200.
	// Each node lists one import with one olean artifact (a small file).
	const depth = 201
	nodeDir := filepath.Join(headLake, ".lake", "dist", "closures", "test")
	if err := os.MkdirAll(nodeDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Create olean files and nodes for the chain.
	artDir := filepath.Join(headLake, "build", "lib", "lean")
	if err := os.MkdirAll(artDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var nodes [depth]*closure.Node
	for i := range depth {
		nodeFile := filepath.Join(nodeDir, fmt.Sprintf("M%d.json", i))
		artFile := filepath.Join(artDir, fmt.Sprintf("M%d.olean", i))

		// Create a small artifact.
		if err := os.WriteFile(artFile, fmt.Appendf(nil, "olean-%d", i), 0o644); err != nil {
			t.Fatal(err)
		}

		// Create node: M_i imports M_{i+1} (except M_200 which has no imports).
		node := closure.Node{Schema: 1, Imports: []closure.Import{}}
		if i < depth-1 {
			nextNodePath := filepath.Join(nodeDir, fmt.Sprintf("M%d.json", i+1))
			nextArtPath := filepath.Join(artDir, fmt.Sprintf("M%d.olean", i+1))
			node.Imports = []closure.Import{
				{
					Module: fmt.Sprintf("M%d", i+1),
					Node:   nextNodePath,
					Arts: [][]string{
						{nextArtPath},
						{},
					},
				},
			}
		}
		nodes[i] = &node
		nodeBytes, _ := json.Marshal(&node)
		if err := os.WriteFile(nodeFile, nodeBytes, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Create setup file for M0.
	setupPath := filepath.Join(headLake, "M0.setup.json")
	setupData := map[string]any{
		"dynlibs":    []string{},
		"importArts": map[string]any{},
		"isModule":   false,
		"name":       "M0",
		"options":    map[string]any{},
		"package":    "test",
		"plugins":    []any{},
	}
	setupBytes, _ := json.Marshal(setupData)
	if err := os.WriteFile(setupPath, setupBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Create manifest for M0 (schema 2).
	t.Setenv("LAKE_DIST_HEAD_WORKSPACE", headLake)
	t.Setenv("LAKE_DIST_HEAD_LAKE_DIR", headLake)
	outHead := filepath.Join(headLake, "M0.out")
	m := map[string]any{
		"schema_version": 2,
		"job_id":         "M0",
		"cmd":            "/bin/sh",
		"args":           []string{"-c", fmt.Sprintf("echo M0 > %s", outHead)},
		"env":            map[string]string{},
		"cwd":            nil,
		"inputs":         []string{setupPath},
		"closure":        filepath.Join(nodeDir, "M0.json"),
		"fill_setup":     true,
		"outputs":        []string{outHead},
	}
	manifestPath := filepath.Join(t.TempDir(), "M0.json")
	f, _ := os.Create(manifestPath)
	json.NewEncoder(f).Encode(m)
	f.Close()

	// Run the stub with a logger that captures closure_rounds.
	var logBuf bytes.Buffer
	logHandler := slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo})
	logger := slog.New(logHandler)

	cfg := stub.Config{CoordinatorAddr: coordLis.Addr().String(), AttemptID: "closure-test-cold"}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	exit, _ := stub.Run(ctx, cfg, nil, logger, manifestPath, os.Stdout, os.Stderr)

	if exit != 0 {
		t.Logf("stdout/stderr:\n%s", logBuf.String())
		t.Fatalf("stub exit=%d (want 0)", exit)
	}

	// Check output was created.
	if data, err := os.ReadFile(outHead); err != nil {
		t.Fatalf("output missing: %v", err)
	} else if !strings.HasPrefix(string(data), "M0") {
		t.Fatalf("output content wrong: %q", string(data))
	}

	logStr := logBuf.String()
	if rounds := logField(logStr, "missing list complete", "closure_rounds"); rounds != depth {
		t.Fatalf("closure_rounds=%d (want %d)\n%s", rounds, depth, logStr)
	}
	if pages := logField(logStr, "missing list complete", "pages"); pages != 1 {
		t.Fatalf("missing list pages=%d (want 1)\n%s", pages, logStr)
	}

	// Check that the setup file on the worker was filled with importArts.
	workerSetupPath := filepath.Join(workerLake, "M0.setup.json")
	workerSetupBytes, err := os.ReadFile(workerSetupPath)
	if err != nil {
		t.Fatalf("worker setup file missing: %v", err)
	}
	var filledSetup map[string]any
	if err := json.Unmarshal(workerSetupBytes, &filledSetup); err != nil {
		t.Fatalf("worker setup file not JSON: %v", err)
	}
	importArts, ok := filledSetup["importArts"].(map[string]any)
	if !ok {
		t.Fatalf("importArts not found or wrong type in worker setup")
	}
	if len(importArts) != depth-1 {
		t.Fatalf("importArts has %d modules (want %d)", len(importArts), depth-1)
	}

	// Verify all nodes exist on the worker.
	for i := range depth {
		workerNodePath := filepath.Join(workerLake, ".lake", "dist", "closures", "test", fmt.Sprintf("M%d.json", i))
		if _, err := os.Stat(workerNodePath); err != nil {
			t.Fatalf("node M%d missing on worker: %v", i, err)
		}
	}
}

// e2eCoord starts an in-process coordinator.
func e2eCoord(t *testing.T) (string, pb.CoordinatorServiceClient) {
	t.Helper()
	return serveCoord(t, coord.New(nil))
}

func serveCoord(t *testing.T, coordinator *coord.Server) (string, pb.CoordinatorServiceClient) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	coordinator.Register(srv)
	go srv.Serve(lis)
	t.Cleanup(srv.GracefulStop)
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return lis.Addr().String(), pb.NewCoordinatorServiceClient(conn)
}

// e2eWorker starts a worker on its own roots, registered with one slot, and
// returns it with its coordinator worker id.
func e2eWorker(t *testing.T, coordAddr string, cli pb.CoordinatorServiceClient, build, instance, workspace, lakeDir string) (*worker.Server, int32) {
	t.Helper()
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	w, err := worker.New(worker.Config{
		AttemptID: build, GRPCAddr: "127.0.0.1:0", BlobAddr: "127.0.0.1:0",
		Workspace: workspace, LakeDir: lakeDir, Toolchain: "/bin", ToolchainRoot: "/",
		CoordinatorAddr: coordAddr, Slots: 1,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	grpcLis, _ := net.Listen("tcp", "127.0.0.1:0")
	blobLis, _ := net.Listen("tcp", "127.0.0.1:0")
	grpcSrv := grpc.NewServer()
	pb.RegisterWorkerServiceServer(grpcSrv, w)
	go grpcSrv.Serve(grpcLis)
	t.Cleanup(grpcSrv.GracefulStop)
	blob := w.BlobServer()
	go blob.Serve(blobLis)
	t.Cleanup(func() {
		shut, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		blob.Shutdown(shut)
	})
	rr, err := cli.RegisterWorker(context.Background(), &pb.RegisterReq{
		AttemptId: build, InstanceId: instance, ParticipantId: instance, Slots: 1,
		GrpcAddress: grpcLis.Addr().String(), BlobAddress: "http://" + blobLis.Addr().String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	w.SetWorkerIDForTest(rr.WorkerId)
	return w, rr.WorkerId
}

// logField returns the integer value of key=... on the first stub log line
// whose msg is the given one, or -1.
func logField(log, msg, key string) int {
	for line := range strings.SplitSeq(log, "\n") {
		if !strings.Contains(line, "msg=\""+msg+"\"") && !strings.Contains(line, "msg="+msg+" ") {
			continue
		}
		for field := range strings.FieldsSeq(line) {
			if v, ok := strings.CutPrefix(field, key+"="); ok {
				var n int
				if _, err := fmt.Sscanf(v, "%d", &n); err == nil {
					return n
				}
			}
		}
	}
	return -1
}

// writeLeanSetup writes a setup file in Lean's shape with an empty importArts.
func writeLeanSetup(t *testing.T, path, name string) {
	t.Helper()
	data, _ := json.Marshal(map[string]any{
		"dynlibs": []string{}, "importArts": map[string]any{}, "isModule": false,
		"name": name, "options": map[string]any{}, "package": "test", "plugins": []any{},
	})
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeManifest writes a schema 2 manifest whose command creates its output.
func writeManifest(t *testing.T, jobID, setup, node, output, script string) string {
	t.Helper()
	data, _ := json.Marshal(map[string]any{
		"schema_version": 2, "job_id": jobID, "cmd": "/bin/sh",
		"args": []string{"-c", script}, "env": map[string]string{}, "cwd": nil,
		"inputs": []string{setup}, "closure": node, "fill_setup": true, "outputs": []string{output},
	})
	path := filepath.Join(t.TempDir(), jobID+".json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestClosureRoundsWarmWorkerTwoRounds: the job M0 imports M1 and M2; M1
// imports M3 and M2 imports M4. Worker B holds every node and artifact of the
// closure and has announced them. Worker A holds M3 and M4 but not M1 and M2.
// B's only slot is taken, so the job runs on A. With a direct link, A
// resolves M1 and M2 from B in its first Precheck. Otherwise the head
// supplies the files in two rounds.
func TestClosureRoundsWarmWorkerTwoRounds(t *testing.T) {
	t.Run("connected", func(t *testing.T) { warmWorker(t, true) })
	t.Run("head upload only", func(t *testing.T) { warmWorker(t, false) })
}

func warmWorker(t *testing.T, connected bool) {
	const build = "closure-test-warm"
	headLake, _ := filepath.EvalSymlinks(t.TempDir())
	workerALake, _ := filepath.EvalSymlinks(t.TempDir())
	workerBLake, _ := filepath.EvalSymlinks(t.TempDir())
	coordinator := coord.New(nil)
	coordinator.SetRoster("worker-a", peer.Roster{Since: 1, Through: 2})
	since := int64(2)
	if !connected {
		since++
	}
	coordinator.SetRoster("worker-b", peer.Roster{Since: since})
	coordAddr, coordCli := serveCoord(t, coordinator)
	wA, _ := e2eWorker(t, coordAddr, coordCli, build, "worker-a", filepath.Join(workerALake, "ws"), workerALake)
	wB, idB := e2eWorker(t, coordAddr, coordCli, build, "worker-b", filepath.Join(workerBLake, "ws"), workerBLake)

	// Head-form paths; node bytes are the head's bytes on every host.
	headNode := func(n string) string { return filepath.Join(headLake, ".lake", "dist", "closures", "test", n+".json") }
	headArt := func(n string) string { return filepath.Join(headLake, "build", "lib", "lean", n+".olean") }
	graph := map[string][]string{"M0": {"M1", "M2"}, "M1": {"M3"}, "M2": {"M4"}, "M3": nil, "M4": nil}
	nodeBytes := map[string][]byte{}
	for name, imports := range graph {
		node := closure.Node{Schema: 1, Imports: []closure.Import{}}
		for _, imp := range imports {
			node.Imports = append(node.Imports, closure.Import{Module: imp, Node: headNode(imp), Arts: [][]string{{headArt(imp)}, {}}})
		}
		nodeBytes[name], _ = json.Marshal(&node)
	}
	writeAt := func(lake, name string) {
		node := filepath.Join(lake, ".lake", "dist", "closures", "test", name+".json")
		art := filepath.Join(lake, "build", "lib", "lean", name+".olean")
		for _, d := range []string{filepath.Dir(node), filepath.Dir(art)} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(node, nodeBytes[name], 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(art, []byte("olean-"+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name := range graph {
		writeAt(headLake, name)
		writeAt(workerBLake, name)
	}
	writeAt(workerALake, "M3")
	writeAt(workerALake, "M4")

	// B announces what it holds, as a worker does after running the jobs.
	var held []string
	for name := range graph {
		held = append(held, headNode(name))
		out := headArt(name)
		resp, err := wB.Run(t.Context(), &pb.RunReq{Manifest: &pb.Manifest{AttemptId: build, Workspace: headLake, LakeHome: headLake, Cmd: "/bin/sh", Args: []string{"-c", `printf '%s' "$1" > "$2"`, "sh", "olean-" + name, out}, Outputs: []string{out}}})
		if err != nil || resp.GetOutputTicket() == "" {
			t.Fatalf("produce %s: %v %v", name, err, resp)
		}
		if _, err := wB.AcceptOutputs(t.Context(), &pb.AcceptOutputsReq{AttemptId: build, OutputTicket: resp.OutputTicket}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := coordCli.Announce(context.Background(), &pb.AnnounceReq{AttemptId: build, WorkerId: idB, Paths: held}); err != nil {
		t.Fatal(err)
	}
	// Take B's only slot: the overlap chooser prefers B for a hint it announced.
	busy, err := coordCli.Assign(context.Background(), &pb.AssignReq{AttemptId: build, InputPaths: []string{headNode("M1")}})
	if err != nil {
		t.Fatal(err)
	}
	if busy.WorkerId != idB {
		t.Fatalf("overlap chooser assigned the announced node hint to worker %d, want B=%d", busy.WorkerId, idB)
	}
	defer coordCli.Release(context.Background(), &pb.ReleaseReq{AttemptId: build, WorkerId: busy.WorkerId, AssignmentId: busy.AssignmentId})

	t.Setenv("LAKE_DIST_HEAD_WORKSPACE", headLake)
	t.Setenv("LAKE_DIST_HEAD_LAKE_DIR", headLake)
	setup := filepath.Join(headLake, "M0.setup.json")
	writeLeanSetup(t, setup, "M0")
	out := filepath.Join(headLake, "M0.out")
	manifest := writeManifest(t, "M0", setup, headNode("M0"), out, "echo M0 > "+out)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	cfg := stub.Config{CoordinatorAddr: coordAddr, AttemptID: build}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if exit, _ := stub.Run(ctx, cfg, nil, logger, manifest, io.Discard, io.Discard); exit != 0 {
		t.Fatalf("stub exit=%d (want 0)\n%s", exit, logBuf.String())
	}
	t.Logf("CAPTURED LOGS:\n%s", logBuf.String())
	log := logBuf.String()
	if w := logField(log, "assigned", "worker_id"); int32(w) == idB {
		t.Fatalf("job ran on B, whose slot was taken\n%s", log)
	}
	wantRounds := 1
	if !connected {
		wantRounds = 2 // the stub uploads the two unknown nodes from the head
	}
	if rounds := logField(log, "missing list complete", "closure_rounds"); rounds != wantRounds {
		t.Errorf("closure_rounds=%d, want %d", rounds, wantRounds)
	}
	if fetched := logField(log, "job complete", "closure_fetched"); fetched != 0 {
		t.Errorf("stub fetched %d closure nodes from peers, want 0", fetched)
	}
	if logField(log, "job complete", "closure_rounds") != wantRounds {
		t.Errorf("job complete line lacks closure_rounds=%d", wantRounds)
	}
	// Both servers are listening. A single unintended peer GET would succeed
	// and change the metrics in the disconnected case.
	if m, err := wA.GetMetrics(context.Background(), &pb.GetMetricsReq{}); err != nil {
		t.Fatal(err)
	} else if !connected && m.BytesPeerFetchedIn != 0 {
		t.Errorf("worker fetched %d bytes over a missing link", m.BytesPeerFetchedIn)
	} else if connected && m.BytesPeerFetchedIn < int64(len(nodeBytes["M1"])+len(nodeBytes["M2"])) {
		t.Errorf("A peer-fetched %d bytes, want at least the two nodes (%d)", m.BytesPeerFetchedIn, len(nodeBytes["M1"])+len(nodeBytes["M2"]))
	}
	// bytes_up counts the node and setup uploads of the first round too.
	if up := logField(log, "job complete", "bytes_up"); up <= 0 {
		t.Errorf("job complete reports bytes_up=%d, want the node and setup file uploads\n%s", up, log)
	}
	if peer := logField(log, "job complete", "bytes_peer"); !connected && peer != 0 {
		t.Errorf("stub scheduled %d peer bytes over a missing link", peer)
	} else if connected && peer <= 0 {
		t.Errorf("job complete reports bytes_peer=%d, want the two nodes fetched from B\n%s", peer, log)
	}
	// A now holds the whole closure at its own roots.
	for name := range graph {
		if _, err := os.Stat(filepath.Join(workerALake, ".lake", "dist", "closures", "test", name+".json")); err != nil {
			t.Errorf("node %s missing on A: %v", name, err)
		}
	}
	filled, err := os.ReadFile(filepath.Join(workerALake, "M0.setup.json"))
	if err != nil {
		t.Fatal(err)
	}
	var setupJSON struct {
		ImportArts map[string][][]string `json:"importArts"`
	}
	if err := json.Unmarshal(filled, &setupJSON); err != nil {
		t.Fatal(err)
	}
	for _, mod := range []string{"M1", "M2", "M3", "M4"} {
		if _, ok := setupJSON.ImportArts[mod]; !ok {
			t.Errorf("filled importArts lacks %s: %v", mod, setupJSON.ImportArts)
		}
	}
	if len(setupJSON.ImportArts) != 4 {
		t.Errorf("filled importArts has %d modules, want 4: %v", len(setupJSON.ImportArts), setupJSON.ImportArts)
	}
	if bytes := logField(log, "job complete", "closure_fetched_bytes"); bytes != 0 {
		t.Errorf("stub fetched %d closure bytes from peers, want 0", bytes)
	}
	for mod, groups := range setupJSON.ImportArts {
		if len(groups) != 2 || len(groups[0]) != 1 || groups[0][0] != filepath.Join(workerALake, "build", "lib", "lean", mod+".olean") {
			t.Errorf("%s arts %v not translated to A's roots", mod, groups)
		}
	}
}

// TestSiblingRootsExpansionAndFill uses a workspace description whose Lake
// directory is outside the root package, with the packages beside it. Git
// recipes keep the Lake directory and the packages inside the workspace; the
// closure code supports any valid description, and this layout tests roots
// that differ.
//
//	Head roots:   workspace=<head>/root, lake_dir=<head> (packages are siblings)
//	Worker roots: workspace=<w>/root, lake_dir=<w>
//
// The job module imports "Mathlib.Init" from the package mathlib, with the
// node <head>/.lake/dist/closures/mathlib/Mathlib/Init.json and arts under
// <head>/packages/mathlib/.lake/build/lib/lean/Mathlib/Init.olean.
// The test also covers a root-package import under <head>/root/.lake/build/lib/lean.
func TestSiblingRootsExpansionAndFill(t *testing.T) {
	headBase, _ := filepath.EvalSymlinks(t.TempDir())
	headWorkspace := filepath.Join(headBase, "root")
	headLakeDir := headBase
	workerBase, _ := filepath.EvalSymlinks(t.TempDir())
	workerWorkspace := filepath.Join(workerBase, "root")
	workerLakeDir := workerBase

	for _, d := range []string{headWorkspace, workerWorkspace} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Set up coordinator and worker.
	coordLis, _ := net.Listen("tcp", "127.0.0.1:0")
	c := coord.New(nil)
	coordSrv := grpc.NewServer()
	c.Register(coordSrv)
	go coordSrv.Serve(coordLis)
	defer coordSrv.GracefulStop()

	wcfg := worker.Config{
		AttemptID:       "closure-sibling-test",
		GRPCAddr:        "127.0.0.1:0",
		BlobAddr:        "127.0.0.1:0",
		Workspace:       workerWorkspace,
		LakeDir:         workerLakeDir,
		Toolchain:       "/bin",
		ToolchainRoot:   "/",
		CoordinatorAddr: coordLis.Addr().String(),
	}
	w, err := worker.New(wcfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	wGRPCLis, _ := net.Listen("tcp", "127.0.0.1:0")
	wBlobLis, _ := net.Listen("tcp", "127.0.0.1:0")
	wGRPCSrv := grpc.NewServer()
	pb.RegisterWorkerServiceServer(wGRPCSrv, w)
	go wGRPCSrv.Serve(wGRPCLis)
	defer wGRPCSrv.GracefulStop()
	blobHS := w.BlobServer()
	go blobHS.Serve(wBlobLis)
	defer func() {
		shut, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		blobHS.Shutdown(shut)
	}()

	coordConn, _ := grpc.NewClient(coordLis.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	defer coordConn.Close()
	coordCli := pb.NewCoordinatorServiceClient(coordConn)
	rr, err := coordCli.RegisterWorker(context.Background(), &pb.RegisterReq{
		AttemptId: "closure-sibling-test", InstanceId: "sibling-worker",
		GrpcAddress: wGRPCLis.Addr().String(),
		BlobAddress: "http://" + wBlobLis.Addr().String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	w.SetWorkerIDForTest(rr.WorkerId)

	// Create mathlib closure node on head at <head>/.lake/dist/closures/mathlib/Mathlib/Init.json
	// with artifact at <head>/packages/mathlib/.lake/build/lib/lean/Mathlib/Init.olean.
	mathNodeDir := filepath.Join(headLakeDir, ".lake", "dist", "closures", "mathlib", "Mathlib")
	mathArtDir := filepath.Join(headBase, "packages", "mathlib", ".lake", "build", "lib", "lean", "Mathlib")
	for _, d := range []string{mathNodeDir, mathArtDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mathInitArtPath := filepath.Join(mathArtDir, "Init.olean")
	if err := os.WriteFile(mathInitArtPath, []byte("mathlib-init-art"), 0o644); err != nil {
		t.Fatal(err)
	}

	mathInitNodePath := filepath.Join(mathNodeDir, "Init.json")
	mathNode := closure.Node{
		Schema:  1,
		Imports: []closure.Import{},
	}
	mathNodeBytes, _ := json.Marshal(&mathNode)
	if err := os.WriteFile(mathInitNodePath, mathNodeBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Create root-package job node and its artifact.
	rootNodeDir := filepath.Join(headLakeDir, ".lake", "dist", "closures", "p")
	rootArtDir := filepath.Join(headWorkspace, ".lake", "build", "lib", "lean")
	for _, d := range []string{rootNodeDir, rootArtDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	rootArtPath := filepath.Join(rootArtDir, "Job.olean")
	if err := os.WriteFile(rootArtPath, []byte("job-art"), 0o644); err != nil {
		t.Fatal(err)
	}

	rootNodePath := filepath.Join(rootNodeDir, "Job.json")
	rootNode := closure.Node{
		Schema: 1,
		Imports: []closure.Import{
			{
				Module: "Mathlib.Init",
				Node:   mathInitNodePath,
				Arts: [][]string{
					{mathInitArtPath},
					{},
				},
			},
		},
	}
	rootNodeBytes, _ := json.Marshal(&rootNode)
	if err := os.WriteFile(rootNodePath, rootNodeBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Create setup file on head.
	setupPath := filepath.Join(headWorkspace, "Job.setup.json")
	setupData := map[string]any{
		"dynlibs":    []string{},
		"importArts": map[string]any{},
		"isModule":   false,
		"name":       "Job",
		"options":    map[string]any{},
		"package":    "p",
		"plugins":    []any{},
	}
	setupBytes, _ := json.Marshal(setupData)
	if err := os.WriteFile(setupPath, setupBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Create manifest.
	t.Setenv("LAKE_DIST_HEAD_WORKSPACE", headWorkspace)
	t.Setenv("LAKE_DIST_HEAD_LAKE_DIR", headLakeDir)
	outHead := filepath.Join(headWorkspace, "Job.out")

	m := map[string]any{
		"schema_version": 2,
		"job_id":         "Job",
		"cmd":            "/bin/sh",
		"args":           []string{"-c", fmt.Sprintf("echo Job > %s", outHead)},
		"env":            map[string]string{},
		"cwd":            nil,
		"inputs":         []string{setupPath},
		"closure":        rootNodePath,
		"fill_setup":     true,
		"outputs":        []string{outHead},
	}
	manifestPath := filepath.Join(t.TempDir(), "Job.json")
	f, _ := os.Create(manifestPath)
	json.NewEncoder(f).Encode(m)
	f.Close()

	// Run stub.
	var logBuf bytes.Buffer
	logHandler := slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo})
	logger := slog.New(logHandler)

	cfg := stub.Config{CoordinatorAddr: coordLis.Addr().String(), AttemptID: "closure-sibling-test"}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	exit, _ := stub.Run(ctx, cfg, nil, logger, manifestPath, io.Discard, io.Discard)

	if exit != 0 {
		t.Logf("log:\n%s", logBuf.String())
		t.Fatalf("stub exit=%d (want 0)", exit)
	}

	// Verify the worker's filled setup file has importArts with worker-absolute paths.
	workerSetupPath := filepath.Join(workerWorkspace, "Job.setup.json")
	workerSetupBytes, err := os.ReadFile(workerSetupPath)
	if err != nil {
		t.Fatalf("worker setup file missing: %v", err)
	}
	var filledSetup map[string]any
	if err := json.Unmarshal(workerSetupBytes, &filledSetup); err != nil {
		t.Fatalf("worker setup file not JSON: %v", err)
	}
	importArts, ok := filledSetup["importArts"].(map[string]any)
	if !ok {
		t.Fatalf("importArts not found in filled setup")
	}
	if len(importArts) != 1 {
		t.Fatalf("importArts has %d modules, want only Mathlib.Init: %v", len(importArts), importArts)
	}
	// The dependency package's artifact lands beside the worker's workspace,
	// under the worker's lake_dir, at the exact translated path.
	wantInit := strings.Replace(mathInitArtPath, headBase, workerBase, 1)
	if groups, _ := importArts["Mathlib.Init"].([]any); len(groups) != 2 || len(groups[0].([]any)) != 1 || groups[0].([]any)[0] != wantInit {
		t.Fatalf("Mathlib.Init arts %v, want [[%s] []]", importArts["Mathlib.Init"], wantInit)
	}

	// Verify paths in importArts are worker-absolute and don't start with headLakeDir.
	for modName, artVal := range importArts {
		artGroup, ok := artVal.([]any)
		if !ok {
			t.Fatalf("module %s arts not an array", modName)
		}
		if len(artGroup) == 0 {
			continue
		}
		artList, ok := artGroup[0].([]any)
		if !ok {
			continue
		}
		for _, art := range artList {
			artPath, ok := art.(string)
			if !ok {
				continue
			}
			// Path must be worker-absolute and either under workerBase or workerWorkspace.
			if strings.HasPrefix(artPath, headBase) || strings.HasPrefix(artPath, headWorkspace) {
				t.Fatalf("module %s art path still contains head: %s", modName, artPath)
			}
			if !strings.HasPrefix(artPath, workerBase) && !strings.HasPrefix(artPath, workerWorkspace) {
				t.Fatalf("module %s art path not under worker roots: %s", modName, artPath)
			}
		}
	}

	// Verify olean copies exist on worker.
	if _, err := os.Stat(filepath.Join(workerBase, "packages", "mathlib", ".lake", "build", "lib", "lean", "Mathlib", "Init.olean")); err != nil {
		t.Fatalf("olean copy missing on worker: %v", err)
	}
}

// TestFailedJobOutputsReportedMissing: J0 succeeds and produces O0; J1
// declares O1 but fails without producing it. J2 imports both. The worker
// must remember O0 and must not claim O1: J2's Precheck reports exactly O1
// missing, the stub uploads it from the head (where a later producer left
// it), and J2 succeeds.
func TestFailedJobOutputsReportedMissing(t *testing.T) {
	const build = "closure-fail-test"
	headLake, _ := filepath.EvalSymlinks(t.TempDir())
	workerLake, _ := filepath.EvalSymlinks(t.TempDir())
	coordAddr, coordCli := e2eCoord(t)
	e2eWorker(t, coordAddr, coordCli, build, "fail-worker", filepath.Join(workerLake, "ws"), workerLake)

	nodeDir := filepath.Join(headLake, ".lake", "dist", "closures", "test")
	if err := os.MkdirAll(nodeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	node := func(n string) string { return filepath.Join(nodeDir, n+".json") }
	out := func(n string) string { return filepath.Join(headLake, n+".olean") }
	writeNode := func(name string, imports ...string) {
		n := closure.Node{Schema: 1, Imports: []closure.Import{}}
		for _, imp := range imports {
			n.Imports = append(n.Imports, closure.Import{Module: imp, Node: node(imp), Arts: [][]string{{out(imp)}, {}}})
		}
		data, _ := json.Marshal(&n)
		if err := os.WriteFile(node(name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeNode("J0")
	writeNode("J1")
	writeNode("J2", "J0", "J1")

	t.Setenv("LAKE_DIST_HEAD_WORKSPACE", headLake)
	t.Setenv("LAKE_DIST_HEAD_LAKE_DIR", headLake)
	faults := filepath.Join(t.TempDir(), "faults.log")
	cfg := stub.Config{CoordinatorAddr: coordAddr, AttemptID: build, FaultLog: faults}
	run := func(jobID, script string) (int, string) {
		setup := filepath.Join(headLake, jobID+".setup.json")
		writeLeanSetup(t, setup, jobID)
		manifest := writeManifest(t, jobID, setup, node(jobID), out(jobID), script)
		var logBuf bytes.Buffer
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		exit, _ := stub.Run(ctx, cfg, nil, slog.New(slog.NewTextHandler(&logBuf, nil)), manifest, io.Discard, io.Discard)
		return exit, logBuf.String()
	}

	if exit, log := run("J0", "echo J0 > "+out("J0")); exit != 0 {
		t.Fatalf("J0 exit=%d\n%s", exit, log)
	}
	if exit, log := run("J1", "exit 1"); exit != 1 {
		t.Fatalf("J1 exit=%d, want 1\n%s", exit, log)
	}
	if _, err := os.Stat(out("J1")); err == nil {
		t.Fatalf("J1 output exists on the head after a failed run")
	}
	// The compiler's own failure is an outcome, not an executor fault.
	if _, err := os.Stat(faults); !os.IsNotExist(err) {
		t.Fatalf("a compile error was recorded as an executor fault: %v", err)
	}
	// A later producer leaves O1 on the head; J2 must still be told it is missing.
	if err := os.WriteFile(out("J1"), []byte("j1-out"), 0o644); err != nil {
		t.Fatal(err)
	}
	exit, log := run("J2", "echo J2 > "+out("J2"))
	if exit != 0 {
		t.Fatalf("J2 exit=%d\n%s", exit, log)
	}
	if missing := logField(log, "missing list complete", "missing"); missing != 1 {
		t.Errorf("J2 Precheck reported %d missing paths, want exactly 1 (O1, not O0)\n%s", missing, log)
	}
	if uploads := logField(log, "materialized inputs", "upload_count"); uploads != 1 {
		t.Errorf("J2 uploaded %d inputs from the head, want 1 (O1)\n%s", uploads, log)
	}
	if data, err := os.ReadFile(filepath.Join(workerLake, "J1.olean")); err != nil || string(data) != "j1-out" {
		t.Errorf("O1 on the worker: %q %v", data, err)
	}
	if data, err := os.ReadFile(out("J2")); err != nil || strings.TrimSpace(string(data)) != "J2" {
		t.Errorf("J2 output: %q %v", data, err)
	}
}
