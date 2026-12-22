package hostservice

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/hostexec"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

func TestMaintenanceClosesMutatingAdmissionButKeepsStatus(t *testing.T) {
	root := t.TempDir()
	workspaces, err := workspace.NewLocal(filepath.Join(root, "workspaces"), nil)
	if err != nil {
		t.Fatal(err)
	}
	service := Service{MaintenanceLock: filepath.Join(root, "maintenance.lock"), Workspaces: workspaces, Execution: &hostexec.Manager{}, Sources: filepath.Join(root, "sources"), Role: testRole, Info: Info{Version: 1, SourceFormat: "git-recipe-v2", Toolchains: buildcontext.ToolchainTable{"test/lean:v1": {CacheKey: strings.Repeat("a", 64), SHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
		Directory: "/toolchain"}},
	}}
	handler, err := service.Handler()
	if err != nil {
		t.Fatal(err)
	}
	lock, err := buildcontext.Lock(service.MaintenanceLock, true, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/v1/workers", "/v1/workspaces", "/v1/workers/handle/renew"} {
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
		request.Header.Set("Test-Role", asController)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s status %d", path, recorder.Code)
		}
	}
	request := httptest.NewRequest(http.MethodGet, "/v1/info", nil)
	request.Header.Set("Test-Role", asController)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status blocked: %d", recorder.Code)
	}
	lock.Close()
	admission, err := buildcontext.Lock(service.MaintenanceLock, false, true)
	if err != nil {
		t.Fatal(err)
	}
	defer admission.Close()
	if maintenance, err := buildcontext.Lock(service.MaintenanceLock, true, true); err == nil {
		maintenance.Close()
		t.Fatal("maintenance entered during admission")
	}
}
