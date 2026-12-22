package controller

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
)

const day = 24 * time.Hour

func (h *harness) advance(d time.Duration) {
	h.t.Helper()
	h.now = h.now.Add(d)
	h.step()
}

func TestEndedRequestsLeaveTheStoreAfterTheirRetention(t *testing.T) {
	m1 := machine("m1", envA)
	h := start(t, config(), m1)
	h.submit(h.request("old"))
	h.step()
	m1.end("old-a1", "succeeded", "", "")
	h.step()
	dir, err := h.store.ResultDir("old", 1)
	if err != nil || h.get("old").State != StateSucceeded {
		t.Fatal(err, h.get("old"))
	}
	if _, err := os.Stat(filepath.Join(dir, "build.log")); err != nil {
		t.Fatal(err)
	}
	// A request that ended later, and one that still waits at that time.
	h.advance(6 * day)
	h.submit(h.request("late"))
	h.step()
	m1.set(func(f *fake) { f.status.MaxRunningAttempts = 0 })
	h.submit(h.request("slow"))
	m1.end("late-a1", "failed", buildrun.FailureBuild, "")
	h.step()
	// Seven days after its end, the controller does not know the first
	// request.
	h.advance(day + time.Hour)
	if _, err := h.c.Get(h.agent, "old"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the request is still known: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(filepath.Dir(dir))); !os.IsNotExist(err) {
		t.Fatalf("its files stay: %v", err)
	}
	if h.get("late").State != StateFailed || h.get("slow").State != StateQueued {
		t.Fatal(h.get("late"), h.get("slow"))
	}
	if left, _ := filepath.Glob(filepath.Join(h.root, "requests", ".expired-*")); len(left) != 0 {
		t.Fatal(left)
	}
	// A reader that asks for the log of the request finds nothing, and
	// leaves nothing behind.
	if err := h.c.Log(h.agent, "old", io.Discard); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if _, err := os.Stat(h.store.requestDir("old")); !os.IsNotExist(err) {
		t.Fatalf("a reader made the directory again: %v", err)
	}
	// The name stays used, also after a restart of the controller: attempt
	// names come from the request name, and a machine runs no attempt name
	// twice.
	h.open(config())
	for _, r := range []Request{h.request("old"), func() Request { r := h.request("old"); r.Targets = []string{"Other"}; return r }()} {
		if _, created, err := h.c.Submit(h.agent, r); !errors.Is(err, ErrUsed) || !errors.Is(err, ErrConflict) || created {
			t.Fatal(created, err)
		}
	}
	// A submission that stopped before its record used no attempt name:
	// its name is free.
	if err := os.MkdirAll(h.store.requestDir("half"), 0700); err != nil {
		t.Fatal(err)
	}
	h.advance(time.Hour)
	if _, err := os.Stat(h.store.requestDir("half")); !os.IsNotExist(err) {
		t.Fatalf("the rest of a broken submission stays: %v", err)
	}
	if _, created, err := h.c.Submit(h.agent, h.request("half")); err != nil || !created {
		t.Fatal(created, err)
	}
}

func TestRequestStaysWhileAnAttemptOfItIsStillToRelease(t *testing.T) {
	m1 := machine("m1", envA)
	cfg := config()
	cfg.MaxAttempts = 1
	h := start(t, cfg, m1)
	h.submit(h.request("r"))
	h.step()
	// The machine goes away with the attempt, for longer than the retention.
	m1.set(func(f *fake) { f.unreachable = true })
	h.advance(time.Hour)
	if got := h.get("r"); got.State != StateFailed || len(h.pendingReleases()) != 1 {
		t.Fatal(got, h.pendingReleases())
	}
	h.advance(8 * day)
	if h.get("r").State != StateFailed {
		t.Fatal("the request went while its attempt may still run")
	}
	// The machine is back and releases the attempt; then the request goes.
	m1.set(func(f *fake) { f.unreachable = false })
	h.advance(time.Hour)
	h.advance(time.Hour)
	if _, err := h.c.Get(h.agent, "r"); !errors.Is(err, os.ErrNotExist) || len(h.pendingReleases()) != 0 {
		t.Fatalf("%v %v", err, h.pendingReleases())
	}
}

func TestRetentionLimits(t *testing.T) {
	cfg := config()
	cfg.RequestRetentionSeconds = 600
	if err := cfg.Validate(); err == nil {
		t.Fatal("a retention below its least value passed")
	}
	cfg = config()
	if err := cfg.Validate(); err != nil || cfg.RequestRetentionSeconds != 7*24*3600 || cfg.MaxPreparationTries != 3 {
		t.Fatal(cfg, err)
	}
	cfg.ReserveBytes = 0
	if err := cfg.Validate(); err == nil {
		t.Fatal("a configuration without reserve_bytes passed")
	}
}
