package hostslots

import (
	"os"
	"path/filepath"
	"testing"
)

func put(t *testing.T, dir, name, value string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestSharedMemoryUsesSupervisorLeaf(t *testing.T) {
	root := t.TempDir()
	leaf := filepath.Join(root, SupervisorLeaf)
	if err := os.Mkdir(leaf, 0700); err != nil {
		t.Fatal(err)
	}
	put(t, leaf, "memory.events", "oom_kill 2")
	if got := memoryAt(root, SupervisorLeaf).Kills(); got != 2 {
		t.Fatalf("supervisor leaf kills = %d", got)
	}
}

func TestMemoryHierarchy(t *testing.T) {
	root := t.TempDir()
	unit := filepath.Join(root, "slice", "host")
	leaf := filepath.Join(unit, "supervisor")
	if err := os.MkdirAll(leaf, 0700); err != nil {
		t.Fatal(err)
	}
	put(t, leaf, "memory.max", "max")
	put(t, unit, "memory.events", "oom 17\noom_kill 3\noom_group_kill 1\n")
	put(t, unit, "memory.max", "2147483648")
	put(t, unit, "memory.current", "1610612736")
	put(t, filepath.Dir(unit), "memory.max", "4294967296")
	put(t, filepath.Dir(unit), "memory.current", "4294967296")
	m := memoryAt(root, "slice/host/supervisor")
	if !m.Low() || m.Kills() != 3 || m.Limit() != "memory limit 2048 MiB" {
		t.Fatalf("unexpected memory %+v", m)
	}
	// The slice is full, but the two file lists together cover its 1 GiB margin.
	put(t, filepath.Dir(unit), "memory.stat", "file 1073741824\ninactive_file 805306368\nactive_file 268435456\n")
	if m.Low() {
		t.Fatal("file cache prevented admission at the margin")
	}
	put(t, unit, "memory.current", "1610612737")
	if !m.Low() {
		t.Fatal("ignored unit pressure")
	}
	put(t, unit, "memory.stat", "file 1024\ninactive_file 0\n")
	if !m.Low() {
		t.Fatal("counted file pages outside the active and inactive lists")
	}
	put(t, unit, "memory.stat", "active_file 1\n")
	if m.Low() {
		t.Fatal("missing inactive_file did not default to zero")
	}
	put(t, unit, "memory.events", "oom 7\noom_group_kill 4\n")
	if m.Kills() >= 0 {
		t.Fatal("missing oom_kill treated as a valid counter")
	}
}

func TestLimitBytes(t *testing.T) {
	root := t.TempDir()
	leaf := filepath.Join(root, "slice", "host", "supervisor")
	if err := os.MkdirAll(leaf, 0700); err != nil {
		t.Fatal(err)
	}
	if m := memoryAt(root, "slice/host/supervisor"); m.LimitBytes() != 0 || m.Limit() != "no cgroup memory limit" {
		t.Fatalf("unlimited: %d %s", m.LimitBytes(), m.Limit())
	}
	put(t, filepath.Dir(leaf), "memory.max", "4294967296")
	put(t, filepath.Join(root, "slice"), "memory.max", "8589934592")
	if m := memoryAt(root, "slice/host/supervisor"); m.LimitBytes() != 4<<30 || m.Limit() != "memory limit 4096 MiB" {
		t.Fatalf("limit: %d %s", m.LimitBytes(), m.Limit())
	}
}

func TestJobCgroupsNeedADelegatedSupervisorLeaf(t *testing.T) {
	root := t.TempDir()
	unit := filepath.Join(root, "cuenca.slice", "cuenca-host.service")
	for _, dir := range []string{filepath.Join(unit, "supervisor"), filepath.Join(unit, "other")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if got := jobCgroupsAt(root, "cuenca.slice/cuenca-host.service/supervisor"); got != "" {
		t.Fatalf("an undelegated unit gave %q", got)
	}
	put(t, unit, "cgroup.subtree_control", "")
	put(t, unit, "cgroup.procs", "")
	if got := jobCgroupsAt(root, "cuenca.slice/cuenca-host.service/supervisor"); got != unit {
		t.Fatalf("delegated unit: got %q, want %q", got, unit)
	}
	for _, path := range []string{"cuenca.slice/cuenca-host.service/other", "cuenca.slice/cuenca-host.service", "supervisor", ""} {
		if got := jobCgroupsAt(root, path); got != "" {
			t.Fatalf("%q gave %q", path, got)
		}
	}
}

func TestMemoryMargin(t *testing.T) {
	if !low(110<<30, 10<<30) || low(110<<30, 11<<30) || !low(64<<30, 7<<30) || low(64<<30, 8<<30) {
		t.Fatal("expected 10% or 8 GiB, whichever is larger")
	}
	dir := t.TempDir()
	m := Memory{meminfo: filepath.Join(dir, "meminfo")}
	put(t, dir, "meminfo", "MemTotal: 67108864 kB\nMemAvailable: 8192 kB\n")
	if !m.Low() {
		t.Fatal("ignored MemAvailable")
	}
	put(t, dir, "meminfo", "MemTotal: 67108864 kB\nMemAvailable: 16777216 kB\n")
	if m.Low() {
		t.Fatal("unexpected pressure")
	}
}
