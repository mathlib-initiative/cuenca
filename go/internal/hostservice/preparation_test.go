package hostservice

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/policy"
	"github.com/mathlib-initiative/cuenca/go/internal/preparation"
)

func preparationHost(t *testing.T) (*Service, http.Handler) {
	t.Helper()
	_, _, service := host(t, filepath.Join(t.TempDir(), "toolchain"), environment)
	view := policy.HostView{Version: policy.Version, Projects: map[string]policy.HostProject{"rh": {Repository: "https://github.com/o/r"}}}
	store, err := preparation.Open(filepath.Join(service.State, "preparations"), preparation.Config{Sources: service.Sources, Projects: view,
		MaxActive: 2})
	if err != nil {
		t.Fatal(err)
	}
	service.Preparations = store
	service.Publisher = &OutboxPublisher{busy: make(chan struct{}, 1),
		handle: func(context.Context, string, []byte) ([]byte, error) { return []byte(`{}`), nil }}
	handler, err := service.Handler()
	if err != nil {
		t.Fatal(err)
	}
	return service, handler
}

// Only the control API roles reach the preparation routes; active
// preparations appear in the status that root maintenance reads.
func TestPreparationRoutesNeedAControlRole(t *testing.T) {
	_, handler := preparationHost(t)
	body := `{"version":1,"name":"req-p1","project":"rh","commit":"` + strings.Repeat("a", 40) + `","deadline_seconds":600}`
	for _, role := range []string{asCache, asObserver, ""} {
		for _, method := range []string{http.MethodPut, http.MethodGet} {
			r := call(handler, method, "/v1/preparations/req-p1", role)
			if r.Code != http.StatusForbidden {
				t.Fatalf("%s as %q: %d", method, role, r.Code)
			}
		}
	}
	r := callBody(handler, http.MethodPut, "/v1/preparations/req-p1", asController, body)
	if r.Code != http.StatusOK {
		t.Fatalf("the controller: %d %s", r.Code, r.Body.String())
	}
	var status Status
	if err := json.Unmarshal(call(handler, http.MethodGet, "/v1/status", asController).Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if len(status.Preparations) != 1 || status.MaxPreparations != 2 {
		t.Fatalf("status: %+v %d", status.Preparations, status.MaxPreparations)
	}
}

// A source that an unreleased preparation holds survives source expiry;
// after the release it expires like any other object.
func TestPreparedSourceSurvivesExpiryUntilRelease(t *testing.T) {
	s, handler := preparationHost(t)
	s.SourceRetention = MinSourceRetention
	now := time.Now()
	s.Now = func() time.Time { return now }
	digest := strings.Repeat("b", 64)
	write(t, filepath.Join(s.Sources, digest), "recipe", 0600)
	old := now.Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(s.Sources, digest), old, old); err != nil {
		t.Fatal(err)
	}
	r := callBody(handler, http.MethodPut, "/v1/preparations/req-p1", asController,
		`{"version":1,"name":"req-p1","project":"rh","commit":"`+strings.Repeat("a", 40)+`","deadline_seconds":600}`)
	if r.Code != http.StatusOK {
		t.Fatal(r.Body.String())
	}
	// The outcome that the store writes after a verified capture (store
	// protocol: records/<name>/result.json).
	result := preparation.Result{Version: preparation.Version, State: preparation.Succeeded, SourceSHA256: digest, SourceBytes: 6, Ended: now}
	data, _ := json.Marshal(result)
	write(t, filepath.Join(filepath.Dir(s.Preparations.RecordFile("req-p1")), "result.json"), string(data), 0600)
	if run := s.ExpireSources(); run.Err != nil || run.Removed != 0 {
		t.Fatalf("expired a referenced source: %d %v", run.Removed, run.Err)
	}
	if r := call(handler, http.MethodDelete, "/v1/preparations/req-p1", asController); r.Code != http.StatusNoContent {
		t.Fatalf("release: %d %s", r.Code, r.Body.String())
	}
	if run := s.ExpireSources(); run.Err != nil || run.Removed != 1 {
		t.Fatalf("released source stayed: %d %v", run.Removed, run.Err)
	}
}

func callBody(handler http.Handler, method, path, role, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if role != "" {
		r.Header.Set("Test-Role", role)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}
