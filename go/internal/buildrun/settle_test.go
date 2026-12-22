package buildrun

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
)

// A build writes its outcome before its cleanup: while a remote host does
// not answer the stop of its worker, result.json already holds the build's
// outcome, and each workspace that the build still releases is a cleanup
// line that the controller repairs by its own release.
func TestOutcomeIsOnDiskBeforeTheCleanup(t *testing.T) {
	cfg, _ := setup(t, "mkdir -p .lake/build; cat Main.lean > .lake/build/output")
	endpoint, _, _, _ := remoteFixture(t, cfg, 30*time.Second)
	stopping, resume := make(chan struct{}), make(chan struct{})
	cfg.RemoteWorkers = []hostservice.Endpoint{front(t, cfg, endpoint, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1/workers/") {
			close(stopping)
			select {
			case <-resume:
			case <-time.After(30 * time.Second):
			}
		}
		return true
	})}
	cfg.CoordinatorHost = "127.0.0.1"
	done := make(chan Result, 1)
	go func() {
		r, _ := Run(t.Context(), cfg)
		done <- r
	}()
	select {
	case <-stopping:
	case r := <-done:
		t.Fatalf("the build ended without stopping its worker: %+v", r)
	case <-time.After(60 * time.Second):
		t.Fatal("the build did not stop its worker")
	}
	// The stop hangs; the outcome reaches the disk all the same.
	var early Result
	wait(t, func() bool {
		data, err := os.ReadFile(filepath.Join(cfg.Directory, "result.json"))
		return err == nil && json.Unmarshal(data, &early) == nil && early.State != "building"
	})
	line := "release " + early.Handles[1] + ": the build ended before the release"
	if early.State != "succeeded" || early.BuildExitCode == nil || *early.BuildExitCode != 0 || early.Cleanup || !strings.Contains(early.CleanupError, line) {
		t.Fatalf("outcome during the cleanup: %+v", early)
	}
	close(resume)
	final := <-done
	if final.State != "succeeded" || !final.Cleanup || final.CleanupError != "" {
		t.Fatalf("final result: %+v", final)
	}
}
