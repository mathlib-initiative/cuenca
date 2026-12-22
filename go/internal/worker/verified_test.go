package worker

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/closure"
	"github.com/mathlib-initiative/cuenca/go/internal/inputcache"
	"github.com/mathlib-initiative/cuenca/go/internal/missing"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Even files that already exist at first use must match
// the head, including outputs of an earlier execution on this worker.
func TestVerifiedInventory(t *testing.T) {
	for _, cache := range []bool{false, true} {
		name := "memory"
		var store *inputcache.Store
		if cache {
			name = "persistent"
			store = testWorkerInputCache(t)
		}
		t.Run(name, func(t *testing.T) {
			s := inputCacheWorker(t, "verified-"+name, store)
			write := func(path, contents string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(s.cfg.LakeDir, path), []byte(contents), 0600); err != nil {
					t.Fatal(err)
				}
			}
			head := cacheTestHeadLake + "/"
			node := closure.Node{Schema: 1, Imports: []closure.Import{{
				Module: "Parent", Node: head + "Parent.json", Arts: [][]string{{head + "Parent.olean"}},
			}}}
			body, err := json.Marshal(node)
			if err != nil {
				t.Fatal(err)
			}
			write("Child.json", string(body))
			write("Parent.json", `{"schema":1,"imports":[]}`)
			req := &pb.PrecheckReq{
				HeadRoots: &pb.HeadRoots{AttemptId: s.cfg.AttemptID, LakeHome: cacheTestHeadLake},
				Closure:   head + "Child.json", ClosureDigest: closure.Digest(body),
				InventoryVersion: missing.VerifiedVersion, Paths: []string{head + "Extra.c"},
			}
			check := func(want ...string) {
				t.Helper()
				out, err := s.Precheck(t.Context(), req)
				if err != nil {
					t.Fatal(err)
				}
				paths, err := missing.Decode(out.PackedMissing)
				if err != nil || len(out.UnknownClosures) > 0 || !slices.Equal(paths, want) || out.InventoryVersion != missing.VerifiedVersion {
					t.Fatalf("missing %v, want %v, %v", paths, want, err)
				}
			}
			stale := testInputIdentity("Parent.olean", "expected")
			current := testInputIdentity("Extra.c", "source")
			write(stale.Path, "previous")
			write(current.Path, "source")
			check(head+current.Path, head+stale.Path)
			b, err := json.Marshal(inputcache.LookupRequest{VerifyWorkspace: true, Inputs: []inputcache.Descriptor{stale, current}})
			if err != nil {
				t.Fatal(err)
			}
			r := cacheTestHTTP(t, s, http.MethodPost, "/input-cache", bytes.NewReader(b), nil)
			var reply inputcache.LookupResponse
			if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &reply) != nil || !slices.Equal(reply.Hits, []string{current.Path}) || reply.WorkspaceHits != 1 || reply.WorkspaceBytes != current.Size || s.inputCacheHits.Load() != 0 {
				t.Fatalf("bad workspace verification: %d %+v", r.Code, reply)
			}
			check(head + stale.Path)
			if r := cacheTestPut(t, s, stale, "previous", false); r.Code/100 == 2 {
				t.Fatal("accepted stale data")
			}
			check(head + stale.Path)
			if r := cacheTestPut(t, s, stale, "expected", true); r.Code != http.StatusNoContent {
				t.Fatal(r.Code)
			}
			check()
			cacheTestContents(t, filepath.Join(s.cfg.LakeDir, stale.Path), "expected")
		})
	}
}

// New artifact types need an identity policy before they may be reused.
func TestVerifiedInventoryRejectsUnknownImport(t *testing.T) {
	s := inputCacheWorker(t, "verified-unknown", nil)
	path := cacheTestHeadLake + "/extra.new"
	req := &pb.PrecheckReq{InventoryVersion: missing.VerifiedVersion}
	_, err := s.missingPage(t.Context(), req, &closure.Expansion{Head: []string{path}, Worker: []string{path}}, nil, nil)
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("unexpected result %v", err)
	}
}
