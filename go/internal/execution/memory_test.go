package execution

import (
	"os"
	"path/filepath"
	"testing"
)

// Without delegation (a test, a container, a standalone build) a command
// shares the caller's cgroup and has no memory measurement of its own.
func TestUndelegatedContextHasNoTryCgroup(t *testing.T) {
	dir := t.TempDir()
	c, err := NewContext(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SetJobCgroups(dir); err == nil || c.JobCgroups() != "" {
		t.Fatalf("a plain directory became a job cgroup parent: %v", err)
	}
	if err := c.SetJobCgroups(""); err != nil {
		t.Fatal(err)
	}
	r, err := c.Run(t.Context(), Command{Path: "/bin/sh", Args: []string{"-c", "exit 3"}})
	if err != nil || r.ExitCode != 3 || r.Memory != nil {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestEffectiveLimitIsTheSmallestAncestor(t *testing.T) {
	root := filepath.Join(t.TempDir(), "cgroup")
	leaf := filepath.Join(root, "slice", "unit", "job-1")
	if err := os.MkdirAll(leaf, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(dir, name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{root, filepath.Join(root, "slice"), filepath.Dir(leaf), leaf} {
		write(dir, "cgroup.controllers", "memory pids\n")
	}
	if effectiveLimit(leaf) != 0 {
		t.Fatal("no limit expected")
	}
	write(leaf, "memory.max", "max\n")
	write(filepath.Dir(leaf), "memory.max", "8589934592\n")
	write(filepath.Join(root, "slice"), "memory.max", "4294967296\n")
	// Above the cgroup root (no cgroup.controllers) nothing counts.
	write(filepath.Dir(root), "memory.max", "1")
	if got := effectiveLimit(leaf); got != 4<<30 {
		t.Fatalf("limit %d", got)
	}
	write(leaf, "memory.events", "oom 2\noom_kill 1\n")
	if cgroupField(filepath.Join(leaf, "memory.events"), "oom_kill") != 1 || cgroupField(filepath.Join(leaf, "missing"), "oom_kill") != -1 {
		t.Fatal("oom_kill")
	}
}
