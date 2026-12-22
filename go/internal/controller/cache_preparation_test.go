package controller

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
)

func TestDeferredCachePreparationRepairsAfterRestartWithoutReopeningCompiler(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "compiler-failure"}[failed], func(t *testing.T) {
			cfg := nativeConfig()
			cfg.CachePublicationWaitSeconds = 30
			m := machine("head", envA)
			m.cacheKindErrors = map[string]error{"profile": errors.New("temporarily unavailable")}
			if failed {
				m.cacheKindErrors["profile"] = os.ErrNotExist
			}
			h := start(t, cfg, m)
			first := h.request("one")
			h.submit(first)
			h.submit(h.request("two"))
			h.step()
			code, state, failure, text := 0, StateSucceeded, "", ""
			if failed {
				code, state, failure, text = 1, StateFailed, buildrun.FailureBuild, "original compiler diagnostic"
			}
			raw, _ := json.Marshal(buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: "one-a1", State: state, Failure: failure, Error: text,
				BuildExitCode: &code, Cleanup: true, HeadRetained: true})
			m.set(func(f *fake) { f.results["one-a1"] = raw })
			h.step()
			r := h.get("one")
			deadline := r.Current().CachePublicationDeadline
			if r.Cache != nil || !r.Current().CachePreparationPending || !deadline.Equal(h.now.Add(30*time.Second)) {
				t.Fatal("preparation ownership/deadline missing", r)
			}
			cfg.CachePublicationWaitSeconds = 3600
			h.open(cfg)
			h.now = deadline.Add(-time.Second)
			h.step()
			if h.get("one").State != StateFinalizing {
				t.Fatal("deferred before deadline")
			}
			h.now = deadline
			h.step()
			r = h.get("one")
			if r.State != state || r.Error != text || r.Cache != nil || r.Current() != nil || !r.Attempts[0].CachePreparationPending {
				t.Fatal("original outcome changed or evidence escaped", r)
			}
			ended := r.Ended
			assertPreservedCompilerResult(t, h, r, raw)
			h.step()
			if m.starts["one-a1"] != 1 || m.starts["two-a1"] != 1 || m.released["one-a1"] {
				t.Fatal(m.starts, m.released)
			}
			page, err := h.c.CacheFinalizations(publisher(h), 0)
			if err != nil || len(page.Jobs) != 0 {
				t.Fatal("incomplete evidence became publisher authority", page, err)
			}
			if _, err := h.c.AckCache(publisher(h), "one", CacheAck{Attempt: "one-a1", Status: "published"}); !errors.Is(err, ErrConflict) {
				t.Fatal("accepted an incomplete evidence ack", err)
			}
			if err := h.c.expire(h.now.Add(30 * 24 * time.Hour)); err != nil {
				t.Fatal(err)
			}
			if _, err := h.store.Load("one"); err != nil {
				t.Fatal("repair request expired", err)
			}
			if h.sourceReleased("one") {
				t.Fatal("repair source expired")
			}
			if _, err := os.Stat(filepath.Join(h.store.ResultPath("one", 1), "build.log")); err != nil {
				t.Fatal("diagnostics lost", err)
			}
			h.open(cfg)
			delete(m.cacheKindErrors, "profile")
			h.step()
			r = h.get("one")
			if r.State != state || !r.Ended.Equal(ended) || r.Cache == nil || r.Cache.State != "pending" || r.Attempts[0].CachePreparationPending || r.Attempts[0].CachePreparationError != "" {
				t.Fatal("repair reopened or changed terminal result", r)
			}
			if !r.Attempts[0].CachePublicationDeadline.Equal(deadline) {
				t.Fatal("restart extended deadline")
			}
			assertPreservedCompilerResult(t, h, r, raw)
			page, err = h.c.CacheFinalizations(publisher(h), 0)
			if err != nil || len(page.Jobs) != 1 {
				t.Fatal("verified repair not publishable", page, err)
			}
			if _, err := h.c.AckCache(publisher(h), "one", acknowledgment(r.Cache, "published")); err != nil {
				t.Fatal(err)
			}
			h.open(cfg)
			h.step()
			r = h.get("one")
			if r.State != state || !m.released["one-a1"] || m.starts["one-a1"] != 1 {
				t.Fatal(r, m.starts, m.released)
			}
			assertPreservedCompilerResult(t, h, r, raw)
		})
	}
}

func TestCorruptPreservedCacheEvidenceStaysRetainedAndNeverPublishable(t *testing.T) {
	cfg := nativeConfig()
	cfg.CachePublicationWaitSeconds = 1
	m := machine("head", envA)
	m.cacheKindErrors = map[string]error{"profile": errors.New("unavailable")}
	h := start(t, cfg, m)
	h.submit(h.request("one"))
	h.step()
	nativeEnd(m, "one-a1", true)
	h.step()
	path := filepath.Join(h.store.ResultPath("one", 1), "lake-outputs.jsonl")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data[0] = 'x'
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(time.Second)
	h.step()
	delete(m.cacheKindErrors, "profile")
	h.open(cfg)
	h.step()
	r := h.get("one")
	if r.State != StateSucceeded || r.Cache != nil || !r.Attempts[0].CachePreparationPending || r.Attempts[0].CachePreparationError == "" || m.released["one-a1"] {
		t.Fatal("corrupt evidence released or became authority", r)
	}
	page, err := h.c.CacheFinalizations(publisher(h), 0)
	if err != nil || len(page.Jobs) != 0 {
		t.Fatal(page, err)
	}
	if m.starts["one-a1"] != 1 {
		t.Fatal("corruption caused another build")
	}
}

func TestFailedCompilerWithUnconfirmedCleanupCannotReleaseRetainedHead(t *testing.T) {
	cfg := nativeConfig()
	cfg.CachePublicationWaitSeconds = 1
	m := machine("head", envA)
	h := start(t, cfg, m)
	h.submit(h.request("one"))
	h.submit(h.request("two"))
	h.step()
	code := 1
	raw, _ := json.Marshal(buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: "one-a1", State: StateFailed, Failure: buildrun.FailureBuild,
		BuildExitCode: &code, Cleanup: false, HeadRetained: true, CleanupError: "unclassified cleanup failure"})
	m.set(func(f *fake) { f.results["one-a1"] = raw })
	h.step()
	h.now = h.now.Add(time.Hour)
	h.open(cfg)
	h.step()
	r := h.get("one")
	if r.State != StateFinalizing || r.Current() == nil || !r.Current().CachePreparationPending || r.Cache != nil ||
		m.released["one-a1"] || len(m.starts) != 1 {
		t.Fatal("unconfirmed cleanup released ownership", r, m.starts, m.released)
	}
	assertPreservedCompilerResult(t, h, r, raw)
}
