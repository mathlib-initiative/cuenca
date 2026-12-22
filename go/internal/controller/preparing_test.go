package controller

import (
	"bytes"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/identity"
	"github.com/mathlib-initiative/cuenca/go/internal/preparation"
)

func (f *fake) prepGone(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.prepReleased[name]
}

// A source refusal ends the request; the commit is not a pinned source.
func TestSourceRefusalIsFinal(t *testing.T) {
	m1 := machine("m1", envA)
	m1.prepareResult = &preparation.Result{State: preparation.Failed, Reason: preparation.ReasonSource, Message: "not a pinned commit"}
	h := start(t, config(), m1)
	h.submit(h.request("r"))
	h.step()
	r := h.get("r")
	if r.State != StateFailed || r.Failure != FailurePreparation || r.Reason != preparation.ReasonSource || r.Retryable || len(r.Preparations) != 1 || len(r.Attempts) != 0 {
		t.Fatalf("%+v", r)
	}
	var log bytes.Buffer
	if err := h.c.Log(h.agent, "r", &log); err != nil || !strings.Contains(log.String(), "preparation log of r-p1") {
		t.Fatalf("log %q %v", log.String(), err)
	}
	h.step()
	if !m1.prepGone("r-p1") {
		t.Fatal("the failed preparation was not released")
	}
}

// An infrastructure failure takes another preparation, up to MaxPreparationTries.
func TestInfrastructureFailureIsPreparedAgainWithinTheBound(t *testing.T) {
	m1 := machine("m1", envA)
	m1.prepareResult = &preparation.Result{State: preparation.Failed, Reason: preparation.ReasonInfrastructure, Message: "fetch failed"}
	cfg := config()
	cfg.MaxPreparationTries = 2
	h := start(t, cfg, m1)
	h.submit(h.request("r"))
	h.step()
	if r := h.get("r"); r.State != StateQueued || len(r.Preparations) != 1 || r.Preparations[0].Outcome != PreparationFailed {
		t.Fatalf("%+v", r)
	}
	m1.set(func(f *fake) { f.prepareResult = nil })
	h.step()
	if r := h.get("r"); r.State != StateRunning || len(r.Preparations) != 2 || r.Source == nil || r.Source.Preparation != "r-p2" {
		t.Fatalf("%+v", r)
	}
	if !m1.prepGone("r-p1") || m1.prepGone("r-p2") {
		t.Fatal("releases: the failed one goes, the current source stays")
	}

	// A request whose every preparation fails ends retryable.
	m1.set(func(f *fake) {
		f.prepareResult = &preparation.Result{State: preparation.Failed, Reason: preparation.ReasonInfrastructure}
	})
	h.submit(h.request("s"))
	h.step()
	h.step()
	if r := h.get("s"); r.State != StateFailed || r.Failure != FailurePreparation || !r.Retryable || len(r.Preparations) != 2 {
		t.Fatalf("%+v", r)
	}
}

// A host without a free preparation place (429) is waited for, past the
// grace of a lost answer, until the preparation's bound.
func TestBusyHostIsWaitedFor(t *testing.T) {
	m1 := machine("m1", envA)
	m1.prepareError = ErrBusy
	h := start(t, config(), m1)
	h.submit(h.request("r"))
	h.step()
	h.now = h.now.Add(10 * time.Minute)
	h.step()
	if r := h.get("r"); r.State != StatePreparing || len(r.Preparations) != 1 || r.Preparations[0].Accepted {
		t.Fatalf("%+v", r)
	}
	m1.set(func(f *fake) { f.prepareError = nil })
	h.step()
	if r := h.get("r"); r.State != StateRunning || len(r.Preparations) != 1 {
		t.Fatalf("%+v", r)
	}
	m1.set(func(f *fake) { f.prepareError = ErrBusy })
	h.submit(h.request("s"))
	h.step()
	h.now = h.now.Add(time.Hour)
	h.step()
	if r := h.get("s"); len(r.Preparations) < 1 || r.Preparations[0].Outcome != PreparationAbandoned {
		t.Fatalf("past the bound: %+v", r)
	}
}

// A cancel stops a running preparation; the request ends cancelled and the
// preparation is released.
func TestCancelWhilePreparing(t *testing.T) {
	m1 := machine("m1", envA)
	m1.prepareHold = true
	h := start(t, config(), m1)
	h.submit(h.request("r"))
	h.step()
	if r := h.get("r"); r.State != StatePreparing || !r.Preparations[0].Accepted {
		t.Fatalf("%+v", r)
	}
	if _, err := h.c.Cancel(h.agent, "r"); err != nil {
		t.Fatal(err)
	}
	h.step()
	h.step()
	r := h.get("r")
	if r.State != StateCancelled || r.Preparations[0].Outcome != PreparationCancelled || len(r.Attempts) != 0 {
		t.Fatalf("%+v", r)
	}
	if !m1.prepGone("r-p1") {
		t.Fatal("the cancelled preparation was not released")
	}
}

// The current policy is checked again before the preparation and before the
// placement.
func TestRevocationBeforePreparationAndBeforePlacement(t *testing.T) {
	m1 := machine("m1", envA)
	h := start(t, config(), m1)
	allowed := false
	h.c.SetAccess(func(principal, owner, project string, patches bool) bool { return allowed })
	h.submit(h.request("r"))
	h.step()
	if r := h.get("r"); r.State != StateFailed || r.Failure != FailureAuthorization || len(r.Preparations) != 0 {
		t.Fatalf("before the preparation: %+v", r)
	}

	allowed = true
	m1.set(func(f *fake) { f.prepareHold = true })
	h.submit(h.request("s"))
	h.step()
	m1.finishPreparation("s-p1", preparation.Result{State: preparation.Succeeded, Toolchain: pin, ToolchainSHA256: fixtureToolchains(envA)[pin].SHA256, SourceSHA256: sourceA, SourceBytes: 100})
	allowed = false
	h.step()
	r := h.get("s")
	if r.State != StateFailed || r.Failure != FailureAuthorization || len(r.Attempts) != 0 || r.SourceSHA256 != sourceA {
		t.Fatalf("before the placement: %+v", r)
	}
	if !m1.prepGone("s-p1") {
		t.Fatal("the source of a revoked request was not released")
	}
}

// A machine that lost the prepared source makes the request prepare again;
// the new source must have the first one's digest.
func TestLostSourceIsPreparedAgainWithTheSameDigest(t *testing.T) {
	m1 := machine("m1", envA)
	lose := true
	m1.onStage = func() {
		if lose {
			lose = false
			m1.set(func(f *fake) { f.sourceLost = true })
		}
	}
	h := start(t, config(), m1)
	h.submit(h.request("r"))
	h.step()
	if r := h.get("r"); r.State != StateQueued || r.Source != nil || len(r.Attempts) != 0 || r.SourceSHA256 != sourceA {
		t.Fatalf("%+v", r)
	}
	h.step()
	if r := h.get("r"); r.State != StateRunning || len(r.Preparations) != 2 || r.Current().Machine != "m1" {
		t.Fatalf("%+v", r)
	}
	if !m1.prepGone("r-p1") {
		t.Fatal("the lost source's preparation was not released")
	}

	// Another digest the second time fails the request.
	lose = true
	m1.set(func(f *fake) {
		f.prepareResult = nil
	})
	h.submit(h.request("s"))
	h.step()
	m1.set(func(f *fake) {
		f.prepareResult = &preparation.Result{State: preparation.Succeeded, Toolchain: pin, ToolchainSHA256: fixtureToolchains(envA)[pin].SHA256, SourceSHA256: strings.Repeat("e", 64), SourceBytes: 100}
	})
	h.step()
	if r := h.get("s"); r.State != StateFailed || !strings.Contains(r.Error, "another source") || len(r.Attempts) != 0 {
		t.Fatalf("%+v", r)
	}
}

// The source stays while the request runs and goes when it has ended.
func TestSourceIsReleasedAfterTheRequestEnds(t *testing.T) {
	m1 := machine("m1", envA)
	h := start(t, config(), m1)
	h.submit(h.request("r"))
	h.step()
	h.step()
	if h.get("r").State != StateRunning || m1.prepGone("r-p1") {
		t.Fatal("the source of a running request was released")
	}
	m1.end("r-a1", "succeeded", "", "")
	h.step()
	if h.get("r").State != StateSucceeded || !m1.prepGone("r-p1") {
		t.Fatal("the source of an ended request stays")
	}
}

// A retry after an infrastructure failure prepares on a machine that neither
// prepared nor ran an attempt.
func TestRetryPreparesOnAnotherMachine(t *testing.T) {
	m1, m2 := machine("m1", envA), machine("m2", envA)
	h := start(t, config(), m1, m2)
	h.submit(h.request("r"))
	h.step()
	first := h.get("r").Current().Machine
	h.m[first].end("r-a1", "failed", "infrastructure", "executor")
	h.step()
	r := h.get("r")
	if len(r.Preparations) != 2 || r.Preparations[1].Machine == first || r.Current() == nil || r.Current().Machine == first {
		t.Fatalf("%+v", r)
	}
	if !h.m[first].prepGone("r-p1") {
		t.Fatal("the moved source was not released")
	}
}

// A prepared source waits behind its machine's queue, so the next preparation
// goes to the machine with the shorter queue, not to the first name.
func TestPreparationCountsTheSourcesThatWait(t *testing.T) {
	m1, m2 := machine("m1", envA), machine("m2", envA)
	m1.status.Attempts, m1.status.MaxRunningAttempts = 1, 1
	m2.status.Attempts, m2.status.MaxRunningAttempts = 1, 1
	h := start(t, config(), m1, m2)
	h.submit(h.request("r1"))
	h.step()
	h.step()
	if r := h.get("r1"); r.Source == nil || r.Source.Machine != "m1" || r.Current() != nil {
		t.Fatalf("r1 does not wait on m1: %+v", r)
	}
	h.submit(h.request("r2"))
	h.step()
	if r := h.get("r2"); len(r.Preparations) != 1 || r.Preparations[0].Machine != "m2" {
		t.Fatalf("r2 is not prepared on m2: %+v", r.Preparations)
	}
}

// A source that waits on a busy machine moves to an idle head: the move
// prepares it there in the same step, and costs no preparation try.
func TestAWaitingSourceMovesToAnIdleHead(t *testing.T) {
	m1, m2, m3 := machine("m1", envA), machine("m2", envA), machine("m3", envA)
	m1.status.Attempts, m1.status.MaxRunningAttempts = 1, 1
	m2.status.Attempts, m2.status.MaxRunningAttempts = 1, 1
	m3.status.MaxPreparations = 0
	cfg := config()
	cfg.MaxPreparationTries = 2
	h := start(t, cfg, m1, m2, m3)
	h.submit(h.request("r"))
	h.step()
	h.step()
	if r := h.get("r"); r.Source == nil || r.Source.Machine != "m1" || r.Current() != nil {
		t.Fatalf("the source does not wait on m1: %+v", r)
	}
	// m3 becomes idle; its first preparation fails.
	m3.set(func(f *fake) {
		f.status.MaxPreparations = 2
		f.prepareResult = &preparation.Result{State: preparation.Failed, Reason: preparation.ReasonInfrastructure}
	})
	h.step()
	r := h.get("r")
	if len(r.Preparations) != 2 || !r.Preparations[0].Moved || r.Preparations[1].Machine != "m3" || r.Source != nil {
		t.Fatalf("the source did not move to m3: %+v", r.Preparations)
	}
	if !h.m["m1"].prepGone("r-p1") {
		t.Fatal("the moved source was not released")
	}
	// The failed preparation on m3 is the first try of two: the request prepares again.
	h.step()
	if r := h.get("r"); r.State == StateFailed || r.Preparations[1].Outcome != PreparationFailed {
		t.Fatalf("the move counted as a try: %+v", r)
	}
}

func TestASessionBuildDoesNotMoveToAnIdleHead(t *testing.T) {
	m1, m2 := machine("m1", envA), machine("m2", envA)
	m1.status.Attempts, m1.status.MaxRunningAttempts = 1, 1
	m2.status.MaxPreparations = 0
	h := start(t, config(), m1, m2)
	user := identity.Caller{Kind: identity.KindGitHubSession, Scope: identity.ScopeCLI, Principal: "agent", Owner: "github:user:1", Projects: []string{"tauceti"}}
	if _, _, err := h.c.OpenSession(user, "s1", "tauceti"); err != nil {
		t.Fatal(err)
	}
	r := h.request("r")
	r.Session = "s1"
	if _, _, err := h.c.Submit(user, r); err != nil {
		t.Fatal(err)
	}
	h.step()
	h.step()
	m2.set(func(f *fake) { f.status.MaxPreparations = 2 })
	h.step()
	h.step()
	got, err := h.store.Load("r")
	if err != nil {
		t.Fatal(err)
	}
	if got.Source == nil || got.Source.Machine != "m1" || len(got.Preparations) != 1 {
		t.Fatalf("the session's build left m1: %+v", got)
	}
}

func TestPreparedSourceSelectsToolchainAndUnsupportedHasNoAttempt(t *testing.T) {
	for _, selected := range []string{pin, "leanprover/lean4:v4.37.0-rc2", "leanprover/lean4:v4.30.0"} {
		t.Run(selected, func(t *testing.T) {
			cfg := config()
			second := "leanprover/lean4:v4.37.0-rc2"
			cfg.Toolchains[second] = buildcontext.ToolchainEntry{CacheKey: "leanprover--lean4---v4.37.0-rc2_amd64", SHA256: strings.Repeat("e", 64)}
			m := machine("m1", envA)
			m.status.Toolchains = cfg.Toolchains
			m.prepareResult = &preparation.Result{State: preparation.Succeeded, Toolchain: selected, ToolchainSHA256: cfg.Toolchains[selected].SHA256, SourceSHA256: sourceA, SourceBytes: 100}
			h := start(t, cfg, m)
			h.submit(h.request("multi"))
			if r := h.get("multi"); r.Toolchain != "" {
				t.Fatal("submission selected a toolchain", r)
			}
			h.step()
			r := h.get("multi")
			if entry, ok := cfg.Toolchains[selected]; ok {
				if r.State != StateRunning || len(r.Attempts) != 1 || r.Toolchain != selected || r.CacheKey != entry.CacheKey || r.ToolchainSHA256 != entry.SHA256 || r.Attempts[0].ToolchainSHA256 != entry.SHA256 {
					t.Fatalf("%+v", r)
				}
			} else {
				if r.State != StateFailed || len(r.Attempts) != 0 || r.Retryable || r.Code != "toolchain_unsupported" || r.Reason != "source" {
					t.Fatalf("%+v", r)
				}
				h.step()
				if !m.prepGone("multi-p1") {
					t.Fatal("unsupported source was not released")
				}
			}
		})
	}
}

func TestNativePlacementWaitsForSameKeyAndRunsAnotherKey(t *testing.T) {
	cfg := config()
	project := cfg.Projects["tauceti"]
	project.NativeCache = true
	cfg.Projects["tauceti"] = project
	cfg.Projects["second"] = project
	cfg.Projects["third"] = project
	second := "leanprover/lean4:v4.37.0-rc2"
	cfg.Toolchains[second] = buildcontext.ToolchainEntry{CacheKey: "rc2_amd64", SHA256: strings.Repeat("e", 64)}
	m := machine("m1", envA)
	m.status.Toolchains = cfg.Toolchains
	m.status.MaxRunningAttempts = 2
	h := start(t, cfg, m)
	h.agent.Projects = []string{"tauceti", "second", "third"}
	h.submit(h.request("first"))
	same := h.request("same")
	same.Project = "second"
	h.submit(same)
	h.step()
	if h.get("first").Current() == nil || len(h.get("same").Attempts) != 0 {
		t.Fatal("same-key request consumed an attempt")
	}
	m.prepareResult = &preparation.Result{State: preparation.Succeeded, Toolchain: second, ToolchainSHA256: cfg.Toolchains[second].SHA256, SourceSHA256: sourceA, SourceBytes: 100}
	other := h.request("other")
	other.Project = "third"
	h.submit(other)
	h.step()
	if h.get("other").Current() == nil || len(h.get("same").Attempts) != 0 {
		t.Fatal("different key did not run alongside the first")
	}
	nativeEnd(m, "first-a1", true)
	h.step()
	if _, err := h.c.AckCache(publisher(h), "first", acknowledgment(h.get("first").Cache, "published")); err != nil {
		t.Fatal(err)
	}
	h.step()
	h.step()
	if a := h.get("same").Current(); a == nil || a.Name != "same-a1" {
		t.Fatalf("waiting request did not start its first attempt: %+v", h.get("same"))
	}
}

func TestChangedArchiveReleasesTheNewPreparation(t *testing.T) {
	m := machine("m1", envA)
	m.onStage = func() { m.set(func(f *fake) { f.sourceLost = true }) }
	h := start(t, config(), m)
	h.submit(h.request("r"))
	h.step()
	m.onStage = nil
	entry := h.c.config.Toolchains[pin]
	entry.SHA256 = strings.Repeat("e", 64)
	h.c.config.Toolchains[pin] = entry
	m.status.Toolchains[pin] = entry
	h.step()
	h.step()
	if r := h.get("r"); r.State != StateFailed || !strings.Contains(r.Error, "toolchain changed") || !m.prepGone("r-p2") {
		t.Fatalf("new preparation not released: %+v", r)
	}
}

func TestPreparedSourceRequiresMatchingArchive(t *testing.T) {
	for _, digest := range []string{"", strings.Repeat("f", 64)} {
		m := machine("m1", envA)
		m.prepareResult = &preparation.Result{State: preparation.Succeeded, Toolchain: pin, ToolchainSHA256: digest, SourceSHA256: sourceA, SourceBytes: 100}
		h := start(t, config(), m)
		h.submit(h.request("wrong-pin"))
		h.step()
		if r := h.get("wrong-pin"); r.State != StateFailed || len(r.Attempts) != 0 || r.Source != nil || !r.Retryable {
			t.Fatalf("accepted missing or changed archive: %+v", r)
		}
	}
}
