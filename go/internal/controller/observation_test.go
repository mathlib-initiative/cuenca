package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
)

func observationKeys(v any) []string {
	m, _ := v.(map[string]any)
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// The observer tests may keep a controller observation answer here. A strict
// decode keeps its field names and types those of ObservedRequests.
var observationFixture = filepath.Join("..", "..", "..", "deploy", "tests", "testdata", "controller-observation.json")

func TestObservationFixtureIsAnObservedAnswer(t *testing.T) {
	data, err := os.ReadFile(observationFixture)
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("no controller observation fixture")
	}
	if err != nil {
		t.Fatal(err)
	}
	var answer ObservedRequests
	if err := strictDecode(data, &answer); err != nil || answer.Version != ObservationVersion {
		t.Fatalf("the fixture is not a controller observation answer: %v", err)
	}
	input, err := os.ReadFile(observerFixture)
	if err != nil {
		t.Fatal(err)
	}
	var record Record
	if err := strictDecode(input, &record); err != nil {
		t.Fatal(err)
	}
	expected := ObservedRequests{Version: ObservationVersion, Requests: []ObservedRecord{observeRecord(record)}}
	if !reflect.DeepEqual(answer, expected) {
		got, _ := json.Marshal(answer)
		want, _ := json.Marshal(expected)
		t.Fatalf("observation fixture differs from owner projection:\n got %s\nwant %s", got, want)
	}
}

func TestObservedResultKeepsUnknownAsNull(t *testing.T) {
	for _, c := range []struct{ raw, want string }{
		// Explicit zero and false stay.
		{`{"state":"succeeded","remote_jobs":0,"cleanup":false}`, `{"state":"succeeded","remote_jobs":0,"cleanup":false,"template":"","template_miss":""}`},
		{`{"state":"building","remote_jobs":12,"cleanup":true}`, `{"state":"building","remote_jobs":12,"cleanup":true,"template":"","template_miss":""}`},
		// The template is an attempt name and the miss a fixed reason, never free text.
		{`{"template":"build-1-a1"}`, `{"state":"","remote_jobs":null,"cleanup":null,"template":"build-1-a1","template_miss":""}`},
		{`{"template_miss":"no_match"}`, `{"state":"","remote_jobs":null,"cleanup":null,"template":"","template_miss":"no_match"}`},
		{`{"template":"SECRET text","template_miss":"SECRET text"}`, `{"state":"","remote_jobs":null,"cleanup":null,"template":"","template_miss":""}`},
		{`{"template":7,"template_miss":null}`, `{"state":"","remote_jobs":null,"cleanup":null,"template":"","template_miss":""}`},
		// Null, absent and malformed values are unknown, never 0 or false.
		{`{"state":null,"remote_jobs":null,"cleanup":null}`, `{"state":"","remote_jobs":null,"cleanup":null,"template":"","template_miss":""}`},
		{`{}`, `{"state":"","remote_jobs":null,"cleanup":null,"template":"","template_miss":""}`},
		{`{"state":7,"remote_jobs":"3","cleanup":"true"}`, `{"state":"","remote_jobs":null,"cleanup":null,"template":"","template_miss":""}`},
		{`{"remote_jobs":-1}`, `{"state":"","remote_jobs":null,"cleanup":null,"template":"","template_miss":""}`},
		{`{"remote_jobs":1.5,"cleanup":0}`, `{"state":"","remote_jobs":null,"cleanup":null,"template":"","template_miss":""}`},
		// A state outside the build's fixed states is empty, not free text.
		{`{"state":"SECRET failure text"}`, `{"state":"","remote_jobs":null,"cleanup":null,"template":"","template_miss":""}`},
		{`{"state":"Failed"}`, `{"state":"","remote_jobs":null,"cleanup":null,"template":"","template_miss":""}`},
	} {
		b, err := json.Marshal(observedResult(json.RawMessage(c.raw)))
		if err != nil || string(b) != c.want {
			t.Errorf("%s: got %s, want %s (%v)", c.raw, b, c.want, err)
		}
	}
	for _, raw := range []string{"", "null", "[]", `"text"`, "{"} {
		if got := observedResult(json.RawMessage(raw)); got != nil {
			t.Errorf("%q: %+v", raw, got)
		}
	}
}

func TestObservedHostsNameParticipantsAndDropTheRest(t *testing.T) {
	entry := func(participant string, jobs int) string {
		return fmt.Sprintf(`{"participant":%q,"jobs":%d,"bytes_from_head":1,"bytes_from_peers":2,"bytes_to_head":3,"transfer_ms":4,"run_ms":5}`, participant, jobs)
	}
	workers := []string{"w1", "w2"}
	raw := `{"hosts":[` + strings.Join([]string{entry("worker-2", 7), entry("head", 1), entry("worker-02", 9), entry("worker-3", 9)}, ",") + `]}`
	got := observedHosts(json.RawMessage(raw), "h", workers)
	want := []ObservedHost{{Name: "w2", Jobs: 7, BytesFromHead: 1, BytesFromPeers: 2, BytesToHead: 3, TransferMS: 4, RunMS: 5},
		{Name: "h", Jobs: 1, BytesFromHead: 1, BytesFromPeers: 2, BytesToHead: 3, TransferMS: 4, RunMS: 5}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for _, raw := range []string{
		// A negative, missing or fractional count, a free-text participant, a repeated host.
		`{"hosts":[{"participant":"head","jobs":-1,"bytes_from_head":0,"bytes_from_peers":0,"bytes_to_head":0,"transfer_ms":0,"run_ms":0}]}`,
		`{"hosts":[{"participant":"head","jobs":1}]}`,
		`{"hosts":[{"participant":"head","jobs":1.5,"bytes_from_head":0,"bytes_from_peers":0,"bytes_to_head":0,"transfer_ms":0,"run_ms":0}]}`,
		`{"hosts":[` + entry("SECRET text", 1) + `]}`,
		`{"hosts":[null,7,"x"]}`,
	} {
		if got := observedHosts(json.RawMessage(raw), "h", workers); len(got) != 0 {
			t.Errorf("%s: %+v", raw, got)
		}
	}
	if got := observedHosts(json.RawMessage(`{"hosts":[`+entry("head", 1)+","+entry("head", 2)+`]}`), "h", workers); len(got) != 1 || got[0].Jobs != 1 {
		t.Errorf("repeated host: %+v", got)
	}
	// Not a list, too long, or no result: unknown.
	long := `{"hosts":[` + strings.Repeat(entry("head", 1)+",", 4) + entry("head", 1) + `]}`
	for _, raw := range []string{"", "{}", `{"hosts":null}`, `{"hosts":{}}`, long} {
		if got := observedHosts(json.RawMessage(raw), "h", workers); got != nil {
			t.Errorf("%q: %+v", raw, got)
		}
	}
}

func TestObserverPrincipalHoldsNoOtherAuthority(t *testing.T) {
	h := start(t, config(), machine("m1", envA))
	// Another internal principal reads nothing through the observation calls.
	h.submit(h.request("r1"))
	if got := h.c.ObserveRequests(internalAgent(), []string{"r1"}); len(got.Requests) != 0 {
		t.Fatal("a client read the observation view")
	}
	if _, err := h.c.ObservedLog(internalAgent(), "r1", 1); err == nil {
		t.Fatal("a client read the observation log")
	}
}

func TestControllerObservationRoutes(t *testing.T) {
	cfg := config()
	cfg.Projects["flt"] = cfg.Projects["tauceti"]
	m1 := machine("m1", envA)
	h := start(t, cfg, m1)
	asObserver, asPublisher := servicetls.RoleObserver, servicetls.RoleCache
	observer := Principal{Name: "observer", Observer: true, Projects: []string{"tauceti"}}
	// The controller's server limit: 100 IDs of the longest form must fit.
	private := servePrivate(t, h, &observer, func(server *http.Server) { server.MaxHeaderBytes = 8192 })
	call := func(role, method, path string) (int, string, http.Header) {
		t.Helper()
		return private.call(role, method, path, nil)
	}

	h.submit(h.request("r1"))
	other := h.request("r2")
	other.Project = "flt"
	if _, _, err := h.c.Submit(caller("f", "flt"), other); err != nil {
		t.Fatal(err)
	}
	h.step()
	m1.end("r1-a1", "failed", "build", "")
	h.step()
	// Plant every kind of private text in the record.
	record, err := h.store.Load("r1")
	if err != nil || len(record.Attempts) != 1 {
		t.Fatal(record, err)
	}
	record.Error = "SECRET-RECORD-ERROR"
	record.Cache = &CacheFinalization{State: "failed", Error: "SECRET-CACHE-ERROR", OutputsSHA256: "SECRET-OUTPUTS", ProfileSHA256: "SECRET-PROFILE",
		CacheKey: "SECRET-ENVIRONMENT", Toolchain: "SECRET-TOOLCHAIN", Attempt: "r1-a1", Machine: "m1", Result: json.RawMessage(`{"error":"SECRET-CACHE-RESULT"}`), ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
	}
	a := &record.Attempts[0]
	a.CachePreparationError = "SECRET-PREPARATION"
	a.Error = "SECRET-ATTEMPT-ERROR"
	a.Workers = []string{"m2"}
	a.WorkerSlotsByHost = map[string]int{"m2": 4}
	a.Result = json.RawMessage(`{"state":"failed","remote_jobs":3,"cleanup":true,"error":"SECRET-RESULT-ERROR","worker_hosts":["http://SECRET-HOST:1"],"handles":["SECRET-HANDLE"],"cleanup_error":"SECRET-CLEANUP"}`)
	a.CleanupReconciliation = &CleanupReconciliation{Attempt: "r1-a1", ResultSHA256: "SECRET-RESULT-DIGEST", HeadHandle: "SECRET-HEAD-HANDLE", Workers: []string{"SECRET-WORKER"}, VerifiedAt: h.now}
	if err := h.store.Save(record); err != nil {
		t.Fatal(err)
	}

	// The observer reaches no ordinary route.
	for _, route := range [][2]string{
		{"GET", "/v1/requests/r1"}, {"GET", "/v1/cache-finalizations"}, {"GET", "/v1/cache-uploads"}, {"GET", "/v1/requests/r1/cache/outputs"},
		{"POST", "/v1/requests/r1/cache/ack"}, {"GET", "/v1/status"},
	} {
		if code, _, _ := call(asObserver, route[0], route[1]); code != http.StatusForbidden {
			t.Errorf("observer on %s %s: %d", route[0], route[1], code)
		}
	}
	// Other principals reach no observation route; an unknown certificate,
	// or none, gets no connection.
	for _, path := range []string{"/v1/observation/requests?ids=r1", "/v1/observation/requests/r1/attempts/1/log"} {
		if code, _, _ := call(asPublisher, "GET", path); code != http.StatusForbidden {
			t.Errorf("the cache publisher on %s: %d", path, code)
		}
		for _, role := range []string{"", "unknown"} {
			if code, _, _ := call(role, "GET", path); code != -1 {
				t.Errorf("role %q on %s: %d", role, path, code)
			}
		}
	}

	// The batch keeps the caller's order, and omits unknown and out-of-scope
	// requests alike.
	code, text, _ := call(asObserver, "GET", "/v1/observation/requests?ids=absent,r2,r1,BAD")
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, text)
	}
	// Targets, commit and toolchain are part of the view; the principal and
	// cache key are not.
	for _, secret := range []string{"SECRET", "agent", envA, "build error"} {
		if strings.Contains(text, secret) {
			t.Fatalf("observation leaks %q: %s", secret, text)
		}
	}
	var view map[string]any
	if err := json.Unmarshal([]byte(text), &view); err != nil {
		t.Fatal(err)
	}
	if got := observationKeys(view); !slices.Equal(got, []string{"requests", "version"}) || view["version"] != float64(ObservationVersion) {
		t.Fatalf("%v", view)
	}
	requests := view["requests"].([]any)
	if len(requests) != 1 {
		t.Fatalf("batch: %s", text)
	}
	r := requests[0].(map[string]any)
	if got := observationKeys(r); !slices.Equal(got, []string{"attempts", "blocked_reason", "cache", "cancel_requested", "code", "ended", "failure", "preparation", "problem",
		"reason", "request", "retryable", "sequence", "state", "submitted", "toolchain"}) {
		t.Fatalf("record keys %v", got)
	}
	if got := observationKeys(r["request"]); !slices.Equal(got, []string{"commit", "patch", "project", "request_id", "source_sha256", "standalone_commit", "targets"}) {
		t.Fatalf("request keys %v", got)
	}
	if r["problem"] != true || r["state"] != StateFailed || r["failure"] != "build" || r["request"].(map[string]any)["source_sha256"] != record.SourceSHA256 {
		t.Fatalf("record %v", r)
	}
	if cache := r["cache"].(map[string]any); !slices.Equal(observationKeys(cache), []string{"problem", "state"}) || cache["problem"] != true || cache["state"] != "failed" {
		t.Fatalf("cache %v", cache)
	}
	attempt := r["attempts"].([]any)[0].(map[string]any)
	if got := observationKeys(attempt); !slices.Equal(got, []string{"cache_preparation_pending", "cache_preparation_problem", "cache_publication_deadline",
		"cache_publication_deferred_at", "cleanup_deferred_workers", "cleanup_reconciliation", "confirmed", "ended", "failure", "head_recovery_required",
		"head_worker_slots", "hosts", "late_workers", "machine", "name", "native_cache", "outcome", "placed", "publish", "reason", "result", "seen", "started",
		"worker_slots", "worker_slots_by_host", "workers"}) {
		t.Fatalf("attempt keys %v", got)
	}
	if attempt["cache_preparation_problem"] != true || attempt["machine"] != "m1" || attempt["cache_publication_deadline"] != nil ||
		fmt.Sprint(attempt["workers"]) != "[m2]" || fmt.Sprint(attempt["cleanup_deferred_workers"]) != "[]" {
		t.Fatalf("attempt %v", attempt)
	}
	if result := attempt["result"].(map[string]any); !slices.Equal(observationKeys(result), []string{"cleanup", "remote_jobs", "state", "template", "template_miss"}) ||
		result["state"] != "failed" || result["remote_jobs"] != float64(3) || result["cleanup"] != true {
		t.Fatalf("result %v", result)
	}
	if cleanup := attempt["cleanup_reconciliation"].(map[string]any); !slices.Equal(observationKeys(cleanup), []string{"attempt", "verified_at"}) || cleanup["attempt"] != "r1-a1" {
		t.Fatalf("cleanup %v", cleanup)
	}

	// Batch bounds.
	long := func(i int) string { return fmt.Sprintf("r%053d", i) }
	var hundred []string
	for i := range MaxObservedRequests {
		hundred = append(hundred, long(i))
	}
	if code, text, _ := call(asObserver, "GET", "/v1/observation/requests?ids="+strings.Join(hundred, ",")); code != http.StatusOK || !strings.Contains(text, `"requests":[]`) {
		t.Fatalf("100 IDs: %d %s", code, text)
	}
	for _, query := range []string{"", "?ids=", "?ids=r1,", "?ids=r1,r1", "?ids=r1&ids=r2", "?ids=" + strings.Join(append(hundred, "r1"), ",")} {
		if code, _, _ := call(asObserver, "GET", "/v1/observation/requests"+query); code != http.StatusBadRequest {
			t.Errorf("%q: %d", query[:min(len(query), 20)], code)
		}
	}

	// The stored build log, with the tail convention of the hosts.
	code, text, header := call(asObserver, "GET", "/v1/observation/requests/r1/attempts/1/log?tail=5")
	if code != http.StatusOK || text != "1-a1\n" || header.Get("Content-Length") != "5" || header.Get("Cuenca-Log-Truncated") != "true" {
		t.Fatalf("tail: %d %q %v", code, text, header)
	}
	code, text, header = call(asObserver, "GET", "/v1/observation/requests/r1/attempts/1/log")
	if code != http.StatusOK || text != "log of r1-a1\n" || header.Get("Cuenca-Log-Truncated") != "false" {
		t.Fatalf("whole log: %d %q %v", code, text, header)
	}
	for _, path := range []string{"/v1/observation/requests/r1/attempts/2/log", "/v1/observation/requests/r1/attempts/0/log",
		"/v1/observation/requests/r1/attempts/x/log", "/v1/observation/requests/r2/attempts/1/log", "/v1/observation/requests/absent/attempts/1/log"} {
		if code, text, _ := call(asObserver, "GET", path); code != http.StatusNotFound || text != "not found\n" {
			t.Errorf("%s: %d %q", path, code, text)
		}
	}
	if code, _, _ := call(asObserver, "GET", "/v1/observation/requests/r1/attempts/1/log?tail=0"); code != http.StatusBadRequest {
		t.Errorf("tail=0: %d", code)
	}
	// The publisher reads the record; the newest-first listing serves the
	// observer's projects only.
	if code, _, _ := call(asPublisher, "GET", "/v1/requests/r1"); code != http.StatusOK {
		t.Fatalf("publisher read: %d", code)
	}
	code, text, _ = call(asObserver, "GET", "/v1/observation/requests?limit=5")
	if code != http.StatusOK || !strings.Contains(text, `"request_id":"r1"`) || strings.Contains(text, `"request_id":"r2"`) {
		t.Fatalf("newest: %d %s", code, text)
	}
	for _, query := range []string{"limit=0", "limit=101", "limit=1&ids=r1", "limit=x"} {
		if code, _, _ := call(asObserver, "GET", "/v1/observation/requests?"+query); code != http.StatusBadRequest {
			t.Errorf("%s: %d", query, code)
		}
	}
}

func TestObservationRejectsFreeTextFailureCodes(t *testing.T) {
	record := Record{Failure: "private failure", Reason: "private reason", Attempts: []Attempt{{Failure: "private failure", Reason: "private reason"}}}
	view := observeRecord(record)
	if view.Failure != "" || view.Reason != "" || view.Attempts[0].Failure != "" || view.Attempts[0].Reason != "" {
		t.Fatalf("free text reached observation: %+v", view)
	}
	record.Failure, record.Reason = "infrastructure", "deadline"
	record.Attempts[0].Failure, record.Attempts[0].Reason = "build", "executor"
	view = observeRecord(record)
	if view.Failure != "infrastructure" || view.Reason != "deadline" || view.Attempts[0].Failure != "build" || view.Attempts[0].Reason != "executor" {
		t.Fatalf("valid codes lost: %+v", view)
	}
}

func TestStandaloneCommitObservation(t *testing.T) {
	c := &Controller{}
	for _, test := range []struct {
		patch, session string
		want           bool
	}{
		{"", "", true}, {"digest", "", false}, {"", "session", false}, {"digest", "session", false},
	} {
		var record Record
		record.Request.Patch, record.Request.Session = test.patch, test.session
		if c.observe(record).Request.StandaloneCommit != test.want {
			t.Errorf("wrong classification for %+v", test)
		}
	}
}
