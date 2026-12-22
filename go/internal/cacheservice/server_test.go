package cacheservice

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/cacheoutbox"
	"github.com/mathlib-initiative/cuenca/go/internal/controller"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
)

// headerRole gives the role in the Test-Role header. A test that calls the
// export handler directly, without TLS, sets it in place of a certificate.
func headerRole(r *http.Request) string { return r.Header.Get("Test-Role") }

func serve(t *testing.T, h http.Handler, method, target, remote, role, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.RemoteAddr = remote + ":40000"
	if role != "" {
		r.Header.Set("Test-Role", role)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestGatewayRedirectsOnlyVerifiedObjectsOnThePrivateNetwork(t *testing.T) {
	f, _ := published(t)
	f.once()
	h, err := f.service.Handler()
	if err != nil {
		t.Fatal(err)
	}
	known := "/artifacts/owner/repo/00000000000000a2.art"
	if w := serve(t, h, "GET", known, "192.0.2.1", "", ""); w.Code != http.StatusForbidden {
		t.Fatalf("outside the CIDR: %d", w.Code)
	}
	w := serve(t, h, "GET", known, "10.79.0.20", "", "")
	if w.Code != http.StatusFound || !strings.Contains(w.Header().Get("Location"), "/cache-bucket/artifacts/owner/repo/00000000000000a2.art") ||
		w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("known object: %d %v", w.Code, w.Header())
	}
	for _, path := range []string{"/artifacts/owner/repo/00000000000000ff.art", "/artifacts/other/repo/00000000000000a2.art", "/artifacts/owner/repo/zz.art"} {
		if w := serve(t, h, "GET", path, "10.79.0.20", "", ""); w.Code != http.StatusNotFound {
			t.Fatalf("%s: %d", path, w.Code)
		}
	}
}

func TestExportAnswersOnlyThePublishedRequest(t *testing.T) {
	f, job := published(t)
	f.once()
	h := f.service.ExportHandler(headerRole)
	token := servicetls.RoleController
	accepted := f.acks("published")[0].AcceptedMapSHA256
	base := "/v1/publications/" + job.Attempt
	query := "?request_id=req1&accepted_map_sha256=" + accepted
	for _, role := range []string{servicetls.RoleCache, servicetls.RoleObserver, servicetls.RoleAdmin, ""} {
		if w := serve(t, h, "GET", base+query, "127.0.0.1", role, ""); w.Code != http.StatusForbidden {
			t.Fatalf("role %q: %d", role, w.Code)
		}
	}
	// Only a loopback caller reaches the export API.
	if w := serve(t, h, "GET", base+query, "10.79.0.10", token, ""); w.Code != http.StatusForbidden {
		t.Fatalf("a caller of the private network: %d", w.Code)
	}
	// The read gateway serves no export route.
	gateway, _ := f.service.Handler()
	if w := serve(t, gateway, "GET", base+query, "10.79.0.10", token, ""); w.Code != http.StatusNotFound {
		t.Fatalf("the gateway served an export: %d", w.Code)
	}
	if w := serve(t, h, "GET", base+"?request_id=req1&accepted_map_sha256="+strings.Repeat("0", 64), "127.0.0.1", token, ""); w.Code != http.StatusNotFound {
		t.Fatalf("another accepted map: %d", w.Code)
	}
	w := serve(t, h, "GET", base+query, "127.0.0.1", token, "")
	var metadata map[string]any
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &metadata) != nil || metadata["accepted_map_sha256"] != accepted ||
		metadata["private_cache_only"] != true || metadata["artifact_count"] != float64(3) || metadata["request_id"] != "req1" {
		t.Fatalf("metadata %d %s", w.Code, w.Body)
	}
	if w := serve(t, h, "GET", base+"/map"+query, "127.0.0.1", token, ""); w.Code != http.StatusOK || digest(w.Body.Bytes()) != accepted {
		t.Fatalf("map %d", w.Code)
	}
	w = serve(t, h, "POST", base+"/read"+query, "127.0.0.1", token, `{"artifacts":["00000000000000a3.olean","00000000000000a1.ltar"]}`)
	var reads struct {
		Artifacts []map[string]any `json:"artifacts"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &reads) != nil || len(reads.Artifacts) != 2 ||
		reads.Artifacts[0]["lake_hash"] != "00000000000000a3" || reads.Artifacts[0]["method"] != "GET" || reads.Artifacts[0]["expires_in"] != float64(300) {
		t.Fatalf("reads %d %s", w.Code, w.Body)
	}
	for _, body := range []string{`{"artifacts":["00000000000000ff.ltar"]}`, `{"artifacts":[]}`, `{"artifacts":["../x"]}`} {
		if w := serve(t, h, "POST", base+"/read"+query, "127.0.0.1", token, body); w.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d", body, w.Code)
		}
	}
}

func TestEarlyUploadsUseOutboxesAndSkipKnownHints(t *testing.T) {
	f := newFixture(t, Project{Store: "public", Scope: "owner/repo", RevisionMaps: true}, mapOf(t))
	known, fresh, late := []byte("known pack"), []byte("fresh pack"), []byte("not yet in place")
	f.service.ledgers["rh"].Record([]Entry{artifactOf("00000000000000a1.ltar", known).entry()})
	f.hosts.outboxes["w1"] = map[string][]byte{"00000000000000a2": fresh, "00000000000000a3": late}
	f.hosts.upper["00000000000000a2.ltar"] = fresh
	f.hosts.hints = []cacheoutbox.Hint{{Hash: "00000000000000a1", Bytes: 10, Next: 1}, {Hash: "00000000000000a2", Bytes: 10, Next: 2},
		{Hash: "00000000000000a3", Bytes: 16, Next: 3}}
	f.controller.uploads = []controller.CacheUpload{{RequestID: "req1", Project: "rh", Toolchain: "leanprover/lean4:v4.37.0-rc1", Attempt: "req1-a1",
		Machine: "head", Workers: []string{"w1"}, CacheKey: environment, ToolchainSHA256: strings.Repeat("d", 64)}}
	f.once()
	if f.hosts.count("described") != 2 {
		t.Fatalf("a known hint is described: %d", f.hosts.count("described"))
	}
	if _, ok := f.service.ledgers["rh"].Lookup("00000000000000a2"); !ok {
		t.Fatal("the described pack is uploaded early")
	}
	object, err := f.store.Head(t.Context(), "artifacts/owner/repo/00000000000000a2.art")
	if err != nil || object.CacheControl != "public, max-age=31536000, immutable" {
		t.Fatalf("early upload did not use the public project store: %+v %v", object, err)
	}
	if f.hosts.count("store-upload") != 0 {
		t.Fatal("early uploads never read the head's live files")
	}
	// The missing entry holds the cursor; once present it is uploaded.
	f.hosts.upper["00000000000000a3.ltar"] = late
	f.once()
	f.once()
	if _, ok := f.service.ledgers["rh"].Lookup("00000000000000a3"); !ok {
		t.Fatal("the late pack is uploaded on a later pass")
	}
	// A finalization always goes first: no early batch in that pass.
	hints := f.hosts.count("hints")
	f.job("req9", mapOf(t), false, "")
	f.once()
	if f.hosts.count("hints") != hints {
		t.Fatal("an early batch ran while a finalization waited")
	}
}

func TestAnOpenExportSurvivesJournalRemovalWithoutBlockingIt(t *testing.T) {
	f, job := published(t)
	f.once()
	accepted := f.acks("published")[0].AcceptedMapSHA256
	f.service.journalMu.RLock()
	j, err := f.service.openExport(job.Attempt, job.RequestID, accepted)
	f.service.journalMu.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	defer j.accepted.Close()
	// Removal takes the write lock; it must not wait for the open export.
	f.service.remove(f.service.journal(job.Attempt))
	w := httptest.NewRecorder()
	f.service.exportMap(w, nil, j)
	if digest(w.Body.Bytes()) != accepted {
		t.Fatal("the open accepted map is not served after removal")
	}
}

func TestStaleArchiveBlocksEarlyAndFinalPublication(t *testing.T) {
	f, job := published(t)
	changed := f.service.config.Toolchains[job.Toolchain]
	changed.SHA256 = strings.Repeat("f", 64)
	f.service.config.Toolchains[job.Toolchain] = changed
	f.controller.uploads = []controller.CacheUpload{{RequestID: job.RequestID, Project: job.Project, Toolchain: job.Toolchain, Attempt: job.Attempt, Machine: job.Machine, Workers: job.Workers, CacheKey: job.CacheKey, ToolchainSHA256: job.ToolchainSHA256}}
	f.once()
	if len(f.acks("published")) != 0 || f.hosts.count("described") != 0 || f.store.Calls["presign-put"] != 0 {
		t.Fatal("stale archive reached uploads")
	}
}
