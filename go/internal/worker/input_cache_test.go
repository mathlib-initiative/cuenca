package worker

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/attemptid"
	"github.com/mathlib-initiative/cuenca/go/internal/closure"
	"github.com/mathlib-initiative/cuenca/go/internal/inputcache"
	"github.com/mathlib-initiative/cuenca/go/internal/missing"
	"github.com/mathlib-initiative/cuenca/go/internal/zstdpool"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

const cacheTestHeadLake = "/head/.lake"

func testInputIdentity(path, contents string) inputcache.Descriptor {
	return inputcache.Descriptor{Path: path, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(contents))), Size: int64(len(contents))}
}

func testWorkerInputCache(t *testing.T) *inputcache.Store {
	t.Helper()
	store, err := inputcache.Open(t.TempDir(), inputcache.Limits{MaxBytes: 4096, MaxEntries: 16})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func inputCacheWorker(t *testing.T, id string, store *inputcache.Store) *Server {
	t.Helper()
	s := attemptWorker(t, id)
	// Keep the real build and file handlers while avoiding the Linux
	// sandbox prerequisites of the production worker startup path.
	s.inputCache = store
	return s
}

func cacheTestHTTP(t *testing.T, s *Server, method, path string, body io.Reader, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, body).WithContext(t.Context())
	req.Header.Set(attemptid.Header, s.cfg.AttemptID)
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	response := httptest.NewRecorder()
	s.BlobMux().ServeHTTP(response, req)
	return response
}

func cacheTestPut(t *testing.T, s *Server, d inputcache.Descriptor, contents string, compressed bool) *httptest.ResponseRecorder {
	t.Helper()
	headers := map[string]string{inputcache.DigestHeader: d.SHA256, inputcache.SizeHeader: strconv.FormatInt(d.Size, 10)}
	var body io.Reader = strings.NewReader(contents)
	if compressed {
		var buffer bytes.Buffer
		encoder := zstdpool.GetEncoder(&buffer)
		if _, err := io.WriteString(encoder, contents); err != nil {
			t.Fatal(err)
		}
		if err := zstdpool.PutEncoder(encoder); err != nil {
			t.Fatal(err)
		}
		body = &buffer
		headers["Content-Encoding"] = "zstd"
	}
	return cacheTestHTTP(t, s, http.MethodPut, "/artifact/"+d.Path, body, headers)
}

func cacheTestLookup(t *testing.T, s *Server, d inputcache.Descriptor) *httptest.ResponseRecorder {
	t.Helper()
	data, err := json.Marshal(inputcache.LookupRequest{Inputs: []inputcache.Descriptor{d}, VerifyWorkspace: true})
	if err != nil {
		t.Fatal(err)
	}
	return cacheTestHTTP(t, s, http.MethodPost, "/input-cache", bytes.NewReader(data), nil)
}

func cacheTestAssertLookup(t *testing.T, s *Server, d inputcache.Descriptor, hits []string, size int64) {
	t.Helper()
	response := cacheTestLookup(t, s, d)
	var result inputcache.LookupResponse
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &result) != nil ||
		result.Version != inputcache.Version || !slices.Equal(result.Hits, hits) || result.Bytes != size {
		t.Fatalf("lookup: status=%d body=%s", response.Code, response.Body)
	}
}

func cacheTestAssertPrecheck(t *testing.T, s *Server, path string, wantMissing bool, version uint32) {
	t.Helper()
	node := []byte(`{"schema":1,"imports":[]}`)
	if err := os.WriteFile(filepath.Join(s.cfg.LakeDir, "node.json"), node, 0600); err != nil {
		t.Fatal(err)
	}
	res, err := s.Precheck(t.Context(), &pb.PrecheckReq{
		HeadRoots: &pb.HeadRoots{AttemptId: s.cfg.AttemptID, LakeHome: cacheTestHeadLake},
		Closure:   cacheTestHeadLake + "/node.json", ClosureDigest: closure.Digest(node),
		InventoryVersion: missing.VerifiedVersion, Paths: []string{cacheTestHeadLake + "/" + path},
	})
	if err != nil {
		t.Fatal(err)
	}
	actual, err := missing.Decode(res.PackedMissing)
	var expected []string
	if wantMissing {
		expected = []string{cacheTestHeadLake + "/" + path}
	}
	if err != nil || res.InputCacheVersion != version || !slices.Equal(actual, expected) {
		t.Fatalf("verified precheck: %v %v", res, err)
	}

}

func cacheTestContents(t *testing.T, path, expected string) {
	t.Helper()
	if data, err := os.ReadFile(path); err != nil || string(data) != expected {
		t.Fatalf("contents of %s: %q (%v), want %q", path, data, err, expected)
	}
}

func TestInputCacheWorkerReusesVerifiedParentAfterProducedJournal(t *testing.T) {
	store := testWorkerInputCache(t)
	d := testInputIdentity("Parent.olean", "fresh-parent")
	first := inputCacheWorker(t, "input-cache-first", store)
	if response := cacheTestPut(t, first, d, "fresh-parent", false); response.Code != http.StatusNoContent || first.inputCacheStores.Load() != 1 {
		t.Fatalf("warm cache: status=%d body=%s", response.Code, response.Body)
	}
	second := inputCacheWorker(t, "input-cache-second", store)
	dst := filepath.Join(second.cfg.LakeDir, d.Path)
	if err := os.WriteFile(dst, []byte("stale-parent"), 0600); err != nil {
		t.Fatal(err)
	}
	cacheTestAssertPrecheck(t, second, d.Path, true, inputcache.Version)
	cacheTestAssertLookup(t, second, d, []string{d.Path}, d.Size)
	cacheTestContents(t, dst, "fresh-parent")
	cacheTestAssertPrecheck(t, second, d.Path, false, inputcache.Version)
	if second.inputCacheHits.Load() != 1 || second.inputCacheHitBytes.Load() != d.Size || second.bytesUploadedIn.Load() != 0 {
		t.Fatal("cache restore was not recorded as a hit without network input bytes")
	}
}

func TestInputCacheWorkerRejectsOldIdentityAtSamePath(t *testing.T) {
	store := testWorkerInputCache(t)
	old := testInputIdentity("Module.olean", "compiled-one")
	first := inputCacheWorker(t, "input-cache-old", store)
	if response := cacheTestPut(t, first, old, "compiled-one", false); response.Code != http.StatusNoContent {
		t.Fatalf("warm cache: status=%d body=%s", response.Code, response.Body)
	}
	current := testInputIdentity(old.Path, "compiled-two")
	second := inputCacheWorker(t, "input-cache-new", store)
	dst := filepath.Join(second.cfg.LakeDir, current.Path)
	if err := os.WriteFile(dst, []byte("restored-old"), 0600); err != nil {
		t.Fatal(err)
	}
	cacheTestAssertLookup(t, second, current, nil, 0)
	for _, compressed := range []bool{false, true} {
		if response := cacheTestPut(t, second, current, "compiled-one", compressed); response.Code/100 == 2 {
			t.Fatalf("accepted wrong same-size input (zstd=%t)", compressed)
		}
		cacheTestContents(t, dst, "restored-old")
		cacheTestAssertPrecheck(t, second, current.Path, true, inputcache.Version)
	}
	cacheTestAssertLookup(t, second, current, nil, 0)
	if response := cacheTestPut(t, second, current, "compiled-two", true); response.Code != http.StatusNoContent {
		t.Fatalf("verified PUT: status=%d body=%s", response.Code, response.Body)
	}
	cacheTestContents(t, dst, "compiled-two")
	cacheTestAssertPrecheck(t, second, current.Path, false, inputcache.Version)
}

func cacheTestPeerFetch(t *testing.T, s *Server, d inputcache.Descriptor, contents string) *pb.PeerFetchResp {
	t.Helper()
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/artifact/"+d.Path || r.Header.Get(attemptid.Header) != s.cfg.AttemptID {
			t.Errorf("unexpected peer request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, contents)
	}))
	defer peer.Close()
	s.httpClient = peer.Client()
	response, err := s.PeerFetch(t.Context(), &pb.PeerFetchReq{
		HeadRoots: &pb.HeadRoots{AttemptId: s.cfg.AttemptID, LakeHome: cacheTestHeadLake},
		Items:     []*pb.PeerFetchItem{{HeadPath: cacheTestHeadLake + "/" + d.Path, PeerBlobUrl: peer.URL, Sha256: d.SHA256, Size: d.Size}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestInputCacheWorkerRejectsWrongPeerAndAcceptsHeadFill(t *testing.T) {
	s := inputCacheWorker(t, "input-cache-peer", testWorkerInputCache(t))
	d := testInputIdentity("Peer.olean", "correct")
	response := cacheTestPeerFetch(t, s, d, "invalid")
	if response.Fetched != 0 || response.Bytes != 0 || len(response.Failed) != 1 || response.Failed[0].Path != cacheTestHeadLake+"/"+d.Path {
		t.Fatalf("peer did not report an identity mismatch: %v", response)
	}
	if _, err := os.Stat(filepath.Join(s.cfg.LakeDir, d.Path)); !os.IsNotExist(err) {
		t.Fatalf("mismatched peer transfer published a file: %v", err)
	}
	cacheTestAssertPrecheck(t, s, d.Path, true, inputcache.Version)
	cacheTestAssertLookup(t, s, d, nil, 0)
	if put := cacheTestPut(t, s, d, "correct", false); put.Code != http.StatusNoContent {
		t.Fatalf("verified head fill: status=%d body=%s", put.Code, put.Body)
	}
	cacheTestContents(t, filepath.Join(s.cfg.LakeDir, d.Path), "correct")
	cacheTestAssertPrecheck(t, s, d.Path, false, inputcache.Version)
}

func TestInputCacheWorkerRejectsEscapingParents(t *testing.T) {
	s := inputCacheWorker(t, "input-cache-containment", testWorkerInputCache(t))
	d := testInputIdentity("Module.olean", "verified")
	if response := cacheTestPut(t, s, d, "verified", false); response.Code != http.StatusNoContent {
		t.Fatalf("warm cache: status=%d body=%s", response.Code, response.Body)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(s.cfg.LakeDir, "escape")); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(outside, d.Path)
	if err := os.WriteFile(sentinel, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	d.Path = "escape/Module.olean"
	cacheTestAssertLookup(t, s, d, nil, 0)
	if response := cacheTestPut(t, s, d, "verified", false); response.Code/100 == 2 {
		t.Fatal("verified PUT escaped the Lake directory")
	}
	if response := cacheTestPeerFetch(t, s, d, "verified"); response.Fetched != 0 || len(response.Failed) != 1 {
		t.Fatalf("verified peer fetch escaped the Lake directory: %v", response)
	}
	d.Path = "escape/new/Module.olean"
	if response := cacheTestPut(t, s, d, "verified", false); response.Code/100 == 2 {
		t.Fatal("verified PUT created a destination outside the Lake directory")
	}
	if _, err := os.Stat(filepath.Join(outside, "new")); !os.IsNotExist(err) {
		t.Fatalf("verified PUT created a parent outside the Lake directory: %v", err)
	}
	cacheTestContents(t, sentinel, "outside")
}

func TestInputCacheWorkerBatchKeepsRequestOrder(t *testing.T) {
	store, err := inputcache.Open(t.TempDir(), inputcache.Limits{MaxBytes: 1 << 20, MaxEntries: 256})
	if err != nil {
		t.Fatal(err)
	}
	first := inputCacheWorker(t, "input-cache-batch-warm", store)
	second := inputCacheWorker(t, "input-cache-batch", store)
	var request inputcache.LookupRequest
	var hits []string
	var hitBytes int64
	for i := range 4 * inputCacheRestoreConcurrency {
		contents := strings.Repeat(strconv.Itoa(i), i+1)
		d := testInputIdentity(fmt.Sprintf("Batch/D%d/M%02d.olean", i%3, i), contents)
		if i%2 == 0 {
			if response := cacheTestPut(t, first, d, contents, false); response.Code != http.StatusNoContent {
				t.Fatalf("warm cache: status=%d body=%s", response.Code, response.Body)
			}
			hits = append(hits, d.Path)
			hitBytes += d.Size
		}
		request.Inputs = append(request.Inputs, d)
	}
	data, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	response := cacheTestHTTP(t, second, http.MethodPost, "/input-cache", bytes.NewReader(data), nil)
	var result inputcache.LookupResponse
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &result) != nil ||
		!slices.Equal(result.Hits, hits) || result.Bytes != hitBytes {
		t.Fatalf("batch lookup: status=%d body=%s, want hits %v", response.Code, response.Body, hits)
	}
	for i, d := range request.Inputs {
		dst := filepath.Join(second.cfg.LakeDir, d.Path)
		if i%2 == 0 {
			cacheTestContents(t, dst, strings.Repeat(strconv.Itoa(i), i+1))
		} else if _, err := os.Stat(dst); !os.IsNotExist(err) {
			t.Fatalf("miss %s published a file: %v", d.Path, err)
		}
	}
	if second.inputCacheHits.Load() != int64(len(hits)) || second.inputCacheHitBytes.Load() != hitBytes {
		t.Fatal("batch hits were not counted")
	}
}

func TestInputCacheWorkerDoesNotAdvertiseDisabledCache(t *testing.T) {
	s := inputCacheWorker(t, "input-cache-disabled", nil)
	d := testInputIdentity("Optional.olean", "complete")
	cacheTestAssertPrecheck(t, s, d.Path, true, 0)
	// Workspace verification remains available without a persistent cache.
	if response := cacheTestLookup(t, s, d); response.Code != http.StatusOK || !bytes.Contains(response.Body.Bytes(), []byte(`"hits":[]`)) {
		t.Fatalf("disabled cache lookup: status=%d body=%s", response.Code, response.Body)
	}
	if response := cacheTestPut(t, s, d, "complete", false); response.Code != http.StatusNoContent || s.inputCacheStores.Load() != 0 {
		t.Fatalf("verified transfer with disabled cache: status=%d body=%s", response.Code, response.Body)
	}
	cacheTestContents(t, filepath.Join(s.cfg.LakeDir, d.Path), "complete")
}
