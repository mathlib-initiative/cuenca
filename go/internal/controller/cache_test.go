package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
)

func (f *fake) CacheFile(_ context.Context, _ string, kind string, w io.Writer) error {
	if err := f.cacheKindErrors[kind]; err != nil {
		return err
	}
	if f.cacheError != nil {
		return f.cacheError
	}
	if kind == "outputs" {
		_, err := io.WriteString(w, "\"2026-03-17\"\n")
		return err
	}
	if kind != "profile" {
		return errors.New("wrong kind")
	}
	return json.NewEncoder(w).Encode(buildcontext.CacheProfile{CacheKey: envA, Directory: "/state/native-cache", Config: "/config/cache.toml", ConfigSHA256: envB, Service: "cache", Scope: "cuenca/rh/" + envA, Mappings: []buildcontext.CacheMapping{}})
}

func nativeConfig() Config {
	cfg := config()
	p := cfg.Projects["tauceti"]
	p.NativeCache = true
	cfg.Projects["tauceti"] = p
	return cfg
}

func TestCleanProjectRunsFreshAndRetainsNativeOutput(t *testing.T) {
	cfg := nativeConfig()
	p := cfg.Projects["tauceti"]
	p.WorkerCache = true
	cfg.Projects["tauceti"] = p
	m := machine("head", envA)
	h := start(t, cfg, m)
	r := h.request("clean")
	r.CleanProject = true
	h.submit(r)
	ordinary := r
	ordinary.CleanProject = false
	if _, _, err := h.c.Submit(h.agent, ordinary); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed clean_project: %v", err)
	}
	h.step()
	spec := m.specs["clean-a1"]
	if !spec.CleanProject || !spec.Publish {
		t.Fatalf("clean native attempt: %+v", spec)
	}
	nativeEnd(m, "clean-a1", true)
	h.step()
	got := h.get("clean")
	if got.State != StateFinalizing || got.Cache == nil || !got.Cache.CleanProject {
		t.Fatalf("clean output did not proceed to publication: %+v", got)
	}
}

func TestCleanProjectRejectsIncompatibleBuilds(t *testing.T) {
	for name, change := range map[string]func(*Project){
		"native cache disabled": func(p *Project) { p.NativeCache, p.WorkerCache = false, false },
		"worker cache disabled": func(p *Project) { p.WorkerCache = false },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := nativeConfig()
			p := cfg.Projects["tauceti"]
			p.WorkerCache = true
			change(&p)
			cfg.Projects["tauceti"] = p
			h := start(t, cfg, machine("head", envA))
			r := h.request("clean")
			r.CleanProject = true
			if _, _, err := h.c.Submit(h.agent, r); !errors.Is(err, ErrRefused) {
				t.Fatalf("incompatible clean_project: %v", err)
			}
		})
	}
}

func TestPendingPagesPassRetryableAndLargeJobs(t *testing.T) {
	p := Principal{CachePublisher: true, Projects: []string{"pkg"}}
	var active []Record
	for i := 1; i <= 300; i++ {
		job := &CacheFinalization{RequestID: fmt.Sprint(i), State: "pending"}
		if i == 150 {
			job.Result = json.RawMessage(`"` + strings.Repeat("<", 1<<20-2) + `"`)
		}
		active = append(active, Record{Sequence: uint64(i), Request: Request{Project: "pkg"}, Cache: job})
	}
	var after uint64
	seen := 0
	for {
		page, err := pendingPage(active, p, after)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(page)
		if err != nil || len(raw)+1 > CachePageBytes || len(page.Jobs) > CachePageJobs {
			t.Fatalf("invalid page: %d bytes, %d jobs, %v", len(raw), len(page.Jobs), err)
		}
		for _, job := range page.Jobs {
			seen++
			if job.RequestID != fmt.Sprint(seen) {
				t.Fatalf("job %s at position %d", job.RequestID, seen)
			}
		}
		if page.Next == 0 {
			break
		}
		// Keep the first job pending for retry, and acknowledge the rest.
		for i := 1; i < seen; i++ {
			active[i].Cache.State = "published"
		}
		after = page.Next
	}
	if seen != len(active) {
		t.Fatalf("only reached %d of %d jobs", seen, len(active))
	}
	after = 0
	page, err := pendingPage(active, p, after)
	if err != nil || len(page.Jobs) == 0 || page.Jobs[0].RequestID != "1" {
		t.Fatal("retryable job missing from next pass", err)
	}
}

func nativeEnd(f *fake, name string, cleanup bool) {
	zero := 0
	raw, _ := json.Marshal(buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: name, State: StateSucceeded, BuildExitCode: &zero, Cleanup: cleanup, HeadRetained: true})
	f.set(func(f *fake) { f.results[name] = raw })
}
func publisher(h *harness) Principal {
	return Principal{Name: CachePublisherName, CachePublisher: true, Projects: []string{"tauceti"}}
}

// internalAgent is an internal principal that is not the cache publisher.
func internalAgent() Principal {
	return Principal{Name: "agent", Projects: []string{"tauceti"}}
}
func acknowledgment(job *CacheFinalization, status string) CacheAck {
	a := CacheAck{Attempt: job.Attempt, SourceSHA256: job.SourceSHA256, CacheKey: job.CacheKey, OutputsSHA256: job.OutputsSHA256, ProfileSHA256: job.ProfileSHA256, Status: status}
	if status == "published" {
		a.AcceptedMapSHA256 = envA
		a.PublicationSHA256 = envB
		a.PublishedProfileSHA256 = envB
	}
	return a
}

func TestNativeCacheFinalizationSurvivesRestartAndBlocksNextRequest(t *testing.T) {
	m := machine("head", envA)
	h := start(t, nativeConfig(), m)
	h.submit(h.request("one"))
	h.submit(h.request("two"))
	h.step()
	if len(m.starts) != 1 || !m.specs["one-a1"].Publish {
		t.Fatal(m.starts, m.specs)
	}
	nativeEnd(m, "one-a1", true)
	h.step()
	r := h.get("one")
	if r.State != StateFinalizing || r.Cache == nil || r.Cache.State != "pending" || m.released["one-a1"] {
		t.Fatal(r, m.released)
	}
	if h.get("two").Current() != nil {
		t.Fatal("next request started before publication")
	}
	h.open(nativeConfig())
	h.now = h.now.Add(time.Minute)
	h.step()
	if len(m.starts) != 1 || h.get("one").State != StateFinalizing {
		t.Fatal("restart/deadline retried compilation")
	}
	page, err := h.c.CacheFinalizations(publisher(h), 0)
	if err != nil || len(page.Jobs) != 1 {
		t.Fatal(page, err)
	}
	var evidence bytes.Buffer
	if err = h.c.CacheEvidence(publisher(h), "one", "outputs", &evidence); err != nil || evidence.String() != "\"2026-03-17\"\n" {
		t.Fatal(evidence.String(), err)
	}
	retry := acknowledgment(r.Cache, "retryable")
	retry.Error = "upload unavailable"
	if _, err = h.c.AckCache(publisher(h), "one", retry); err != nil {
		t.Fatal(err)
	}
	h.step()
	if h.get("one").Cache.Error != "upload unavailable" || len(m.starts) != 1 {
		t.Fatal("retry changed compiler outcome")
	}
	ack := acknowledgment(r.Cache, "published")
	if _, err = h.c.AckCache(publisher(h), "one", ack); err != nil {
		t.Fatal(err)
	}
	if _, err = h.c.AckCache(publisher(h), "one", ack); err != nil {
		t.Fatal("ack is not idempotent", err)
	}
	h.open(nativeConfig())
	h.step()
	if h.get("one").State != StateSucceeded || !m.released["one-a1"] || m.starts["one-a1"] != 1 {
		t.Fatal(h.get("one"), m.starts, m.released)
	}
	h.step()
	if m.starts["two-a1"] != 1 {
		t.Fatal("next request did not start", m.starts)
	}
	if _, err = h.c.AckCache(publisher(h), "one", ack); err != nil {
		t.Fatal("completed ack retry failed", err)
	}
}

func TestNativeCacheEvidenceFailureDefersOnlyAfterCleanup(t *testing.T) {
	for _, cleanup := range []bool{true, false} {
		t.Run(map[bool]string{true: "copy", false: "cleanup"}[cleanup], func(t *testing.T) {
			m := machine("head", envA)
			m.cacheError = errors.New("evidence unavailable")
			h := start(t, nativeConfig(), m)
			h.submit(h.request("one"))
			h.submit(h.request("two"))
			h.step()
			nativeEnd(m, "one-a1", cleanup)
			h.step()
			h.now = h.now.Add(48 * time.Hour)
			h.step()
			want := StateFinalizing
			if cleanup {
				want = StateSucceeded
			}
			if r := h.get("one"); r.State != want || r.Cache != nil || r.Attempts[0].CachePreparationError == "" || m.released["one-a1"] {
				t.Fatal(r, m.starts, m.released)
			}
			if !cleanup && len(m.starts) != 1 {
				t.Fatal("uncertain cleanup released capacity", m.starts)
			}
			if cleanup {
				m.cacheError = nil
				h.step()
				if h.get("one").Cache == nil {
					t.Fatal("copy did not recover")
				}
			}
		})
	}
}

func TestNativeBuildFailurePublishesPartialOutputsWithoutChangingOutcome(t *testing.T) {
	m := machine("head", envA)
	h := start(t, nativeConfig(), m)
	h.submit(h.request("one"))
	h.step()
	if !m.specs["one-a1"].Publish {
		t.Fatal("native attempt does not publish, so it keeps no failed head")
	}
	exit := 1
	raw, _ := json.Marshal(buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: "one-a1", State: StateFailed, Failure: buildrun.FailureBuild, BuildExitCode: &exit, Cleanup: true, HeadRetained: true})
	m.set(func(f *fake) { f.results["one-a1"] = raw })
	h.step()
	r := h.get("one")
	if r.State != StateFinalizing || r.Cache == nil || m.released["one-a1"] {
		t.Fatal(r)
	}
	if _, err := h.c.AckCache(publisher(h), "one", acknowledgment(r.Cache, "published")); err != nil {
		t.Fatal(err)
	}
	h.step()
	r = h.get("one")
	if r.State != StateFailed || r.Failure != buildrun.FailureBuild || !m.released["one-a1"] || m.starts["one-a1"] != 1 {
		t.Fatal(r)
	}
}

func TestNativeInfrastructureFailureSkipsCachePublication(t *testing.T) {
	cfg := nativeConfig()
	cfg.MaxAttempts = 1
	m := machine("head", envA)
	h := start(t, cfg, m)
	h.submit(h.request("one"))
	h.step()
	m.end("one-a1", StateFailed, buildrun.FailureInfrastructure, buildrun.ReasonSetup)
	h.step()
	r := h.get("one")
	if r.State != StateFailed || r.Cache != nil || !m.released["one-a1"] {
		t.Fatal(r)
	}
}

func TestNativeAcknowledgmentAuthorizationPinsAndHTTP(t *testing.T) {
	m := machine("head", envA)
	h := start(t, nativeConfig(), m)
	h.submit(h.request("one"))
	h.step()
	nativeEnd(m, "one-a1", true)
	h.step()
	job := h.get("one").Cache
	ack := acknowledgment(job, "published")
	if _, err := h.c.AckCache(internalAgent(), "one", ack); !errors.Is(err, ErrForbidden) {
		t.Fatal(err)
	}
	wrong := ack
	wrong.SourceSHA256 = envB
	if _, err := h.c.AckCache(publisher(h), "one", wrong); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	wrong = ack
	wrong.PublicationSHA256 = ""
	if _, err := h.c.AckCache(publisher(h), "one", wrong); !errors.Is(err, ErrRefused) {
		t.Fatal(err)
	}
	foreign := publisher(h)
	foreign.Projects = []string{"elsewhere"}
	page, err := h.c.CacheFinalizations(foreign, 0)
	if err != nil || len(page.Jobs) != 0 {
		t.Fatal(page, err)
	}
	api := API{Controller: h.c, Store: h.store, Role: headerRole, Publisher: publisher(h),
		Observer: &Principal{Name: ObserverName, Observer: true, Projects: []string{"tauceti"}}}
	handler, err := api.Handler()
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		role, query  string
		status, jobs int
	}{
		{servicetls.RoleObserver, "", 403, 0},
		{servicetls.RoleCache, "", 200, 1},
		{servicetls.RoleCache, "?after=0", 200, 1},
		{servicetls.RoleCache, fmt.Sprintf("?after=%d", h.get("one").Sequence), 200, 0},
	} {
		req := httptest.NewRequest("GET", "/v1/cache-finalizations"+test.query, nil)
		req.Header.Set("Test-Role", test.role)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != test.status {
			t.Fatal(w.Code, w.Body.String())
		}
		if w.Code == 200 {
			var page CachePage
			if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || page.Jobs == nil || len(page.Jobs) != test.jobs || page.Next != 0 {
				t.Fatalf("finalizations %q: %s", test.query, w.Body.String())
			}
		}
	}
	data, _ := json.Marshal(ack)
	req := httptest.NewRequest("POST", "/v1/requests/one/cache/ack", bytes.NewReader(data))
	req.Header.Set("Test-Role", servicetls.RoleCache)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	wrong = ack
	wrong.AcceptedMapSHA256 = envB
	if _, err = h.c.AckCache(publisher(h), "one", wrong); !errors.Is(err, ErrConflict) {
		t.Fatal("different repeated receipt accepted", err)
	}
}

func TestCancelDuringFinalizationKeepsWorkersUntilPublished(t *testing.T) {
	head, worker := machine("head", envA), machine("worker", envA)
	worker.status.MaxRunningAttempts = 0
	h := start(t, nativeConfig(), head, worker)
	request := h.request("one")
	h.workers(1)
	h.submit(request)
	h.step()
	nativeEnd(head, "one-a1", true)
	h.step()
	before := h.get("one")
	if len(before.Current().Workers) != 1 {
		t.Fatal(before)
	}
	if _, err := h.c.Cancel(h.agent, "one"); err != nil {
		t.Fatal(err)
	}
	h.step()
	pending := h.get("one")
	if pending.State != StateFinalizing || !pending.CancelRequested || head.released["one-a1"] || head.cancelled["one-a1"] {
		t.Fatal(pending)
	}
	active, _, err := h.store.Active()
	if err != nil {
		t.Fatal(err)
	}
	statuses := h.c.poll(t.Context())
	free := freeCapacity(statuses, active, nil)
	if free["worker"].slots != worker.status.MaxSlots-pending.Current().WorkerSlots {
		t.Fatal("worker capacity was released before publication", free["worker"])
	}
	if _, err = h.c.AckCache(publisher(h), "one", acknowledgment(pending.Cache, "published")); err != nil {
		t.Fatal(err)
	}
	h.step()
	if h.get("one").State != StateSucceeded || !head.released["one-a1"] {
		t.Fatal(h.get("one"))
	}
}

func TestNativeFinalizationRejectsMissingOrNonzeroSuccessExit(t *testing.T) {
	nonzero := 1
	for _, code := range []*int{nil, &nonzero} {
		m := machine("head", envA)
		h := start(t, nativeConfig(), m)
		h.submit(h.request("one"))
		h.step()
		raw, _ := json.Marshal(buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: "one-a1", State: StateSucceeded, Cleanup: true, HeadRetained: true, BuildExitCode: code})
		m.set(func(f *fake) { f.results["one-a1"] = raw })
		h.step()
		r := h.get("one")
		if r.State != StateFinalizing || r.Cache != nil || r.Error == "" || m.released["one-a1"] {
			t.Fatal(r)
		}
	}
}

func TestNativeCompilerFailureWithoutMapDoesNotBlockQueue(t *testing.T) {
	m := machine("head", envA)
	h := start(t, nativeConfig(), m)
	h.submit(h.request("one"))
	h.step()
	exit := 1
	raw, _ := json.Marshal(buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: "one-a1", State: StateFailed, Failure: buildrun.FailureBuild, BuildExitCode: &exit, Cleanup: true, HeadRetained: true})
	m.set(func(f *fake) { f.results["one-a1"] = raw; f.cacheError = os.ErrNotExist })
	h.step()
	r := h.get("one")
	if r.State != StateFailed || r.Cache != nil || !m.released["one-a1"] {
		t.Fatal(r)
	}
}

// The controller asks the head for a seal when the cache service accepted
// the attempt's publication, and not before. The host decides from its own
// record whether the build can be a template (hostservice sealScope), so a
// build of a named target and a failed build get the same question. The
// release itself happens in every case, and the host's answer goes into the
// record of the attempt.
func TestReleaseAsksForASealAfterAnAcceptedPublication(t *testing.T) {
	zero, one := 0, 1
	succeeded := buildrun.Result{State: StateSucceeded, BuildExitCode: &zero, Cleanup: true, HeadRetained: true}
	failed := buildrun.Result{State: StateFailed, Failure: buildrun.FailureBuild, BuildExitCode: &one, Cleanup: true, HeadRetained: true}
	for name, c := range map[string]struct {
		targets []string
		result  buildrun.Result
	}{
		"full build":   {nil, succeeded},
		"named target": {[]string{"TauCeti"}, succeeded},
		"failed build": {nil, failed},
	} {
		t.Run(name, func(t *testing.T) {
			m := machine("head", envA)
			m.seal = TemplateSeal{Reason: "the host's reason for no template"}
			if name == "full build" {
				m.seal = TemplateSeal{Template: &MachineTemplate{ID: "one-a1", Project: "rh", SealedAt: time.Unix(1700000000, 0).UTC()}}
			}
			h := start(t, nativeConfig(), m)
			r := h.request("one")
			r.Targets = c.targets
			h.submit(r)
			h.step()
			c.result.AttemptID = "one-a1"
			raw, _ := json.Marshal(c.result)
			m.set(func(f *fake) { f.results["one-a1"] = raw })
			h.step()
			record := h.get("one")
			if record.Cache == nil || m.released["one-a1"] || len(m.sealed) != 0 || record.Attempts[0].TemplateSeal != nil {
				t.Fatalf("before the acknowledgment: %+v released %v", record, m.released)
			}
			if _, err := h.c.AckCache(publisher(h), "one", acknowledgment(record.Cache, "published")); err != nil {
				t.Fatal(err)
			}
			h.step()
			h.step()
			if !m.released["one-a1"] || !m.sealed["one-a1"] {
				t.Fatalf("released %v sealed %v, want a release with a seal", m.released, m.sealed)
			}
			if got := h.get("one").Attempts[0].TemplateSeal; got == nil || !reflect.DeepEqual(*got, m.seal) {
				t.Fatalf("recorded seal %+v, want %+v", got, m.seal)
			}
		})
	}
}

// A build that publishes nothing (here: no native cache) is released without
// a seal.
func TestReleaseWithoutPublicationSealsNothing(t *testing.T) {
	m := machine("head", envA)
	h := start(t, config(), m)
	r := h.request("one")
	r.Targets = nil
	h.submit(r)
	h.step()
	zero := 0
	raw, _ := json.Marshal(buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: "one-a1", State: StateSucceeded, BuildExitCode: &zero, Cleanup: true})
	m.set(func(f *fake) { f.results["one-a1"] = raw })
	h.step()
	h.step()
	if !m.released["one-a1"] || len(m.sealed) != 0 || h.get("one").Attempts[0].TemplateSeal != nil {
		t.Fatalf("released %v sealed %v", m.released, m.sealed)
	}
}

// A publication that the cache service refuses ends: the attempt is released
// without a seal, its outboxes are released as for an end without
// publication, and the next request runs. This holds before and after the
// publication deadline.
func TestRefusedPublicationReleasesTheAttempt(t *testing.T) {
	for _, deferred := range []bool{false, true} {
		m := machine("head", envA)
		m.instance = "6bbf170d-2f68-43a0-813a-4329e69380cf"
		h := start(t, nativeConfig(), m)
		h.submit(h.request("one"))
		h.submit(h.request("two"))
		h.step()
		nativeEnd(m, "one-a1", true)
		h.step()
		// The status gives the size of the output maps that the store keeps.
		if err := h.c.measureEvidence(); err != nil {
			t.Fatal(err)
		}
		if view, _ := h.c.Overview(); view.Control.EvidenceBytes != int64(len("\"2026-03-17\"\n")) {
			t.Fatalf("evidence bytes %d", view.Control.EvidenceBytes)
		}
		if deferred {
			h.now = h.now.Add(time.Hour)
			h.step()
			if got := h.get("one"); !got.Terminal() || got.Cache.State != "pending" || m.released["one-a1"] {
				t.Fatalf("not deferred: %+v", got)
			}
		}
		refused := acknowledgment(h.get("one").Cache, "refused")
		refused.Error = "the baseline map of this build is no longer kept"
		for range 2 {
			if _, err := h.c.AckCache(publisher(h), "one", refused); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := h.c.AckCache(publisher(h), "one", acknowledgment(h.get("one").Cache, "published")); !errors.Is(err, ErrConflict) {
			t.Fatalf("a publication after a refusal: %v", err)
		}
		h.step()
		h.step()
		got := h.get("one")
		marks, _ := h.store.PendingOutboxReleases()
		page, _ := h.c.CacheFinalizations(publisher(h), 0)
		// The machine releases the outbox while it runs the next attempt.
		if got.State != StateSucceeded || got.Cache.State != "refused" || !m.released["one-a1"] || m.sealed["one-a1"] || len(page.Jobs) != 0 ||
			len(marks) != 0 || m.starts["two-a1"] != 1 {
			t.Fatalf("deferred %v: %+v released %v sealed %v outboxes %+v starts %v", deferred, got, m.released, m.sealed, marks, m.starts)
		}
	}
}
