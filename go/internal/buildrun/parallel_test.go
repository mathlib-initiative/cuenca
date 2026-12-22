package buildrun

import (
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
)

// front puts a server before a host's API. gate sees every request before the host does.
func front(t *testing.T, cfg Config, e hostservice.Endpoint, gate func(w http.ResponseWriter, r *http.Request) bool) hostservice.Endpoint {
	t.Helper()
	proxy := proxyTo(t, cfg, e)
	endpoint, _ := serveHost(t, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gate(w, r) {
			proxy(w, r)
		}
	}))
	return endpoint
}

func TestRemoteHostsWorkAtTheSameTime(t *testing.T) {
	cfg, _ := setup(t, "mkdir -p .lake/build; cat Main.lean > .lake/build/output")
	a, _, _, _ := remoteFixture(t, cfg, 30*time.Second)
	b, _, _, _ := remoteFixture(t, cfg, 30*time.Second)
	// Each step of a host waits until the other host has the same step.
	steps := map[string]string{
		"POST /v1/workspaces": "prepare", "POST /v1/workers": "start",
		"DELETE /v1/workers/": "stop", "DELETE /v1/workspaces/": "release",
	}
	var lock sync.Mutex
	arrived, alone := map[string]chan struct{}{}, map[string]bool{}
	gate := func(w http.ResponseWriter, r *http.Request) bool {
		step := steps[r.Method+" "+r.URL.Path]
		if i := strings.LastIndex(r.URL.Path, "/"); step == "" && r.Method == http.MethodDelete {
			step = steps[r.Method+" "+r.URL.Path[:i+1]]
		}
		if step == "" {
			return true
		}
		lock.Lock()
		other, second := arrived[step]
		if !second {
			other = make(chan struct{})
			arrived[step] = other
		}
		lock.Unlock()
		if second {
			close(other)
			return true
		}
		select {
		case <-other:
		case <-time.After(30 * time.Second):
			lock.Lock()
			alone[step] = true
			lock.Unlock()
		}
		return true
	}
	cfg.RemoteWorkers = []hostservice.Endpoint{front(t, cfg, a, gate), front(t, cfg, b, gate)}
	cfg.CoordinatorHost = "127.0.0.1"
	result, err := Run(t.Context(), cfg)
	if err != nil || result.State != "succeeded" || !result.Cleanup {
		t.Fatalf("%+v %v", result, err)
	}
	lock.Lock()
	defer lock.Unlock()
	for _, step := range steps {
		if _, seen := arrived[step]; !seen || alone[step] {
			t.Errorf("the hosts did not %s at the same time (seen %v)", step, seen)
		}
	}
}

func TestWorkspaceBesideAFailedPreparationIsReleased(t *testing.T) {
	cfg, _ := setup(t, "mkdir -p .lake/build; cat Main.lean > .lake/build/output")
	a, _, _, pa := remoteFixture(t, cfg, 30*time.Second)
	b, _, _, pb := remoteFixture(t, cfg, 30*time.Second)
	// The first host fails while the second host still holds its request to
	// prepare. The second host prepares after the failure.
	asked, failed := make(chan struct{}), make(chan struct{})
	var askedOnce, failedOnce sync.Once
	failing := front(t, cfg, a, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/v1/info" {
			return true
		}
		select {
		case <-asked:
		case <-time.After(30 * time.Second):
		}
		http.Error(w, "no", http.StatusInternalServerError)
		failedOnce.Do(func() { close(failed) })
		return false
	})
	working := front(t, cfg, b, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces" {
			askedOnce.Do(func() { close(asked) })
			select {
			case <-failed:
			case <-time.After(30 * time.Second):
			}
			// A build that does not wait for this host is in its cleanup now.
			time.Sleep(500 * time.Millisecond)
		}
		return true
	})
	cfg.RemoteWorkers = []hostservice.Endpoint{failing, working}
	cfg.CoordinatorHost = "127.0.0.1"
	result, err := Run(t.Context(), cfg)
	if err == nil || result.State != "failed" || !result.Cleanup {
		t.Fatalf("%+v %v", result, err)
	}
	if _, e := pa.Inspect(t.Context(), result.Handles[1]); e == nil {
		t.Fatal("the failed host has a workspace")
	}
	record, e := pb.Inspect(t.Context(), result.Handles[2])
	if e != nil || record.State != "released" {
		t.Fatalf("the workspace of the second host: %+v %v", record, e)
	}
}

// A worker host that fails does not hide what the head's workspace says, and
// the head's outputs are still captured.
func TestHeadCountsBeforeAFailedWorker(t *testing.T) {
	cfg, _ := setup(t, "mkdir -p .lake/build; cat Main.lean > .lake/build/output")
	goneEndpoint, gone := serveHost(t, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no", http.StatusInternalServerError)
	}))
	t.Cleanup(gone.Close)
	cfg.RemoteWorkers, cfg.CoordinatorHost = []hostservice.Endpoint{goneEndpoint}, "127.0.0.1"
	cfg.Output = OutputArchive
	result, err := Run(t.Context(), cfg)
	if err == nil || result.State != "failed" || result.Artifacts == "" {
		t.Fatalf("the head's archive after a failed worker: %+v %v", result, err)
	}
}
