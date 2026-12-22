package hostservice

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/diskspace"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

func retirementRecord(t *testing.T, s *Service) string {
	t.Helper()
	m := s.Workspaces.(*workspace.Local)
	spec := workspace.Spec{Version: workspace.Version, AttemptID: "retire-test", ParticipantID: "worker-1", CacheKey: environment, ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"}
	dir := filepath.Join(m.StateDirectory(), spec.Handle())
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(workspace.Record{Version: workspace.RecordVersion, Handle: spec.Handle(), Spec: spec, State: "released"})
	if err := os.WriteFile(filepath.Join(dir, "record.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	lock, err := buildcontext.Lock(filepath.Join(dir, "use.lock"), true, true)
	if err != nil {
		t.Fatal(err)
	}
	lock.Close()
	return dir
}

// Each minute the cleanup tasks run on a busy host too: an old released
// record goes while an admission holds the maintenance lock.
func TestPeriodicMaintenanceExpiresOldRecords(t *testing.T) {
	s, _, _ := outboxHost(t)
	s.SourceRetention = 0
	s.StoresOf = func(key string) Stores { return Stores{WorkerNative: filepath.Join(s.State, "native-cache", key)} }
	dir := retirementRecord(t, s)
	past := time.Now().Add(-diskspace.RecordLifetime - time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "record.json"), past, past); err != nil {
		t.Fatal(err)
	}
	admission, err := buildcontext.Lock(s.MaintenanceLock, false, true)
	if err != nil {
		t.Fatal(err)
	}
	defer admission.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Maintain(ctx)
	}()
	// The first round of the cleanup tasks ends with the retired stores.
	names := map[string]diskspace.CleanupStatus{}
	for deadline := time.Now().Add(3 * time.Second); len(names) < 4; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the cleanup tasks did not run")
		}
		status, err := s.status()
		if err != nil {
			t.Fatal(err)
		}
		for _, task := range status.Cleanup {
			names[task.Name] = task
		}
	}
	cancel()
	<-done
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("an old released record stayed")
	}
	for _, name := range []string{"sources", "workspaces", "worker-records", "retired-stores"} {
		if task, ok := names[name]; !ok || task.LastComplete.IsZero() || task.Skip != "" {
			t.Fatalf("%s: %+v", name, task)
		}
	}
	if names["workspaces"].Removed != 1 {
		t.Fatalf("%+v", names["workspaces"])
	}
}
