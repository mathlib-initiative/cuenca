package worker

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/attemptid"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

func attemptWorker(t *testing.T, id string) *Server {
	t.Helper()
	ws := t.TempDir()
	s, err := New(Config{Workspace: ws, LakeDir: filepath.Join(ws, ".lake"), AttemptID: id, Toolchain: "/bin", ToolchainRoot: "/", Slots: 2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func TestBuildRejectsOtherRequestsAndWorkspaceReuse(t *testing.T) {
	s := attemptWorker(t, "dirty-snapshot")
	if _, err := New(s.cfg, nil); err == nil {
		t.Fatal("concurrent process claimed same workspace")
	}
	for _, id := range []string{"", "other-build"} {
		if _, err := s.Precheck(t.Context(), &pb.PrecheckReq{HeadRoots: &pb.HeadRoots{AttemptId: id}}); err == nil {
			t.Fatal("cross-build precheck")
		}
		if _, err := s.PeerFetch(t.Context(), &pb.PeerFetchReq{HeadRoots: &pb.HeadRoots{AttemptId: id}}); err == nil {
			t.Fatal("cross-build peer fetch")
		}
		if _, err := s.Run(t.Context(), &pb.RunReq{Manifest: &pb.Manifest{AttemptId: id}}); err == nil {
			t.Fatal("cross-build execution")
		}
		for _, method := range []string{http.MethodGet, http.MethodPut} {
			req := httptest.NewRequest(method, "/artifact/file", strings.NewReader("wrong"))
			req.Header.Set(attemptid.Header, id)
			rr := httptest.NewRecorder()
			s.BlobMux().ServeHTTP(rr, req)
			if rr.Code != http.StatusPreconditionFailed {
				t.Fatalf("cross-build HTTP: %d", rr.Code)
			}
		}
	}
	s.Close()
	restarted, err := New(s.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	restarted.Close()
	other := s.cfg
	other.AttemptID = "new-edit"
	if _, err := New(other, nil); err == nil {
		t.Fatal("new build reused old files")
	}
}

func TestConcurrentBuildsUsePresyncedSourcesWithSameLogicalPaths(t *testing.T) {
	a, b := attemptWorker(t, "edit-a"), attemptWorker(t, "edit-b")
	for i, w := range []*Server{a, b} {
		if err := os.WriteFile(filepath.Join(w.cfg.Workspace, "Source.lean"), []byte([]string{"uncommitted A", "uncommitted B"}[i]), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	type result struct {
		w    *Server
		err  error
		exit int32
	}
	done := make(chan result, 2)
	for _, w := range []*Server{a, b} {
		go func() {
			cwd := "/head"
			r, err := w.Run(t.Context(), &pb.RunReq{Manifest: &pb.Manifest{AttemptId: w.cfg.AttemptID, Cmd: "/bin/sh", Args: []string{"-c", "sleep 0.1; cat /head/Source.lean > /head/.lake/result"}, Workspace: "/head", LakeHome: "/head/.lake", Toolchain: "/bin", ToolchainRoot: "/", Cwd: &cwd, Inputs: []string{"/head/Source.lean"}, Outputs: []string{"/head/.lake/result"}}})
			done <- result{w, err, r.GetExitCode()}
		}()
	}
	for range 2 {
		r := <-done
		if r.err != nil || r.exit != 0 {
			t.Fatalf("execution failed: %v, %d", r.err, r.exit)
		}
	}
	for i, w := range []*Server{a, b} {
		data, err := os.ReadFile(filepath.Join(w.cfg.LakeDir, "result"))
		if err != nil || string(data) != []string{"uncommitted A", "uncommitted B"}[i] {
			t.Fatalf("snapshot contamination: %q %v", data, err)
		}
	}
}
