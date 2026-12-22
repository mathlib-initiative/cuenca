package hostservice

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/policy"
	"github.com/mathlib-initiative/cuenca/go/internal/preparation"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls/servicetlstest"
)

// The preparation wire contract between the controller's host client and the
// host routes. A spec names a project and a commit only; any other field,
// such as a repository, command or path, is refused.
func TestPreparationWireContract(t *testing.T) {
	dir := t.TempDir()
	view := policy.HostView{Version: policy.Version, Projects: map[string]policy.HostProject{"rh": {Repository: "https://github.com/o/r"}}}
	store, err := preparation.Open(filepath.Join(dir, "preparations"), preparation.Config{Sources: filepath.Join(dir, "sources"), Projects: view,
		MaxActive: 1})
	if err != nil {
		t.Fatal(err)
	}
	hostID, controllerID := servicetlstest.New(t, servicetls.ServiceHost), servicetlstest.New(t, servicetls.ServiceController)
	server := servicetlstest.Serve(t, hostID, preparation.Handler(store), controllerID.Entry("controller", asController))
	c, err := NewClient(controllerID.TLS, Endpoint{URL: server.URL, Certificate: hostID.PEM})
	if err != nil {
		t.Fatal(err)
	}
	raw := servicetlstest.Client(controllerID, servicetls.ServiceHost, hostID)
	ctx := t.Context()
	spec := preparation.Spec{Version: preparation.Version, Name: "req-p1", Project: "rh", Commit: strings.Repeat("a", 40), DeadlineSeconds: 600}
	first, err := c.StartPreparation(ctx, spec)
	if err != nil || first.State != preparation.StateStarting {
		t.Fatalf("start: %+v %v", first, err)
	}
	if again, err := c.StartPreparation(ctx, spec); err != nil || !again.Accepted.Equal(first.Accepted) {
		t.Fatalf("repeat: %+v %v", again, err)
	}
	var status *StatusError
	other := spec
	other.Commit = strings.Repeat("b", 40)
	if _, err := c.StartPreparation(ctx, other); !errors.As(err, &status) || status.Code != http.StatusConflict {
		t.Fatalf("conflict: %v", err)
	}
	other.Name = "req-p2"
	if _, err := c.StartPreparation(ctx, other); !errors.As(err, &status) || status.Code != http.StatusTooManyRequests {
		t.Fatalf("capacity: %v", err)
	}
	for _, body := range []string{
		`{"version":1,"name":"req-p3","project":"rh","commit":"` + strings.Repeat("a", 40) + `","deadline_seconds":600,"repository":"https://evil.example/x"}`,
		`{"version":1,"name":"req-p3","project":"rh","commit":"` + strings.Repeat("a", 40) + `","deadline_seconds":600,"command":["sh"]}`,
		`{"version":1,"name":"other","project":"rh","commit":"` + strings.Repeat("a", 40) + `","deadline_seconds":600}`,
	} {
		r, _ := http.NewRequest("PUT", server.URL+"/v1/preparations/req-p3", strings.NewReader(body))
		resp, err := raw.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("accepted %s: %d", body, resp.StatusCode)
		}
	}
	if err := c.ReleasePreparation(ctx, spec.Name); !errors.As(err, &status) || status.Code != http.StatusConflict {
		t.Fatalf("released an active preparation: %v", err)
	}
	cancelled, err := c.CancelPreparation(ctx, spec.Name)
	if err != nil || cancelled.Result == nil || cancelled.Result.State != preparation.Cancelled {
		t.Fatalf("cancel: %+v %v", cancelled, err)
	}
	var log bytes.Buffer
	if err := c.PreparationLog(ctx, spec.Name, &log); err != nil {
		t.Fatal(err)
	}
	if err := c.ReleasePreparation(ctx, spec.Name); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Preparation(ctx, spec.Name); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("released preparation: %v", err)
	}
	if err := c.ReleasePreparation(ctx, spec.Name); err != nil {
		t.Fatal("a repeated release failed:", err)
	}
}
