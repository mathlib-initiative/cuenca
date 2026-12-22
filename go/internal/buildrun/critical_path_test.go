package buildrun

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
)

func TestCriticalPathSlots(t *testing.T) {
	remote := []hostservice.Endpoint{{URL: "http://a"}, {URL: "http://b"}}
	for name, tc := range map[string]struct {
		cfg  Config
		want int
	}{
		"head only":         {Config{HeadWorkerSlots: 3}, 3},
		"local workers":     {Config{Workers: 2, Slots: 4}, 8},
		"remote uniform":    {Config{RemoteWorkers: remote, Workers: 2, Slots: 6, HeadWorkerSlots: 2}, 14},
		"remote by host":    {Config{RemoteWorkers: remote, Workers: 2, Slots: 1, RemoteWorkerSlots: []int{4, 8}, HeadWorkerSlots: 1}, 13},
		"remote, no head":   {Config{RemoteWorkers: remote, Workers: 2, Slots: 16}, 32},
		"negative head":     {Config{HeadWorkerSlots: -1, Workers: 1, Slots: 2}, 2},
		"nothing to run on": {Config{}, 0},
		// 4 late workers of 24 slots beside a 6-slot and a 2-slot worker.
		"late ceiling": {Config{RemoteWorkers: remote, Workers: 2, RemoteWorkerSlots: []int{6, 2}, MaxLateWorkers: 4, MaxLateSlots: 96}, 104},
	} {
		if got := CriticalPathSlots(tc.cfg); got != tc.want {
			t.Errorf("%s: %d, want %d", name, got, tc.want)
		}
	}
}

// The scheduler variables that Lake saw, the result and the build log.
func runScheduler(t *testing.T, critical bool) (string, Result, string) {
	t.Helper()
	cfg, _ := setup(t, `mkdir -p .lake/build; printf '%s|%s' "${LAKE_CRITICAL_PATH_SLOTS-unset}" "${LAKE_CRITICAL_PATH_PROFILE-unset}" > .lake/build/scheduler`)
	cfg.CriticalPath = critical
	r, err := Run(t.Context(), cfg)
	if err != nil || r.State != "succeeded" {
		t.Fatalf("result %+v, %v", r, err)
	}
	log, err := os.ReadFile(filepath.Join(cfg.Directory, "build.log"))
	if err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(filepath.Join(cfg.Directory, "result.json"))
	if err != nil {
		t.Fatal(err)
	}
	var stored Result
	if err := json.Unmarshal(saved, &stored); err != nil || stored.CriticalPathSlots != r.CriticalPathSlots {
		t.Fatalf("result.json %s: %v", saved, err)
	}
	return artifactEntry(t, r.Artifacts, "build/scheduler"), r, string(log)
}

func TestCriticalPathReachesLakeWithTheBuildBudget(t *testing.T) {
	// An inherited value must not decide the attempt's scheduler.
	t.Setenv("LAKE_CRITICAL_PATH_SLOTS", "999")
	t.Setenv("LAKE_CRITICAL_PATH_PROFILE", "/elsewhere/profile.json")
	seen, r, log := runScheduler(t, true)
	if seen != "2|unset" || r.CriticalPathSlots != 2 {
		t.Fatalf("Lake saw %q, result slots %d", seen, r.CriticalPathSlots)
	}
	if !strings.Contains(log, "cuenca scheduler: critical-path slots=2 head=0 remote=0 workers=2 late_slots=0\n") {
		t.Fatalf("build log lacks the scheduler line:\n%s", log)
	}
}

func TestDefaultSchedulerLeavesLakeUnchanged(t *testing.T) {
	for _, key := range []string{"LAKE_CRITICAL_PATH_SLOTS", "LAKE_CRITICAL_PATH_PROFILE"} {
		t.Setenv(key, "") // restores the value after the test
		os.Unsetenv(key)
	}
	seen, r, log := runScheduler(t, false)
	if seen != "unset|unset" || r.CriticalPathSlots != 0 {
		t.Fatalf("Lake saw %q, result slots %d", seen, r.CriticalPathSlots)
	}
	if !strings.Contains(log, "cuenca scheduler: lake-default\n") {
		t.Fatalf("build log lacks the scheduler line:\n%s", log)
	}
}
