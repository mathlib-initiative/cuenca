package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

func (f *fake) Workspace(_ context.Context, handle string) (workspace.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.retainedWorkspace != nil {
		return *f.retainedWorkspace, nil
	}
	for name, spec := range f.specs {
		ws := workspace.Spec{AttemptID: name, ParticipantID: workspace.HeadParticipant, CacheKey: spec.CacheKey, Source: workspace.Source{SHA256: spec.SourceSHA256}, ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"}
		if ws.Handle() == handle {
			return workspace.Record{Handle: handle, Spec: ws, State: "ready", Retained: true}, nil
		}
	}
	return workspace.Record{}, os.ErrNotExist
}

func remoteCleanupEnd(h *harness, head *fake, name string) json.RawMessage {
	r := h.get(name)
	a := r.Current()
	result := buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: a.Name, State: StateSucceeded, BuildExitCode: new(int), HeadRetained: true}
	result.Handles = append(result.Handles, (workspace.Spec{AttemptID: a.Name, ParticipantID: workspace.HeadParticipant}).Handle())
	for i := range a.Workers {
		result.Handles = append(result.Handles, (workspace.Spec{AttemptID: a.Name, ParticipantID: workspace.WorkerParticipant(i + 1)}).Handle())
		result.WorkerHosts = append(result.WorkerHosts, "http://"+a.Workers[i])
	}
	result.CleanupError = "release " + result.Handles[len(result.Handles)-1] + ": context deadline exceeded"
	raw, _ := json.Marshal(result)
	head.set(func(f *fake) { f.results[a.Name] = raw })
	return raw
}

func TestNativeCleanupReconciliationPreservesResultAcrossRestart(t *testing.T) {
	head, worker := machine("head", envA), machine("worker", envA)
	worker.status.MaxRunningAttempts = 0
	h := start(t, nativeConfig(), head, worker)
	request := h.request("one")
	h.workers(1)
	h.submit(request)
	h.step()
	raw := remoteCleanupEnd(h, head, "one")
	worker.set(func(f *fake) { f.unreachable = true })
	h.step()
	r := h.get("one")
	if r.State != StateFinalizing || r.Cache != nil || r.Current() == nil || head.released["one-a1"] {
		t.Fatal(r)
	}
	h.open(nativeConfig())
	worker.set(func(f *fake) { f.unreachable = false })
	h.step()
	r = h.get("one")
	if r.Current().CleanupReconciliation == nil || r.Cache == nil {
		t.Fatal("cleanup receipt not saved before publication", r)
	}
	h.open(nativeConfig())
	h.step()
	r = h.get("one")
	if r.Cache == nil || r.Cache.CleanupReconciliation == nil || !worker.released["one-a1"] || head.released["one-a1"] || len(head.starts) != 1 {
		t.Fatal(r)
	}
	var resultEvidence bytes.Buffer
	if err := h.c.CacheEvidence(publisher(h), "one", "result", &resultEvidence); err != nil || !bytes.Equal(resultEvidence.Bytes(), raw) {
		t.Fatal(err, resultEvidence.String())
	}
	receipt := *r.Cache.CleanupReconciliation
	h.open(nativeConfig())
	h.step()
	r = h.get("one")
	if r.Cache.CleanupReconciliation.ResultSHA256 != receipt.ResultSHA256 || !sameJSON(r.Current().Result, raw) {
		t.Fatal(r)
	}
	if _, err := h.c.AckCache(publisher(h), "one", acknowledgment(r.Cache, "published")); err != nil {
		t.Fatal(err)
	}
	h.step()
	if r = h.get("one"); r.State != StateSucceeded || !head.released["one-a1"] || len(head.starts) != 1 {
		t.Fatal(r)
	}
	saved, err := os.ReadFile(filepath.Join(h.store.ResultPath("one", 1), "result.json"))
	if err != nil || !bytes.Equal(saved, raw) {
		t.Fatal(err, string(saved))
	}
}

func TestNativeCleanupRejectsUnprovenHeadAndReceipt(t *testing.T) {
	for _, which := range []string{"head", "receipt", "other-cleanup"} {
		t.Run(which, func(t *testing.T) {
			head, worker := machine("head", envA), machine("worker", envA)
			worker.status.MaxRunningAttempts = 0
			h := start(t, nativeConfig(), head, worker)
			request := h.request("one")
			h.workers(1)
			h.submit(request)
			h.step()
			raw := remoteCleanupEnd(h, head, "one")
			switch which {
			case "head":
				head.retainedWorkspace = &workspace.Record{State: "ready", Retained: true}
			case "receipt":
				r := h.get("one")
				r.Current().CleanupReconciliation = &CleanupReconciliation{Attempt: "wrong"}
				if err := h.store.Save(*r); err != nil {
					t.Fatal(err)
				}
			case "other-cleanup":
				var result buildrun.Result
				json.Unmarshal(raw, &result)
				result.CleanupError += "\nremove build TMPDIR: denied"
				raw, _ = json.Marshal(result)
				head.results["one-a1"] = raw
			}
			h.step()
			r := h.get("one")
			if r.State != StateFinalizing || r.Cache != nil || worker.released["one-a1"] || head.released["one-a1"] {
				t.Fatal(r)
			}
		})
	}
}

// The build renders each remote stop, log capture, and release diagnostic on
// one line, also a joined deadline error and a multi-line host text. The
// controller repairs those lines. A head-local line beside them still keeps
// the attempt in finalizing.
func TestNativeCleanupReconcilesRenderedMultiLineDiagnostics(t *testing.T) {
	for name, extra := range map[string]string{
		"remote only":       "",
		"head TMPDIR":       "\nremove build TMPDIR: denied",
		"head release":      "\nrelease " + (workspace.Spec{AttemptID: "one-a1", ParticipantID: workspace.HeadParticipant}).Handle() + ": timeout",
		"unrendered joined": "\ncontext deadline exceeded",
	} {
		t.Run(name, func(t *testing.T) {
			head, worker := machine("head", envA), machine("worker", envA)
			worker.status.MaxRunningAttempts = 0
			h := start(t, nativeConfig(), head, worker)
			request := h.request("one")
			h.workers(1)
			h.submit(request)
			h.step()
			var result buildrun.Result
			json.Unmarshal(remoteCleanupEnd(h, head, "one"), &result)
			w := result.Handles[1]
			result.CleanupError = "stop remote worker: host HTTP 502: host unreachable; upstream: connection refused\n" +
				"capture remote log: host HTTP 502: host unreachable; upstream: connection refused\n" +
				"release " + w + ": host HTTP 409: workspace in use; held by an unwinding preparation; context deadline exceeded" + extra
			raw, _ := json.Marshal(result)
			head.set(func(f *fake) { f.results["one-a1"] = raw })
			h.step()
			r := h.get("one")
			if extra == "" {
				if r.Current() == nil || r.Current().CleanupReconciliation == nil || r.Cache == nil || !worker.released["one-a1"] || head.released["one-a1"] {
					t.Fatal(r)
				}
				return
			}
			if r.State != StateFinalizing || r.Cache != nil || worker.released["one-a1"] || head.released["one-a1"] {
				t.Fatal(r)
			}
		})
	}
}

func TestRemoteReleaseFailureScope(t *testing.T) {
	a := &Attempt{Name: "r-a1", Workers: []string{"worker"}}
	head := (workspace.Spec{AttemptID: a.Name, ParticipantID: workspace.HeadParticipant}).Handle()
	worker := (workspace.Spec{AttemptID: a.Name, ParticipantID: workspace.WorkerParticipant(1)}).Handle()
	r := buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: a.Name, Handles: []string{head, worker}, WorkerHosts: []string{"host"}}
	for _, tc := range []struct {
		text string
		ok   bool
	}{
		{"release " + worker + ": context deadline exceeded", true},
		{"release " + worker + ": timeout\nrelease " + worker + ": timeout", true},
		{"release " + head + ": timeout", false},
		{"release " + worker + ": ", false},
		{"release " + worker + ": timeout\na preparation that failed may have left a workspace", false},
		{"stop remote worker: timeout\ncapture remote log: timeout\nrelease " + worker + ": timeout", true},
		{"stop remote worker: timeout", true},
		{"stop remote worker: ", false},
		{"capture remote log: timeout\nremove build TMPDIR: denied", false},
		// The build renders a joined error or a multi-line host text on one line.
		{"release " + worker + ": host HTTP 409: workspace in use; held by an unwinding preparation; context deadline exceeded", true},
		{"stop remote worker: host HTTP 502: host unreachable; upstream: connection refused\ncapture remote log: host HTTP 502: host unreachable; upstream: connection refused", true},
		// Text that a build did not render stays unrecognized.
		{"release " + worker + ": host HTTP 409: workspace in use\ncontext deadline exceeded", false},
		{"release " + worker + ": host HTTP 409: workspace in use; context deadline exceeded\nrelease " + head + ": timeout", false},
		{"stop remote worker: host HTTP 502: host unreachable; upstream: connection refused\nremove build TMPDIR: denied", false},
	} {
		r.CleanupError = tc.text
		if got := remoteReleaseFailures(a, r); got != tc.ok {
			t.Fatalf("%q: %v", tc.text, got)
		}
	}
}

// The uncertain-preparation line is repairable only when the result itself
// proves that the head was prepared and every other participant was remote.
func TestUncertainPreparationNeedsProvenRemoteOrigin(t *testing.T) {
	a := &Attempt{Name: "r-a1", Workers: []string{"worker"}}
	head := (workspace.Spec{AttemptID: a.Name, ParticipantID: workspace.HeadParticipant}).Handle()
	worker := (workspace.Spec{AttemptID: a.Name, ParticipantID: workspace.WorkerParticipant(1)}).Handle()
	proven := buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: a.Name, Handles: []string{head, worker}, WorkerHosts: []string{"host"}, HeadRetained: true, BuildExitCode: new(int), CleanupError: remotePreparationUncertain}
	if !remoteReleaseFailures(a, proven) {
		t.Fatal("proven remote uncertainty rejected")
	}
	withRelease := proven
	withRelease.CleanupError = remotePreparationUncertain + "\nrelease " + worker + ": timeout"
	if !remoteReleaseFailures(a, withRelease) {
		t.Fatal("uncertainty beside a remote release failure rejected")
	}
	for name, change := range map[string]func(*buildrun.Result){
		"no retained head":     func(r *buildrun.Result) { r.HeadRetained = false },
		"no compiler exit":     func(r *buildrun.Result) { r.BuildExitCode = nil },
		"a local participant":  func(r *buildrun.Result) { r.WorkerHosts = nil },
		"another participant":  func(r *buildrun.Result) { r.Handles = append(r.Handles, "x") },
		"a head-local failure": func(r *buildrun.Result) { r.CleanupError += "\nremove build TMPDIR: denied" },
		"another text":         func(r *buildrun.Result) { r.CleanupError += " (and more)" },
	} {
		r := proven
		r.Handles = append([]string{}, proven.Handles...)
		change(&r)
		if remoteReleaseFailures(a, r) {
			t.Fatalf("%s: accepted", name)
		}
	}
}

// A late reservation that the build never read has no handle. It does not
// stop the repair of the remote releases, and it cannot excuse a failure of
// the head.
func TestRemoteReleaseFailuresWithUnusedLateReservations(t *testing.T) {
	a := &Attempt{Name: "r-a1", Workers: []string{"remote", "new1", "new2"}, LateWorkers: 2, MaxLateWorkers: 4, MaxLateSlots: 96}
	handle := func(i int) string {
		participant := workspace.HeadParticipant
		if i > 0 {
			participant = workspace.WorkerParticipant(i)
		}
		return (workspace.Spec{AttemptID: a.Name, ParticipantID: participant}).Handle()
	}
	// The build read new1 but not new2.
	r := buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: a.Name, Handles: []string{handle(0), handle(1), handle(2)}, WorkerHosts: []string{"remote", "new1"},
		CleanupError: "release " + handle(2) + ": timeout"}
	if !remoteReleaseFailures(a, r) {
		t.Fatal("an unused late reservation blocked the repair")
	}
	for name, change := range map[string]func(*buildrun.Result){
		"head failure":             func(r *buildrun.Result) { r.CleanupError = "release " + handle(0) + ": timeout" },
		"head failure beside":      func(r *buildrun.Result) { r.CleanupError += "\nrelease " + handle(0) + ": timeout" },
		"no initial worker handle": func(r *buildrun.Result) { r.Handles, r.WorkerHosts = r.Handles[:1], nil },
		"more workers than reserved": func(r *buildrun.Result) {
			r.Handles, r.WorkerHosts = append(r.Handles, handle(3), handle(4)), append(r.WorkerHosts, "new2", "x")
		},
		"hosts differ from handles": func(r *buildrun.Result) { r.WorkerHosts = r.WorkerHosts[:1] },
	} {
		c := r
		c.Handles, c.WorkerHosts = slices.Clone(r.Handles), slices.Clone(r.WorkerHosts)
		change(&c)
		if remoteReleaseFailures(a, c) {
			t.Fatalf("%s: accepted", name)
		}
	}
}

func sameJSON(a, b []byte) bool {
	var ac, bc bytes.Buffer
	if json.Compact(&ac, a) != nil || json.Compact(&bc, b) != nil {
		return false
	}
	return bytes.Equal(ac.Bytes(), bc.Bytes())
}
