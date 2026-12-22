package controller

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
)

func TestAbortedNativeBuildPreservesEvidenceWithoutPublication(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(map[bool]string{false: "available-partial-map", true: "no-exported-map"}[missing], func(t *testing.T) {
			head := machine("head", envA)
			if missing {
				head.cacheKindErrors = map[string]error{"outputs": os.ErrNotExist}
			}
			h := start(t, nativeConfig(), head)
			h.submit(h.request("one"))
			h.step()
			result := buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: "one-a1", State: StateFailed, Failure: buildrun.FailureInfrastructure, Reason: buildrun.ReasonKilled, Error: "Lake did not run to its end: signal: aborted", Cleanup: true}
			raw, _ := json.Marshal(result)
			head.results["one-a1"] = raw
			h.step()
			r := h.get("one")
			if r.State != StateFailed || r.Failure != buildrun.FailureInfrastructure || r.Reason != buildrun.ReasonKilled || r.Error != result.Error || r.Cache != nil || len(head.starts) != 1 || !head.released["one-a1"] {
				t.Fatal(r)
			}
			evidence := r.Attempts[0].CacheEvidence
			if evidence == nil || evidence.CompletedAt.IsZero() || evidence.Files["profile"].State != "preserved" {
				t.Fatal(evidence)
			}
			expected := "preserved"
			if missing {
				expected = "absent"
			}
			if evidence.Files["outputs"].State != expected {
				t.Fatal(evidence)
			}
			dir := h.store.ResultPath("one", 1)
			saved, err := os.ReadFile(filepath.Join(dir, "result.json"))
			if err != nil || !bytes.Equal(saved, raw) {
				t.Fatal(err, string(saved))
			}
			if !sameJSON(r.Attempts[0].Result, raw) {
				t.Fatal("original outcome changed")
			}
			if page, err := h.c.CacheFinalizations(publisher(h), 0); err != nil || len(page.Jobs) != 0 {
				t.Fatal(page, err)
			}
			h.open(nativeConfig())
			h.step()
			if h.get("one").State != StateFailed || len(head.starts) != 1 {
				t.Fatal("restart repeated build")
			}
		})
	}
}

func TestAbortedNativeEvidenceCopyFailureRetainsThenResumes(t *testing.T) {
	head := machine("head", envA)
	head.cacheKindErrors = map[string]error{"profile": os.ErrPermission}
	h := start(t, nativeConfig(), head)
	h.submit(h.request("one"))
	h.submit(h.request("two"))
	h.step()
	raw, _ := json.Marshal(buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: "one-a1", State: StateFailed, Failure: buildrun.FailureInfrastructure, Reason: buildrun.ReasonKilled, Cleanup: true})
	head.results["one-a1"] = raw
	h.step()
	r := h.get("one")
	if r.State != StateFinalizing || r.Current() == nil || head.released["one-a1"] || h.get("two").Current() != nil {
		t.Fatal(r)
	}
	if r.Current().CacheEvidence.Files["outputs"].State != "preserved" || !r.Current().CacheEvidence.CompletedAt.IsZero() {
		t.Fatal(r.Current().CacheEvidence)
	}
	h.open(nativeConfig())
	head.cacheKindErrors = nil
	head.logError = os.ErrPermission
	h.step()
	r = h.get("one")
	if r.State != StateFinalizing || r.Current().CacheEvidence.CompletedAt.IsZero() || head.released["one-a1"] {
		t.Fatal("completed preservation did not retain log-copy retry", r)
	}
	h.open(nativeConfig())
	head.logError = nil
	h.step()
	r = h.get("one")
	if r.State != StateFailed || r.Cache != nil || !head.released["one-a1"] || head.starts["one-a1"] != 1 || head.starts["one-a2"] != 0 {
		t.Fatal(r)
	}
	if r.Attempts[0].CacheEvidence.Files["profile"].State != "preserved" || r.Attempts[0].CacheEvidence.CompletedAt.IsZero() {
		t.Fatal(r)
	}
}
