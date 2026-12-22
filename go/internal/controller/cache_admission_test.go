package controller

import (
	"encoding/json"
	"errors"
	"os"

	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestCacheAdmissionCountsDeferredUntilAcknowledgmentAndRelease(t *testing.T) {
	cfg := nativeConfig()
	cfg.MaxUnpublishedAttempts = 1
	cfg.CachePublicationWaitSeconds = 1
	head := machine("head", envA)
	h := start(t, cfg, head)
	h.submit(h.request("one"))
	h.submit(h.request("two"))
	h.step()
	if h.get("two").BlockedReason != BlockedCacheBackpressure {
		t.Fatal("queued reason missing")
	}
	nativeEnd(head, "one-a1", true)
	h.step()
	h.now = h.now.Add(time.Second)
	h.step()
	first := h.get("one")
	if !first.Terminal() || first.Cache.State != "pending" || h.get("two").Current() != nil {
		t.Fatal("deferred publication freed capacity")
	}
	raw := append([]byte{}, head.results["one-a1"]...)
	h.open(cfg)
	h.step()
	if h.get("two").Current() != nil {
		t.Fatal("restart lost reservation")
	}
	head.set(func(f *fake) { f.unreachable = true })
	if _, err := h.c.AckCache(publisher(h), "one", acknowledgment(first.Cache, "published")); err != nil {
		t.Fatal(err)
	}
	h.step()
	h.open(cfg)
	h.step()
	if h.get("two").Current() != nil || h.get("two").BlockedReason != BlockedCacheBackpressure {
		t.Fatal("acknowledgment freed an unconfirmed release")
	}
	assertPreservedCompilerResult(t, h, h.get("one"), raw)
	head.set(func(f *fake) { f.unreachable = false })
	h.step()
	h.step()
	if head.starts["two-a1"] != 1 || h.get("two").BlockedReason != "" || head.starts["one-a1"] != 1 {
		t.Fatal("cleanup did not unblock exactly one new attempt", head.starts)
	}
}

func TestCacheAdmissionCountsPreparationFailureAndDuplicateReleases(t *testing.T) {
	cfg := nativeConfig()
	cfg.MaxUnpublishedAttempts = 1
	cfg.CachePublicationWaitSeconds = 1
	head := machine("head", envA)
	h := start(t, cfg, head)
	h.submit(h.request("one"))
	h.submit(h.request("two"))
	h.step()
	head.cacheKindErrors = map[string]error{"profile": os.ErrNotExist}
	nativeEnd(head, "one-a1", true)
	h.step()
	h.now = h.now.Add(time.Second)
	h.step()
	first := h.get("one")
	if !first.Terminal() || !first.Attempts[0].CachePreparationPending || first.Cache != nil {
		t.Fatal("fixture did not retain failed preparation")
	}
	for _, host := range []string{"head", "worker-one", "worker-two"} {
		if err := h.store.AddPendingRelease("one-a1", host); err != nil {
			t.Fatal(err)
		}
	}
	active, damaged, err := h.store.Active()
	if err != nil {
		t.Fatal(err)
	}
	owned, err := h.c.unpublishedAttempts(active, damaged)
	if err != nil || len(owned) != 1 {
		t.Fatal("same attempt counted more than once", owned, err)
	}
	h.open(cfg)
	active, damaged, err = h.store.Active()
	if err != nil {
		t.Fatal(err)
	}
	owned, err = h.c.unpublishedAttempts(active, damaged)
	if err != nil || len(owned) != 1 {
		t.Fatal("restart lost preparation ownership", owned, err)
	}
}

func TestCacheAdmissionGlobalAcrossProjectsAndConcurrentSteps(t *testing.T) {
	cfg := nativeConfig()
	cfg.MaxUnpublishedAttempts = 2
	cfg.Projects["second"] = cfg.Projects["tauceti"]
	cfg.Projects["third"] = cfg.Projects["tauceti"]
	plain := cfg.Projects["tauceti"]
	plain.NativeCache = false
	cfg.Projects["plain"] = plain
	head := machine("head", envA)
	head.status.MaxRunningAttempts = 8
	secondHead := machine("second-head", envA)
	secondHead.status.MaxRunningAttempts = 8
	h := start(t, cfg, head, secondHead)
	h.agent.Projects = []string{"tauceti", "second", "third", "plain"}
	for i, p := range []string{"tauceti", "second", "third", "plain"} {
		r := h.request([]string{"one", "two", "three", "four"}[i])
		r.Project = p
		h.submit(r)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Go(func() { ; errs <- h.c.Step(t.Context()) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	count := func(name string) int { return head.starts[name] + secondHead.starts[name] }
	if count("one-a1") != 1 || count("two-a1") != 1 || count("three-a1") != 0 || count("four-a1") != 1 {
		t.Fatal("global bound or non-native exemption failed", head.starts)
	}
	if h.get("three").BlockedReason != BlockedCacheBackpressure {
		t.Fatal("no visible queued reason")
	}
	if _, err := h.c.Cancel(h.agent, "three"); err != nil {
		t.Fatal(err)
	}
	h.step()
	if h.get("three").State != StateCancelled || h.get("three").BlockedReason != "" {
		t.Fatal("backpressure prevented queued cancellation")
	}
}

func TestCacheAdmissionUnknownReleaseFailsClosed(t *testing.T) {
	cfg := nativeConfig()
	head := machine("head", envA)
	h := start(t, cfg, head)
	h.submit(h.request("one"))
	if err := h.store.AddPendingRelease("missing-a1", "retired-host"); err != nil {
		t.Fatal(err)
	}
	if err := h.c.Step(t.Context()); err == nil {
		t.Fatal("unknown release ownership accepted")
	}
	if h.get("one").Current() != nil || h.get("one").BlockedReason != BlockedCacheBackpressure {
		t.Fatal("unknown ownership did not block native admission")
	}
}

func TestCacheAdmissionDamagedPendingMarkerFailsClosed(t *testing.T) {
	cfg := nativeConfig()
	head := machine("head", envA)
	h := start(t, cfg, head)
	h.submit(h.request("one"))
	h.step()
	nativeEnd(head, "one-a1", true)
	h.step()
	h.submit(h.request("two"))
	if err := os.WriteFile(filepath.Join(h.store.requestDir("one"), "record.json"), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := h.c.Step(t.Context()); err == nil {
		t.Fatal("damaged ownership accepted")
	}
	if h.get("two").Current() != nil || h.get("two").BlockedReason != BlockedCacheBackpressure {
		t.Fatal("damaged ownership did not block admission")
	}
}

func TestCacheAdmissionConfigurationBounds(t *testing.T) {
	cfg := config()
	if err := cfg.Validate(); err != nil || cfg.MaxUnpublishedAttempts != 4 {
		t.Fatal(cfg.MaxUnpublishedAttempts, err)
	}
	for _, limit := range []int{-1, 1025} {
		cfg := config()
		cfg.MaxUnpublishedAttempts = limit
		if err := cfg.Validate(); err == nil {
			t.Fatal("invalid bound accepted", limit)
		}
	}
}

func TestCacheAdmissionReasonDoesNotReplaceFailure(t *testing.T) {
	h := start(t, nativeConfig(), machine("head", envA))
	r := h.submit(h.request("one"))
	r.Failure, r.Reason, r.Error = "infrastructure", "lost", "original attempt failed"
	if err := h.store.Save(r); err != nil {
		t.Fatal(err)
	}
	if err := h.c.setCacheBackpressure("one", true); err != nil {
		t.Fatal(err)
	}
	got := h.get("one")
	if got.Failure != r.Failure || got.Reason != r.Reason || got.Error != r.Error {
		t.Fatal("admission changed compiler evidence")
	}
	if err := h.c.setCacheBackpressure("one", false); err != nil {
		t.Fatal(err)
	}
	if got = h.get("one"); got.BlockedReason != "" || got.Error != r.Error {
		t.Fatal(got)
	}
}

func TestHeadRecoveryRequiresExplicitRecoveryAndConsumesAdmission(t *testing.T) {
	for _, code := range []int{0, 1} {
		t.Run(map[int]string{0: "passed compiler", 1: "failed compiler"}[code], func(t *testing.T) {
			cfg := nativeConfig()
			cfg.MaxUnpublishedAttempts = 1
			head, worker := machine("head", envA), machine("worker", envA)
			worker.status.MaxRunningAttempts = 0
			h := start(t, cfg, head, worker)
			first := h.request("one")
			h.workers(1)
			h.submit(first)
			h.submit(h.request("two"))
			h.step()
			failure := buildrun.FailureOutputs
			if code != 0 {
				failure = buildrun.FailureBuild
			}
			raw, err := json.Marshal(buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: "one-a1", State: StateFailed, Failure: failure, BuildExitCode: &code, Cleanup: false, HeadRecoveryRequired: true, Error: "retain metadata: no space left on device"})
			if err != nil {
				t.Fatal(err)
			}
			head.set(func(f *fake) { f.results["one-a1"] = raw; f.cacheError = errors.New("data filesystem full") })
			h.step()
			record := h.get("one")
			if record.State != StateFailed || !record.Attempts[0].HeadRecoveryRequired || record.Cache != nil || head.released["one-a1"] || !worker.released["one-a1"] {
				t.Fatal("recovery hold lost", record, head.released, worker.released)
			}
			assertPreservedCompilerResult(t, h, record, raw)
			h.open(cfg)
			h.now = h.now.Add(30 * 24 * time.Hour)
			h.step()
			if head.released["one-a1"] || head.starts["one-a2"] != 0 || h.get("two").Current() != nil || h.get("two").BlockedReason != BlockedCacheBackpressure {
				t.Fatal("restart, retry or expiry released recovery ownership")
			}
			if _, err := h.store.Load("one"); err != nil {
				t.Fatal("recovery request expired", err)
			}
			if h.sourceReleased("one") {
				t.Fatal("recovery source expired")
			}
			page, err := h.c.CacheFinalizations(publisher(h), 0)
			if err != nil || len(page.Jobs) != 0 {
				t.Fatal("recovery hold created publication authority", page, err)
			}
			active, damaged, err := h.store.Active()
			if err != nil {
				t.Fatal(err)
			}
			owned, err := h.c.unpublishedAttempts(active, damaged)
			if err != nil || len(owned) != 1 {
				t.Fatal(owned, err)
			}
		})
	}
}

func TestHeadRecoveryDoesNotRetryInfrastructureFailure(t *testing.T) {
	h := start(t, nativeConfig(), machine("head", envA))
	h.submit(h.request("one"))
	h.step()
	code := 1
	raw, _ := json.Marshal(buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: "one-a1", State: StateFailed, Failure: buildrun.FailureInfrastructure, Reason: buildrun.ReasonExecutor, BuildExitCode: &code, Cleanup: false, HeadRecoveryRequired: true})
	h.m["head"].set(func(f *fake) { f.results["one-a1"] = raw })
	h.step()
	h.step()
	r := h.get("one")
	if r.State != StateFailed || r.Retryable || len(r.Attempts) != 1 || !r.Attempts[0].HeadRecoveryRequired {
		t.Fatal("recovery outcome retried", r)
	}
}
