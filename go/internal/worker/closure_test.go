package worker

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mathlib-initiative/cuenca/go/internal/closure"
	"github.com/mathlib-initiative/cuenca/go/internal/missing"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

// A second Precheck uses the cached node and does not call the loader again.
func TestPrecheckSchema2_CachedNodesNoTransfer(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Config{
		Workspace:     filepath.Join(dir, "ws"),
		LakeDir:       filepath.Join(dir, "lh"),
		Toolchain:     "/usr/bin",
		ToolchainRoot: "/usr",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	headDir := t.TempDir()
	headLakeDir := filepath.Join(headDir, "lh")
	if err := os.MkdirAll(headLakeDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Create a simple node with no imports.
	node := closure.Node{Schema: 1, Imports: []closure.Import{}}
	nodeBytes, _ := json.Marshal(node)
	nodeDigest := closure.Digest(nodeBytes)

	// Write node to worker's Lake directory.
	nodeDir := filepath.Join(s.cfg.LakeDir, "dist", "closures", "test")
	os.MkdirAll(nodeDir, 0o755)
	nodePath := filepath.Join(nodeDir, "Test.json")
	os.WriteFile(nodePath, nodeBytes, 0o644)

	headNodePath := filepath.Join(headLakeDir, "dist", "closures", "test", "Test.json")

	// First Precheck: will load from disk.
	req := &pb.PrecheckReq{
		InventoryVersion: missing.VerifiedVersion,
		HeadRoots: &pb.HeadRoots{
			Workspace:     headDir,
			LakeHome:      headLakeDir,
			Toolchain:     "/usr/bin",
			ToolchainRoot: "/usr",
			AttemptId:     s.cfg.AttemptID,
		},
		Closure:       headNodePath,
		ClosureDigest: nodeDigest,
		Paths:         []string{},
	}

	resp, err := s.Precheck(context.Background(), req)
	if err != nil {
		t.Fatalf("First Precheck failed: %v", err)
	}
	if len(resp.UnknownClosures) != 0 {
		t.Fatalf("First Precheck unknown closures: %v", resp.UnknownClosures)
	}

	// Get cache for this build.
	cache := s.closureCacheMgr.getOrCreateCache(req.HeadRoots, s)
	initialCalls := cache.LoaderCalls()

	// Second Precheck: should use cached node (no additional loader call).
	resp, err = s.Precheck(context.Background(), req)
	if err != nil {
		t.Fatalf("Second Precheck failed: %v", err)
	}

	finalCalls := cache.LoaderCalls()
	if finalCalls != initialCalls {
		t.Fatalf("Second Precheck called loader (cached=%d, now=%d)", initialCalls, finalCalls)
	}
}

// A wrong digest gives codes.FailedPrecondition and leaves no cache entry.
func TestPrecheckSchema2_WrongDigestFailedPrecondition(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Config{
		Workspace:     filepath.Join(dir, "ws"),
		LakeDir:       filepath.Join(dir, "lh"),
		Toolchain:     "/usr/bin",
		ToolchainRoot: "/usr",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	headDir := t.TempDir()
	headLakeDir := filepath.Join(headDir, "lh")
	os.MkdirAll(headLakeDir, 0o755)

	// Create a node and use a wrong digest.
	node := closure.Node{Schema: 1, Imports: []closure.Import{}}
	nodeBytes, _ := json.Marshal(node)
	wrongDigest := "0000000000000000000000000000000000000000000000000000000000000000"

	// Write node to worker.
	nodeDir := filepath.Join(s.cfg.LakeDir, "dist", "closures", "test")
	os.MkdirAll(nodeDir, 0o755)
	nodePath := filepath.Join(nodeDir, "Test.json")
	os.WriteFile(nodePath, nodeBytes, 0o644)

	headNodePath := filepath.Join(headLakeDir, "dist", "closures", "test", "Test.json")

	req := &pb.PrecheckReq{
		InventoryVersion: missing.VerifiedVersion,
		HeadRoots: &pb.HeadRoots{
			Workspace:     headDir,
			LakeHome:      headLakeDir,
			Toolchain:     "/usr/bin",
			ToolchainRoot: "/usr",
			AttemptId:     s.cfg.AttemptID,
		},
		Closure:       headNodePath,
		ClosureDigest: wrongDigest,
		Paths:         []string{},
	}

	// Should fail with FailedPrecondition.
	_, err = s.Precheck(context.Background(), req)
	if err == nil {
		t.Fatal("Expected error for wrong digest")
	}
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("Expected FailedPrecondition, got %v", status.Code(err))
	}

	// No cache entry should remain.
	cache := s.closureCacheMgr.getOrCreateCache(req.HeadRoots, s)
	if cache.Nodes() != 0 {
		t.Fatalf("Expected 0 cached nodes after digest failure, got %d", cache.Nodes())
	}

	// Next Precheck with correct digest should work.
	correctDigest := closure.Digest(nodeBytes)
	req.ClosureDigest = correctDigest

	resp, err := s.Precheck(context.Background(), req)
	if err != nil {
		t.Fatalf("Second Precheck with correct digest failed: %v", err)
	}
	if len(resp.UnknownClosures) != 0 {
		t.Fatalf("Unexpected unknown closures: %v", resp.UnknownClosures)
	}
}

// A worker that restarts during a build loads its nodes from disk again.
func TestPrecheckSchema2_RestartReloadsFromDisk(t *testing.T) {
	// Setup: create persistent lake_dir and workspace.
	dir := t.TempDir()
	sharedLakeDir := filepath.Join(dir, "lh")
	sharedWorkspace := filepath.Join(dir, "ws")
	os.MkdirAll(sharedLakeDir, 0o755)
	os.MkdirAll(sharedWorkspace, 0o755)

	// Create node on disk.
	node := closure.Node{Schema: 1, Imports: []closure.Import{}}
	nodeBytes, _ := json.Marshal(node)
	nodeDigest := closure.Digest(nodeBytes)

	nodeDir := filepath.Join(sharedLakeDir, "dist", "closures", "test")
	os.MkdirAll(nodeDir, 0o755)
	os.WriteFile(filepath.Join(nodeDir, "Test.json"), nodeBytes, 0o644)

	headDir := t.TempDir()
	headLakeDir := filepath.Join(headDir, "lh")
	os.MkdirAll(headLakeDir, 0o755)
	headNodePath := filepath.Join(headLakeDir, "dist", "closures", "test", "Test.json")

	// First server: load and cache the node.
	s1, _ := New(Config{
		Workspace:     sharedWorkspace,
		LakeDir:       sharedLakeDir,
		Toolchain:     "/usr/bin",
		ToolchainRoot: "/usr",
	}, nil)

	req := &pb.PrecheckReq{
		InventoryVersion: missing.VerifiedVersion,
		HeadRoots: &pb.HeadRoots{
			Workspace:     headDir,
			LakeHome:      headLakeDir,
			Toolchain:     "/usr/bin",
			ToolchainRoot: "/usr",
			AttemptId:     s1.cfg.AttemptID,
		},
		Closure:       headNodePath,
		ClosureDigest: nodeDigest,
		Paths:         []string{},
	}

	_, err := s1.Precheck(context.Background(), req)
	if err != nil {
		t.Fatalf("First Precheck failed: %v", err)
	}

	s1.Close()

	// Second server: should reload node from disk without errors.
	s2, _ := New(Config{
		Workspace:     sharedWorkspace,
		LakeDir:       sharedLakeDir,
		Toolchain:     "/usr/bin",
		ToolchainRoot: "/usr",
	}, nil)
	defer s2.Close()

	req.HeadRoots.AttemptId = s2.cfg.AttemptID
	resp, err := s2.Precheck(context.Background(), req)
	if err != nil {
		t.Fatalf("Second server Precheck failed: %v", err)
	}
	if len(resp.UnknownClosures) != 0 {
		t.Fatalf("Unexpected unknown closures after restart: %v", resp.UnknownClosures)
	}
}

// The declared outputs of a failed job are absent from the positive cache.
func TestRunSchema2_FailedOutputsNotCached(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Config{
		Workspace:     filepath.Join(dir, "ws"),
		LakeDir:       filepath.Join(dir, "lh"),
		Toolchain:     "/usr/bin",
		ToolchainRoot: "/usr",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	headDir := t.TempDir()
	headLakeDir := filepath.Join(headDir, "lh")
	os.MkdirAll(headLakeDir, 0o755)

	// Create node.
	node := closure.Node{Schema: 1, Imports: []closure.Import{}}
	nodeBytes, _ := json.Marshal(node)
	nodeDigest := closure.Digest(nodeBytes)

	nodeDir := filepath.Join(s.cfg.LakeDir, "dist", "closures", "test")
	os.MkdirAll(nodeDir, 0o755)
	os.WriteFile(filepath.Join(nodeDir, "Test.json"), nodeBytes, 0o644)

	headNodePath := filepath.Join(headLakeDir, "dist", "closures", "test", "Test.json")

	// Output that will not be created (job will fail).
	outputPath := filepath.Join(s.cfg.LakeDir, "build", "test.olean")
	os.MkdirAll(filepath.Dir(outputPath), 0o755)
	headOutputPath := filepath.Join(headLakeDir, "build", "test.olean")

	// Run a failing job using a command that will fail.
	manifest := &pb.Manifest{
		JobId:         "test",
		Cmd:           "/usr/bin/env",
		Args:          []string{"sh", "-c", "false"},
		Env:           map[string]string{},
		Inputs:        []string{},
		Outputs:       []string{outputPath},
		Workspace:     s.cfg.Workspace,
		LakeHome:      s.cfg.LakeDir,
		Toolchain:     s.cfg.Toolchain,
		ToolchainRoot: s.cfg.ToolchainRoot,
		AttemptId:     s.cfg.AttemptID,
		Closure:       headNodePath,
		FillSetup:     false,
		Schema:        2,
	}

	response, err := s.Run(context.Background(), &pb.RunReq{Manifest: manifest})
	if err == nil && response.ExitCode == 0 && response.ExecutorError == "" {
		t.Fatal("Expected Run to fail without publishing outputs")
	}

	if s.inventory.get(outputPath).phase == ready {
		t.Fatal("failed execution retained previous output verification")
	}
	// First Precheck on the same outputs should report them as missing
	// since the failed Run didn't cache them.
	precheckReq := &pb.PrecheckReq{
		InventoryVersion: missing.VerifiedVersion,
		HeadRoots: &pb.HeadRoots{
			Workspace:     headDir,
			LakeHome:      headLakeDir,
			Toolchain:     "/usr/bin",
			ToolchainRoot: "/usr",
			AttemptId:     s.cfg.AttemptID,
		},
		Closure:       headNodePath,
		ClosureDigest: nodeDigest,
		Paths:         []string{headOutputPath},
	}

	resp, err := s.Precheck(context.Background(), precheckReq)
	if err != nil {
		t.Fatalf("Precheck after failed run failed: %v", err)
	}

	// Output should be reported as missing (not cached from the failed run).
	paths, err := missing.Decode(resp.PackedMissing)
	if err != nil {
		t.Fatal(err)
	}
	found := slices.Contains(paths, headOutputPath)
	if !found {
		t.Fatalf("Expected output to be missing after failed run, got missing=%v", paths)
	}
}

// The worker replaces a setup file with its filled form. A link inside the
// Lake directory works, and no link leads the read or the write out of it.
func TestFillSetupFileStaysInLakeDir(t *testing.T) {
	s := attemptWorker(t, "fill")
	outside := t.TempDir()
	const empty = `{"name":"test","importArts":{}}`
	for _, dir := range []string{outside, filepath.Join(s.cfg.LakeDir, "real")} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "M.setup.json"), []byte(empty), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{"inside": "real", "escape": outside} {
		if err := os.Symlink(target, filepath.Join(s.cfg.LakeDir, link)); err != nil {
			t.Fatal(err)
		}
	}
	arts := map[string][][]string{"Test.Sub": {{"/w/Sub.olean"}}}
	if err := s.fillSetup(t.Context(), filepath.Join(s.cfg.LakeDir, "inside", "M.setup.json"), arts); err != nil {
		t.Fatal(err)
	}
	var filled struct {
		ImportArts map[string][][]string `json:"importArts"`
	}
	data, err := os.ReadFile(filepath.Join(s.cfg.LakeDir, "real", "M.setup.json"))
	if err != nil || json.Unmarshal(data, &filled) != nil || !reflect.DeepEqual(filled.ImportArts, arts) {
		t.Fatalf("filled setup: %s %v", data, err)
	}
	if err := s.fillSetup(t.Context(), filepath.Join(s.cfg.LakeDir, "escape", "M.setup.json"), arts); err == nil {
		t.Fatal("filled a setup file outside the Lake directory")
	}
	cacheTestContents(t, filepath.Join(outside, "M.setup.json"), empty)
	// The job's closure node: a file outside is a node that the worker lacks.
	node := "/head/.lake/escape/M.setup.json"
	reply, err := s.Precheck(t.Context(), &pb.PrecheckReq{InventoryVersion: missing.VerifiedVersion, Closure: node, ClosureDigest: strings.Repeat("0", 64),
		HeadRoots: &pb.HeadRoots{Workspace: "/head", LakeHome: "/head/.lake", Toolchain: "/usr/bin", ToolchainRoot: "/usr", AttemptId: s.cfg.AttemptID}})
	if err != nil || !slices.Equal(reply.UnknownClosures, []string{node}) {
		t.Fatalf("read a closure node outside the Lake directory: %v %v", reply, err)
	}
}

// A second Precheck of the same path adds nothing to the positive cache.
func TestPrecheckSchema2_OnlyUnseenPathsStatted(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Config{
		Workspace:     filepath.Join(dir, "ws"),
		LakeDir:       filepath.Join(dir, "lh"),
		Toolchain:     "/usr/bin",
		ToolchainRoot: "/usr",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// Create a test file.
	testFile := filepath.Join(s.cfg.LakeDir, "test.txt")
	os.WriteFile(testFile, []byte("test"), 0o644)

	// Create node.
	node := closure.Node{Schema: 1, Imports: []closure.Import{}}
	nodeBytes, _ := json.Marshal(node)
	nodeDigest := closure.Digest(nodeBytes)

	nodeDir := filepath.Join(s.cfg.LakeDir, "dist", "closures", "test")
	os.MkdirAll(nodeDir, 0o755)
	os.WriteFile(filepath.Join(nodeDir, "Test.json"), nodeBytes, 0o644)

	headDir := t.TempDir()
	headLakeDir := filepath.Join(headDir, "lh")
	os.MkdirAll(headLakeDir, 0o755)
	headNodePath := filepath.Join(headLakeDir, "dist", "closures", "test", "Test.json")
	headTestPath := filepath.Join(headLakeDir, "test.txt")

	req := &pb.PrecheckReq{
		InventoryVersion: missing.VerifiedVersion,
		HeadRoots: &pb.HeadRoots{
			Workspace:     headDir,
			LakeHome:      headLakeDir,
			Toolchain:     "/usr/bin",
			ToolchainRoot: "/usr",
			AttemptId:     s.cfg.AttemptID,
		},
		Closure:       headNodePath,
		ClosureDigest: nodeDigest,
		Paths:         []string{headTestPath},
	}

	// First Precheck caches the positive result.
	_, err = s.Precheck(context.Background(), req)
	if err != nil {
		t.Fatalf("First Precheck failed: %v", err)
	}

	// Get the path cache and its size.
	pathCache := s.closureCacheMgr.getOrCreatePathCache(req.HeadRoots, nil)
	pathCache.mu.Lock()
	firstCount := len(pathCache.paths)
	pathCache.mu.Unlock()

	// The second Precheck uses the cached path.
	_, err = s.Precheck(context.Background(), req)
	if err != nil {
		t.Fatalf("Second Precheck failed: %v", err)
	}

	pathCache.mu.Lock()
	secondCount := len(pathCache.paths)
	pathCache.mu.Unlock()

	if secondCount != firstCount {
		t.Fatalf("Positive cache grew on second Precheck (%d -> %d)", firstCount, secondCount)
	}
}

// Concurrent Prechecks share one parsed node.
func TestPrecheckSchema2_ConcurrentParsingShared(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Config{
		Workspace:     filepath.Join(dir, "ws"),
		LakeDir:       filepath.Join(dir, "lh"),
		Toolchain:     "/usr/bin",
		ToolchainRoot: "/usr",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// Create node.
	node := closure.Node{Schema: 1, Imports: []closure.Import{}}
	nodeBytes, _ := json.Marshal(node)
	nodeDigest := closure.Digest(nodeBytes)

	nodeDir := filepath.Join(s.cfg.LakeDir, "dist", "closures", "test")
	os.MkdirAll(nodeDir, 0o755)
	os.WriteFile(filepath.Join(nodeDir, "Test.json"), nodeBytes, 0o644)

	headDir := t.TempDir()
	headLakeDir := filepath.Join(headDir, "lh")
	os.MkdirAll(headLakeDir, 0o755)
	headNodePath := filepath.Join(headLakeDir, "dist", "closures", "test", "Test.json")

	req := &pb.PrecheckReq{
		InventoryVersion: missing.VerifiedVersion,
		HeadRoots: &pb.HeadRoots{
			Workspace:     headDir,
			LakeHome:      headLakeDir,
			Toolchain:     "/usr/bin",
			ToolchainRoot: "/usr",
			AttemptId:     s.cfg.AttemptID,
		},
		Closure:       headNodePath,
		ClosureDigest: nodeDigest,
		Paths:         []string{},
	}

	// Run 16 concurrent Prechecks.
	done := make(chan error, 16)
	for range 16 {
		go func() {
			resp, err := s.Precheck(context.Background(), req)
			if err != nil {
				done <- err
				return
			}
			if len(resp.UnknownClosures) != 0 {
				done <- status.Errorf(codes.Internal, "unexpected unknown closures: %v", resp.UnknownClosures)
				return
			}
			done <- nil
		}()
	}

	for range 16 {
		if err := <-done; err != nil {
			t.Fatalf("concurrent Precheck failed: %v", err)
		}
	}

	// Verify metrics show only 1 cached node (shared parsing).
	cache := s.closureCacheMgr.getOrCreateCache(req.HeadRoots, s)
	if cache.Nodes() != 1 {
		t.Fatalf("Expected 1 cached node (shared parsing), got %d", cache.Nodes())
	}

	// Verify only 1 loader call (parse happened once).
	if cache.LoaderCalls() != 1 {
		t.Fatalf("Expected 1 loader call for concurrent parsing, got %d", cache.LoaderCalls())
	}
}
