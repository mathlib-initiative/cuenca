package controller

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
	"github.com/mathlib-initiative/cuenca/go/internal/diskspace"
)

// TestRuntimeLogsLeaveForSpaceAndSubmitsContinue runs requests with runtime
// logs on a small control volume until the store reaches the free-space
// target: the oldest logs of ended requests go, the logs of a request that
// has not ended stay, and the free space stays above the reserve, so every
// submission is taken.
func TestRuntimeLogsLeaveForSpaceAndSubmitsContinue(t *testing.T) {
	const (
		mib   = 1 << 20
		total = 64 * mib
		logs  = 4 * mib
	)
	// A copy needs free space for the longest runtime logs above the
	// reserve: the limit fits this small volume.
	runtimeLimit := maxRuntimeLogsBytes
	maxRuntimeLogsBytes = logs
	t.Cleanup(func() { maxRuntimeLogsBytes = runtimeLimit })
	m1, m2 := machine("m1", envA), machine("m2", envA)
	for _, m := range []*fake{m1, m2} {
		m.runtimeLogBytes = logs
	}
	cfg := config()
	cfg.ReserveBytes = 8 * mib
	project := cfg.Projects["tauceti"]
	project.RuntimeLogs = RuntimeLogsAlways
	cfg.Projects["tauceti"] = project
	h := start(t, cfg, m1, m2)
	// The volume holds the bytes of the store's files.
	space := func(string) (uint64, uint64, error) {
		var used uint64
		err := filepath.WalkDir(h.root, func(path string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				info, e := d.Info()
				if e == nil {
					used += uint64(info.Size())
				}
			}
			return err
		})
		return total - used, total, err
	}
	h.c.disk.Measure = space
	target := diskspace.Target(total)
	pass := func() {
		h.c.disk.Pass(t.Context())
		if free, _, _ := space(""); free < target {
			t.Fatalf("free space %d is below the target %d after a pass", free, target)
		}
	}
	// A request whose first attempt left runtime logs and whose second
	// attempt runs: it has not ended, so its logs stay, although they are
	// the oldest.
	h.submit(h.request("held"))
	h.step()
	first := h.get("held").Current().Machine
	h.m[first].end("held-a1", StateFailed, buildrun.FailureInfrastructure, buildrun.ReasonLost)
	h.step()
	held := filepath.Join(h.store.ResultPath("held", 1), runtimeLogsFile)
	if got := h.get("held"); got.Current() == nil || got.Current().Name != "held-a2" {
		t.Fatalf("no second attempt: %+v", got)
	}
	var names []string
	for i := range 20 {
		name := "r" + string(rune('a'+i))
		names = append(names, name)
		h.submit(h.request(name))
		h.step()
		got := h.get(name)
		if got.Current() == nil {
			t.Fatalf("request %s does not run: %+v", name, got)
		}
		h.m[got.Current().Machine].end(name+"-a1", StateSucceeded, "", "")
		h.step()
		if got := h.get(name); !got.Terminal() {
			t.Fatalf("request %s did not end: %+v", name, got)
		}
		pass()
	}
	if _, err := os.Stat(held); err != nil {
		t.Fatalf("the logs of a request that has not ended went: %v", err)
	}
	// The newest logs stay, the oldest went first.
	kept := 0
	for i, name := range names {
		_, err := os.Stat(filepath.Join(h.store.ResultPath(name, 1), runtimeLogsFile))
		if err == nil {
			kept++
		} else if kept > 0 {
			t.Fatalf("the logs of %s went before older ones (%d kept): %v", names[i], kept, err)
		}
	}
	if kept == 0 || kept == len(names) || kept > int(total-target)/logs {
		t.Fatalf("%d runtime logs stay", kept)
	}
	// The request and its other result files stay.
	if _, err := os.Stat(filepath.Join(h.store.ResultPath(names[0], 1), "build.log")); err != nil || h.get(names[0]).State != StateSucceeded {
		t.Fatalf("the oldest request lost more than its runtime logs: %v", err)
	}
	view, err := h.c.Overview()
	if err != nil {
		t.Fatal(err)
	}
	disk := view.Control.Disk
	if view.Control.ReserveBytes != cfg.ReserveBytes || disk.TargetBytes != target || disk.LastComplete.IsZero() || len(disk.Tasks) != 1 ||
		disk.Tasks[0].Name != "runtime-logs" || disk.Tasks[0].Kept != 1 || view.Control.SystemTotalBytes == 0 {
		t.Fatalf("control status: %+v", view.Control)
	}
	// Below the reserve the controller refuses a new request, and says why.
	h.c.disk.Measure = func(string) (uint64, uint64, error) { return cfg.ReserveBytes - 1, total, nil }
	_, _, err = h.c.Submit(h.agent, h.request("late"))
	var refusal *Refusal
	if !errors.Is(err, ErrBusy) || !errors.As(err, &refusal) || refusal.Code != CodeBusy || refusal.Status != http.StatusTooManyRequests ||
		refusal.Text != textShortOfSpace {
		t.Fatalf("a submission below the reserve: %v", err)
	}
}

func TestCacheServiceStatusReachesTheControllerStatus(t *testing.T) {
	h := start(t, config())
	report := json.RawMessage(`{"journals":3}`)
	if err := h.c.SetCacheStatus(Principal{Name: "agent"}, report); !errors.Is(err, ErrForbidden) {
		t.Fatalf("another principal reports the cache status: %v", err)
	}
	for _, bad := range []json.RawMessage{json.RawMessage(`{"journals":`), json.RawMessage(`"` + strings.Repeat("x", MaxCacheReportBytes) + `"`)} {
		if err := h.c.SetCacheStatus(publisher(h), bad); !errors.Is(err, ErrRefused) {
			t.Fatalf("a report that is not a bounded JSON document: %v", err)
		}
	}
	if err := h.c.SetCacheStatus(publisher(h), report); err != nil {
		t.Fatal(err)
	}
	view, err := h.c.Overview()
	if err != nil {
		t.Fatal(err)
	}
	if c := view.Control.Cache; c == nil || string(c.Status) != string(report) || !c.ReportedAt.Equal(h.now) {
		t.Fatalf("cache status: %+v", view.Control.Cache)
	}
}

// When a copy of the longest runtime logs could take the free space below
// reserve_bytes, the controller does not copy the runtime logs, and the
// attempt notes it. The note stays after a finalization of the native cache
// from the stored result.
func TestRuntimeLogsAreNotCopiedBelowTheReserve(t *testing.T) {
	for _, native := range []bool{false, true} {
		m1 := machine("m1", envA)
		m1.runtimeLogBytes = 1024
		cfg := config()
		if native {
			cfg = nativeConfig()
		}
		cfg.ReserveBytes = 1 << 20
		project := cfg.Projects["tauceti"]
		project.RuntimeLogs = RuntimeLogsAlways
		cfg.Projects["tauceti"] = project
		h := start(t, cfg, m1)
		h.submit(h.request("r"))
		h.step()
		h.c.disk.Measure = func(string) (uint64, uint64, error) {
			return cfg.ReserveBytes + uint64(maxRuntimeLogsBytes) - 1, 1 << 40, nil
		}
		if native {
			nativeEnd(m1, "r-a1", true)
			h.step()
			r := h.get("r")
			if r.State != StateFinalizing || r.Cache == nil {
				t.Fatalf("%+v", r)
			}
			if _, err := h.c.AckCache(publisher(h), "r", acknowledgment(r.Cache, "published")); err != nil {
				t.Fatal(err)
			}
			h.open(cfg)
		} else {
			m1.end("r-a1", StateSucceeded, "", "")
		}
		h.step()
		got := h.get("r")
		if got.State != StateSucceeded || !strings.Contains(got.Attempts[0].Error, "below the sum of reserve_bytes") {
			t.Fatalf("native %t: %+v", native, got)
		}
		if _, err := os.Stat(filepath.Join(h.store.ResultPath("r", 1), runtimeLogsFile)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("runtime logs were copied below the reserve: %v", err)
		}
	}
}
