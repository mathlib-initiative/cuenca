package controller

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
)

func TestDeferredPublicationCompletesCompilerOutcomeAndSurvivesRestart(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(map[bool]string{false: "passed", true: "failed"}[failed], func(t *testing.T) {
			cfg := nativeConfig()
			cfg.CachePublicationWaitSeconds = 30
			head, worker := machine("head", envA), machine("worker", envA)
			worker.status.MaxRunningAttempts = 0
			h := start(t, cfg, head, worker)
			first, second := h.request("one"), h.request("two")
			second.Commit = strings.Repeat("b", 40)
			h.workers(1)
			h.workers(1)
			h.submit(first)
			h.submit(second)
			h.step()
			code, state, failure := 0, StateSucceeded, ""
			if failed {
				code, state, failure = 1, StateFailed, buildrun.FailureBuild
			}
			raw, _ := json.Marshal(buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: "one-a1", State: state, Failure: failure, BuildExitCode: &code, Cleanup: true, HeadRetained: true})
			head.set(func(f *fake) { f.results["one-a1"] = raw })
			h.step()
			before := h.get("one")
			deadline := before.Current().CachePublicationDeadline
			if !deadline.Equal(h.now.Add(30 * time.Second)) {
				t.Fatal("deadline not pinned", deadline)
			}
			retry := acknowledgment(before.Cache, "retryable")
			retry.Error = "R2 unavailable"
			if _, err := h.c.AckCache(publisher(h), "one", retry); err != nil {
				t.Fatal(err)
			}
			cfg.CachePublicationWaitSeconds = 3600
			h.open(cfg)
			h.now = deadline.Add(-time.Second)
			h.step()
			if h.get("one").State != StateFinalizing {
				t.Fatal("finished before deadline")
			}
			h.now = deadline
			h.step()
			r := h.get("one")
			if r.State != state || r.Failure != failure || r.Cache.State != "pending" || r.Cache.Error != "R2 unavailable" || r.Current() != nil {
				t.Fatalf("compiler result changed: %+v", r)
			}
			assertPreservedCompilerResult(t, h, r, raw)
			if r.Attempts[0].CachePublicationDeferredAt.IsZero() || !r.Attempts[0].CachePublicationDeadline.Equal(deadline) || head.released["one-a1"] {
				t.Fatal("retention/deadline changed")
			}
			h.step()
			if head.starts["two-a1"] != 1 || head.starts["one-a1"] != 1 {
				t.Fatal("queue blocked or compilation retried", head.starts)
			}
			// A crash after terminal record commit can leave its old active marker.
			if err := writeFile(filepath.Join(h.store.root, "active", "one"), nil); err != nil {
				t.Fatal(err)
			}
			h.open(cfg)
			page, err := h.c.CacheFinalizations(publisher(h), 0)
			if err != nil || len(page.Jobs) != 1 || page.Jobs[0].RequestID != "one" {
				t.Fatal("deferred work lost", page, err)
			}
			var evidence bytes.Buffer
			if err := h.c.CacheEvidence(publisher(h), "one", "outputs", &evidence); err != nil {
				t.Fatal(err)
			}
			if err := h.c.expire(h.now.Add(30 * 24 * time.Hour)); err != nil {
				t.Fatal(err)
			}
			if _, err := h.store.Load("one"); err != nil {
				t.Fatal("deferred request expired", err)
			}
			if h.sourceReleased("one") {
				t.Fatal("deferred source expired")
			}
			ack := acknowledgment(r.Cache, "published")
			if _, err := h.c.AckCache(publisher(h), "one", ack); err != nil {
				t.Fatal(err)
			}
			// Simulate a crash after durable acknowledgment, before cleanup queues.
			h.open(cfg)
			h.step()
			r = h.get("one")
			if r.State != state || !head.released["one-a1"] || !r.Attempts[0].CacheReleaseQueued {
				t.Fatal("late ack changed outcome or failed cleanup", r)
			}
			assertPreservedCompilerResult(t, h, r, raw)
			if _, err := h.c.AckCache(publisher(h), "one", ack); err != nil {
				t.Fatal("late ack not idempotent", err)
			}
			pending, damaged, err := h.store.PendingCaches()
			if err != nil || len(pending) != 0 || len(damaged) != 0 {
				t.Fatal(pending, damaged, err)
			}
		})
	}
}

func TestPendingCacheMarkerCrashOrdering(t *testing.T) {
	m := machine("head", envA)
	h := start(t, nativeConfig(), m)
	h.submit(h.request("one"))
	h.step()
	nativeEnd(m, "one-a1", true)
	h.step()
	if _, err := os.Stat(filepath.Join(h.store.root, "pending-cache", "one")); err != nil {
		t.Fatal("pending finalization has no marker", err)
	}
	if h.get("one").Current().CachePublicationDeadline.IsZero() {
		t.Fatal("pending finalization has no deadline")
	}
	// A crash between premark and record commit is repaired without losing
	// the still-active request or inventing publication authority.
	h.submit(h.request("unused"))
	orphan := filepath.Join(h.store.root, "pending-cache", "unused")
	if err := writeFile(orphan, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.store.PendingCaches(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("orphan marker not repaired")
	}
	if _, err := h.store.Load("unused"); err != nil {
		t.Fatal("active request removed")
	}
}

func assertPreservedCompilerResult(t *testing.T, h *harness, record *Record, original []byte) {
	t.Helper()
	saved, err := os.ReadFile(filepath.Join(h.store.ResultPath(record.Request.RequestID, 1), "result.json"))
	if err != nil || !bytes.Equal(saved, original) {
		t.Fatalf("copied result bytes changed: %v", err)
	}
	// The record encoder may indent RawMessage. Its JSON value must remain exact.
	var want, got any
	if err := json.Unmarshal(original, &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(record.Attempts[0].Result, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("record result changed: got %v, want %v", got, want)
	}
}

func TestCachePublicationWaitBounds(t *testing.T) {
	for _, seconds := range []int{-1, 86401} {
		cfg := nativeConfig()
		cfg.CachePublicationWaitSeconds = seconds
		if err := cfg.Validate(); err == nil {
			t.Fatalf("accepted %d", seconds)
		}
	}
	for _, seconds := range []int{0, 1, 86400} {
		cfg := nativeConfig()
		cfg.CachePublicationWaitSeconds = seconds
		if err := cfg.Validate(); err != nil {
			t.Fatal(err)
		}
		if seconds == 0 && cfg.CachePublicationWaitSeconds != 900 {
			t.Fatal("wrong default")
		}
	}
}
