package hostservice

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/cacheoutbox"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

func cleanupInput() string {
	return fmt.Sprintf(`{"operation":"cleanup","cache_key":%q,"items":{"build-1":{"authority_sha256":%q,"ack_sha256":%q,"instance_id":%q}}}`, environment, strings.Repeat("a", 64), strings.Repeat("b", 64), outboxInstance)
}

// preserveArchive writes an archive and its receipt into the host's outbox
// as a worker does, without the worker's check of the receipt.
func preserveArchive(t *testing.T, s *Service, build, job string, data []byte) (archive, receipt string) {
	t.Helper()
	dir := filepath.Join(s.State, "cache-outbox", environment)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	r := cacheoutbox.Receipt{Schema: cacheoutbox.ReceiptSchema, AttemptID: build, JobID: job,
		SourceOutput: "build/module.ltar", SHA256: digest, Size: int64(len(data)), Path: digest + ".ltar"}
	body, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	archive, receipt = filepath.Join(dir, r.Path), filepath.Join(dir, r.Name())
	write(t, archive, string(data), 0600)
	write(t, receipt, string(body), 0600)
	return archive, receipt
}

// Outbox cleanup needs no idle host: it runs while an attempt runs, a
// workspace prepares and admission holds the maintenance lock shared. Only
// root maintenance (the exclusive lock) defers it. Receipts of empty
// archives beside valid ones do not stop it; the status counts them.
func TestOutboxCleanupRunsBesideBuilds(t *testing.T) {
	s, p, h := outboxHost(t)
	store, e := attempt.Open(filepath.Join(s.State, "attempts"))
	if e != nil {
		t.Fatal(e)
	}
	s.Attempts = store
	spec := attempt.Spec{Version: attempt.Version, Name: "active-attempt", SourceFormat: "git-recipe-v2", SourceSHA256: strings.Repeat("a", 64), CacheKey: environment, DeadlineSeconds: 600, ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"}
	if _, e := store.Accept(t.Context(), spec); e != nil {
		t.Fatal(e)
	}
	manager := s.Workspaces.(*workspace.Local)
	ws := workspace.Spec{Version: workspace.Version, AttemptID: "orphan", ParticipantID: "worker-1", CacheKey: environment, ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"}
	dir := filepath.Join(manager.StateDirectory(), ws.Handle())
	if e := os.Mkdir(dir, 0700); e != nil {
		t.Fatal(e)
	}
	r := workspace.Record{Version: workspace.RecordVersion, Handle: ws.Handle(), State: "preparing", Spec: ws}
	data, _ := json.Marshal(r)
	if e := os.WriteFile(filepath.Join(dir, "record.json"), data, 0600); e != nil {
		t.Fatal(e)
	}
	archive, receipt := preserveArchive(t, s, "build-1", "job-1", []byte("own"))
	for i := range 34 {
		preserveArchive(t, s, "ros-a1", fmt.Sprintf("job-%d", i), nil)
	}
	admission, e := buildcontext.Lock(s.MaintenanceLock, false, true)
	if e != nil {
		t.Fatal(e)
	}
	w := outboxRequest(t, h, "/v1/cache-outbox/cleanup", asCache, cleanupInput())
	admission.Close()
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"complete":true`) || !strings.Contains(w.Body.String(), `"invalid_receipts":34`) {
		t.Fatal(w.Code, w.Body.String())
	}
	for _, path := range []string{archive, receipt} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("cleanup kept a file of its build", path)
		}
	}
	status, e := s.status()
	if e != nil || len(status.Cleanup) != 1 {
		t.Fatal(status.Cleanup, e)
	}
	// The build's archive and receipt, and the empty archive that only
	// invalid receipts name.
	if task := status.Cleanup[0]; task.Name != "outbox-cleanup/"+environment || task.Removed != 3 || task.Counts["invalid_receipts"] != 34 || task.LastComplete.IsZero() {
		t.Fatalf("%+v", task)
	}
	// A failed cleanup is a 502.
	p.handle = func(context.Context, string, []byte) ([]byte, error) { return nil, errors.New("outbox unavailable") }
	if w := outboxRequest(t, h, "/v1/cache-outbox/cleanup", asCache, cleanupInput()); w.Code != 502 {
		t.Fatal(w.Code)
	}
	root, e := buildcontext.Lock(s.MaintenanceLock, true, true)
	if e != nil {
		t.Fatal(e)
	}
	defer root.Close()
	if w := outboxRequest(t, h, "/v1/cache-outbox/cleanup", asCache, cleanupInput()); w.Code != 503 {
		t.Fatal("cleanup overlaps root maintenance", w.Code)
	}
}

func TestOutboxCleanupUsesTheCacheRoleAndOneBuild(t *testing.T) {
	_, _, h := outboxHost(t)
	if w := outboxRequest(t, h, "/v1/cache-outbox/cleanup", asController, cleanupInput()); w.Code != 403 {
		t.Fatal(w.Code)
	}
	for _, body := range []string{fmt.Sprintf(`{"operation":"cleanup","cache_key":%q,"items":{}}`, environment), fmt.Sprintf(`{"operation":"cleanup","cache_key":%q,"items":{"one":{},"two":{}}}`, environment), strings.Replace(cleanupInput(), environment, strings.Repeat("f", 64), 1)} {
		if w := outboxRequest(t, h, "/v1/cache-outbox/cleanup", asCache, body); w.Code != 400 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
}
