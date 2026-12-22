package stub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/inputcache"
	"github.com/mathlib-initiative/cuenca/go/internal/missing"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

func cacheTestDigest(data string) string {
	sum := sha256.Sum256([]byte(data))
	return hex.EncodeToString(sum[:])
}

// Each stage uses a fresh workspace; only the content store survives.
func TestInputCacheReuseAcrossBuildsAndChangedHeadInput(t *testing.T) {
	store, err := inputcache.Open(t.TempDir(), inputcache.Limits{MaxBytes: 1 << 20, MaxEntries: 64})
	if err != nil {
		t.Fatal(err)
	}
	var uploads int
	for stage, body := range []string{"aaa", "aaa", "bbb", "aaa"} {
		head := t.TempDir()
		worker := t.TempDir()
		path := filepath.Join(head, "A.olean")
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(worker)
		if err != nil {
			t.Fatal(err)
		}
		lookups := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/input-cache":
				lookups++
				var req inputcache.LookupRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					w.WriteHeader(400)
					return
				}
				if len(req.Inputs) != 1 {
					t.Errorf("duplicate explicit/closure input reached worker: %d", len(req.Inputs))
				}
				out := inputcache.LookupResponse{Version: 1, Hits: []string{}}
				for _, d := range req.Inputs {
					hit, err := store.RestoreIn(r.Context(), d, root, d.Path)
					if err != nil {
						t.Error(err)
					}
					if hit {
						out.Hits = append(out.Hits, d.Path)
						out.Bytes += d.Size
					}
				}
				_ = json.NewEncoder(w).Encode(out)
			case strings.HasPrefix(r.URL.Path, "/artifact/"):
				// Exercise production head upload and identity headers. Worker tests
				// independently verify decoding and rejected content.
				if r.Header.Get(inputcache.DigestHeader) != cacheTestDigest(body) {
					t.Error("missing authoritative digest")
				}
				uploads++
				d := inputcache.Descriptor{Path: "A.olean", SHA256: cacheTestDigest(body), Size: int64(len(body))}
				if _, _, err := store.ReceiveIn(r.Context(), d, root, d.Path, strings.NewReader(body)); err != nil {
					t.Error(err)
				}
				_, _ = io.Copy(io.Discard, r.Body)
				w.WriteHeader(204)
			default:
				w.WriteHeader(404)
			}
		}))
		j := job{ctx: context.Background(), headRoots: &pb.HeadRoots{LakeHome: head}, assign: &pb.AssignResp{BlobAddress: server.URL}, blobClient: server.Client(), log: slog.New(slog.NewTextHandler(io.Discard, nil)), verifyExisting: map[string]bool{path: true}, preMissing: []string{path, path}}
		if err := j.reuseInputs(); err != nil {
			t.Fatal(err)
		}
		expectedHit := stage == 1 || stage == 3
		if (j.inputCacheHits == 1) != expectedHit {
			t.Fatalf("stage%d hits=%d", stage, j.inputCacheHits)
		}
		if lookups != 1 {
			t.Fatalf("lookups=%d", lookups)
		}
		if expectedHit {
			if len(j.preMissing) != 0 || j.inputCacheBytes != 3 {
				t.Fatal("hit was not removed from transfer plan")
			}
		} else {
			if _, err := uploadFromHeadVerified(j.ctx, j.blobClient, server.URL, j.headRoots, []string{path}, j.inputDescriptors); err != nil {
				t.Fatal(err)
			}
		}
		got, err := os.ReadFile(filepath.Join(worker, "A.olean"))
		if err != nil || string(got) != body {
			t.Fatalf("stage%d wrong input %q %v", stage, got, err)
		}
		server.Close()
		root.Close()
	}
	if uploads != 2 {
		t.Fatalf("expected only first and changed inputs transferred; got %d", uploads)
	}
}

func TestAbsentInputDoesNotHashOrContactWorker(t *testing.T) {
	j := job{preMissing: []string{"/does/not/exist/A.olean"}}
	original := append([]string(nil), j.preMissing...)
	if err := j.reuseInputs(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(j.preMissing, original) || j.inputDescriptors != nil {
		t.Fatal("disabled cache changed transfer")
	}
}

func TestInputCacheRejectsUnrequestedHit(t *testing.T) {
	head := t.TempDir()
	path := filepath.Join(head, "A.olean")
	os.WriteFile(path, []byte("x"), 0600)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		io.WriteString(w, `{"version":1,"hits":["Other.olean"],"bytes":1}`)
	}))
	defer server.Close()
	j := job{ctx: context.Background(), headRoots: &pb.HeadRoots{LakeHome: head}, assign: &pb.AssignResp{BlobAddress: server.URL}, blobClient: server.Client(), verifyExisting: map[string]bool{path: true}, preMissing: []string{path}}
	if err := j.reuseInputs(); err == nil {
		t.Fatal("unrequested cache input accepted")
	}
}

func TestUnmarkedInputsSkipLookup(t *testing.T) {
	j := job{}
	for i := 0; i <= missing.MaxPaths; i++ {
		j.preMissing = append(j.preMissing, fmt.Sprintf("/missing/%d.olean", i))
	}
	if err := j.reuseInputs(); err != nil {
		t.Fatal(err)
	}
	if len(j.preMissing) != missing.MaxPaths+1 || j.inputDescriptors != nil {
		t.Fatal("legacy transfer changed")
	}
}

func TestInputCacheLookupFailureKeepsVerifiedTransfer(t *testing.T) {
	head := t.TempDir()
	path := filepath.Join(head, "A.olean")
	if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer server.Close()
	j := job{ctx: context.Background(), headRoots: &pb.HeadRoots{LakeHome: head}, assign: &pb.AssignResp{BlobAddress: server.URL}, blobClient: server.Client(), verifyExisting: map[string]bool{path: true}, preMissing: []string{path}}
	if err := j.reuseInputs(); err == nil {
		t.Fatal("expected unavailable lookup")
	}
	if len(j.preMissing) != 1 || j.inputCacheHits != 0 || j.inputDescriptors[path].SHA256 != cacheTestDigest("x") {
		t.Fatal("lookup failure lost verified transfer")
	}
}

// The per-attempt guarantee also applies when the worker has no persistent
// store. An optional lookup failure must still leave verified transfers.
func TestVerifiedInventoryWithoutStore(t *testing.T) {
	head := t.TempDir()
	path := filepath.Join(head, "A.olean")
	if err := os.WriteFile(path, []byte("right"), 0600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req inputcache.LookupRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !req.VerifyWorkspace || len(req.Inputs) != 1 || req.Inputs[0].SHA256 != cacheTestDigest("right") {
			t.Error("missing workspace identity")
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	j := job{ctx: t.Context(), headRoots: &pb.HeadRoots{LakeHome: head}, assign: &pb.AssignResp{BlobAddress: server.URL}, blobClient: server.Client(), preMissing: []string{path}}
	j.verifyExisting = map[string]bool{path: true}
	if err := j.reuseInputs(); err == nil || errors.Is(err, errInputIdentity) || j.inputDescriptors[path].SHA256 != cacheTestDigest("right") || len(j.preMissing) != 1 {
		t.Fatalf("missing verified fallback %v", err)
	}
	j.preMissing = []string{filepath.Join(head, "missing.ir")}
	j.verifyExisting[j.preMissing[0]] = true
	if err := j.reuseInputs(); !errors.Is(err, errInputIdentity) {
		t.Fatalf("expected fatal digest failure, got %v", err)
	}
}
