package hostservice

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/diaglog"
)

// The observer tests may keep a host observation answer here. A strict decode
// keeps its field names and types those of ObservedStatus.
func TestHostObservationFixtureIsAnObservedStatus(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "tests", "testdata", "host-observation.json"))
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("no host observation fixture")
	}
	if err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	var status ObservedStatus
	if err := decoder.Decode(&status); err != nil || status.Version != ObservationVersion {
		t.Fatalf("the fixture is not a host observation answer: %v", err)
	}
}

func observationHost(t *testing.T) (*Service, *attempt.Store, http.Handler) {
	t.Helper()
	_, _, service := host(t, filepath.Join(t.TempDir(), "toolchain"), environment)
	store, err := attempt.Open(filepath.Join(service.State, "attempts"))
	if err != nil {
		t.Fatal(err)
	}
	store.MaxRunningAttempts = 4
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	store.Now = func() time.Time { return now }
	service.Now = store.Now
	service.Attempts = store
	service.Publisher = &OutboxPublisher{busy: make(chan struct{}, 1),
		handle: func(context.Context, string, []byte) ([]byte, error) { return []byte(`{}`), nil }}
	handler, err := service.Handler()
	if err != nil {
		t.Fatal(err)
	}
	return service, store, handler
}

func observedSpec(name string) attempt.Spec {
	return attempt.Spec{Version: attempt.Version, Name: name, SourceFormat: "git-recipe-v2", SourceSHA256: environment, CacheKey: environment,
		LakeArguments: []string{"Main"}, DeadlineSeconds: 600, ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
	}
}

func call(handler http.Handler, method, path, role string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader("{}"))
	// A caller on this machine; the role admin needs it.
	r.RemoteAddr = "127.0.0.1:1234"
	if role != "" {
		r.Header.Set("Test-Role", role)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func observedStatusOf(t *testing.T, handler http.Handler) (map[string]any, string) {
	t.Helper()
	w := call(handler, "GET", "/v1/observation/status", asObserver)
	if w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	body := w.Body.String()
	var v map[string]any
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatal(err)
	}
	return v, body
}

func keys(v any) []string {
	m, _ := v.(map[string]any)
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func TestObservedStatusProjectsProgressWithoutSecrets(t *testing.T) {
	service, store, handler := observationHost(t)
	if _, err := store.Accept(t.Context(), observedSpec("r-a1")); err != nil {
		t.Fatal(err)
	}
	run, err := store.Begin("r-a1")
	if err != nil {
		t.Fatal(err)
	}
	defer run.End()
	dir := store.ResultDirectory("r-a1")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	// No snapshot yet.
	v, _ := observedStatusOf(t, handler)
	attempts := v["attempts"].([]any)
	if len(attempts) != 1 || attempts[0].(map[string]any)["progress"] != nil || attempts[0].(map[string]any)["state"] != "running" {
		t.Fatalf("%v", v)
	}
	now := service.now()
	if err := attempt.WriteProgress(dir, attempt.Progress{ObservedAt: now.Add(-time.Second),
		Head: attempt.ProgressGroup{Workers: 1, Capacity: 8, Assigned: 2, JobsDone: 5}, Workers: attempt.ProgressGroup{Workers: 2, Capacity: 32, Assigned: 7, JobsDone: 40}}); err != nil {
		t.Fatal(err)
	}
	v, body := observedStatusOf(t, handler)
	want := []string{"attempts", "free_bytes", "head_worker_slots", "host", "max_slots", "max_workers", "memory_waits", "observed_at", "oom_retries", "revision", "total_bytes", "version", "workers"}
	if got := keys(v); !slices.Equal(got, want) || v["version"] != float64(1) {
		t.Fatalf("keys %v", got)
	}
	if got := keys(v["host"]); !slices.Equal(got, []string{"cpus", "load1", "memory_available_bytes", "memory_total_bytes"}) {
		t.Fatalf("host keys %v", got)
	}
	a := v["attempts"].([]any)[0].(map[string]any)
	if got := keys(a); !slices.Equal(got, []string{"name", "progress", "state"}) {
		t.Fatalf("attempt keys %v", got)
	}
	progress := a["progress"].(map[string]any)
	if got := keys(progress); !slices.Equal(got, []string{"head", "observed_at", "stale", "workers"}) || progress["stale"] != false {
		t.Fatalf("progress %v", progress)
	}
	if got := keys(progress["head"]); !slices.Equal(got, []string{"assigned", "capacity", "jobs_done", "workers"}) {
		t.Fatalf("group keys %v", got)
	}
	if progress["workers"].(map[string]any)["jobs_done"] != float64(40) {
		t.Fatalf("progress %v", progress)
	}
	// No environment, source digest, toolchain path or state path.
	for _, secret := range []string{environment, service.Info.Toolchains["test/lean:v1"].Directory, service.State} {
		if strings.Contains(body, secret) {
			t.Fatalf("observation leaks %q: %s", secret, body)
		}
	}
	// An old snapshot is stale.
	if err := attempt.WriteProgress(dir, attempt.Progress{ObservedAt: now.Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	v, _ = observedStatusOf(t, handler)
	if v["attempts"].([]any)[0].(map[string]any)["progress"].(map[string]any)["stale"] != true {
		t.Fatalf("old snapshot is not stale: %v", v)
	}
	// A malformed, oversized or linked snapshot is null with status 200.
	path := filepath.Join(dir, attempt.ProgressFile)
	for _, content := range []string{"{", strings.Repeat(" ", attempt.MaxProgressBytes+1)} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		v, _ = observedStatusOf(t, handler)
		if v["attempts"].([]any)[0].(map[string]any)["progress"] != nil {
			t.Fatalf("bad snapshot projected: %v", v)
		}
	}
	os.Remove(path)
	if err := os.Symlink("/etc/hosts", path); err != nil {
		t.Fatal(err)
	}
	v, _ = observedStatusOf(t, handler)
	if v["attempts"].([]any)[0].(map[string]any)["progress"] != nil {
		t.Fatalf("linked snapshot projected: %v", v)
	}
}

func TestObservationNeverEndsAnAttempt(t *testing.T) {
	service, store, handler := observationHost(t)
	if _, err := store.Accept(t.Context(), observedSpec("r-a1")); err != nil {
		t.Fatal(err)
	}
	later := service.now().Add(time.Hour)
	store.Now = func() time.Time { return later }
	v, _ := observedStatusOf(t, handler)
	if len(v["attempts"].([]any)) != 0 {
		t.Fatalf("an attempt past its start limit is listed: %v", v)
	}
	if w := call(handler, "GET", "/v1/observation/attempts/r-a1/log", asObserver); w.Code != http.StatusNotFound {
		t.Fatalf("log: %d", w.Code)
	}
	ended := filepath.Join(service.State, "attempts", "records", "r-a1", "ended")
	if _, err := os.Lstat(ended); err == nil {
		t.Fatal("observation marked the attempt ended")
	}
	// The ordinary inspection still records the end.
	if w := call(handler, "GET", "/v1/attempts/r-a1", asController); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ended"`) {
		t.Fatalf("ordinary inspection: %d %s", w.Code, w.Body)
	}
	if _, err := os.Lstat(ended); err != nil {
		t.Fatal("ordinary inspection did not end the attempt")
	}
}

func TestObservedLogTail(t *testing.T) {
	_, store, handler := observationHost(t)
	for _, name := range []string{"r-a1", "r-a2", "r-a3"} {
		if _, err := store.Accept(t.Context(), observedSpec(name)); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(store.ResultDirectory(name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	log, err := diaglog.Open(store.LogFile("r-a1"), diaglog.Limits{Prefix: 64, Tail: 64})
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	if _, err := io.WriteString(log, strings.Repeat("x", 300)+"the end\n"); err != nil {
		t.Fatal(err)
	}
	w := call(handler, "GET", "/v1/observation/attempts/r-a1/log?tail=8", asObserver)
	if w.Code != http.StatusOK || w.Body.String() != "the end\n" || w.Header().Get("Content-Length") != "8" ||
		w.Header().Get("Cuenca-Log-Truncated") != "true" || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("%d %q %v", w.Code, w.Body, w.Header())
	}
	w = call(handler, "GET", "/v1/observation/attempts/r-a1/log", asObserver)
	if w.Code != http.StatusOK || w.Header().Get("Cuenca-Log-Truncated") != "false" || !strings.HasSuffix(w.Body.String(), "the end\n") || !strings.Contains(w.Body.String(), "omitted") {
		t.Fatalf("default tail: %d %q %v", w.Code, w.Body, w.Header())
	}
	for _, query := range []string{"?tail=0", "?tail=-1", "?tail=abc", "?tail=1048577", "?tail=1&tail=2"} {
		if w := call(handler, "GET", "/v1/observation/attempts/r-a1/log"+query, asObserver); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", query, w.Code)
		}
	}
	if w := call(handler, "GET", "/v1/observation/attempts/r-a1/log?tail=1048576", asObserver); w.Code != http.StatusOK {
		t.Errorf("maximum tail: %d", w.Code)
	}
	// Unknown attempt, no log, and a linked log are "not found".
	if err := os.Symlink("/etc/hosts", store.LogFile("r-a3")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"r-zz", "r-a2", "r-a3", "R-A1"} {
		if w := call(handler, "GET", "/v1/observation/attempts/"+name+"/log", asObserver); w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "/") {
			t.Errorf("%s: %d %q", name, w.Code, w.Body)
		}
	}
}
