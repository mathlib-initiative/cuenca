package preparation

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Run in a unit with the same delegation as cuenca-host.service.
func TestPreparationGroup(t *testing.T) {
	parent := os.Getenv("CUENCA_TEST_CGROUP")
	if parent == "" {
		t.Skip("set CUENCA_TEST_CGROUP to a delegated cgroup")
	}
	group, err := preparationGroup(parent)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(group.Name())
	defer group.Close()
	cmd := exec.Command("cat", "/proc/self/cgroup")
	setPreparationGroup(cmd, group)
	out, err := cmd.Output()
	if err != nil || !strings.HasSuffix(strings.TrimSpace(string(out)), "/"+filepath.Base(group.Name())) {
		t.Fatalf("child cgroup %q: %v", out, err)
	}
	for file, want := range map[string]string{"memory.max": "4294967296", "memory.oom.group": "1", "pids.max": "512"} {
		got, err := os.ReadFile(filepath.Join(group.Name(), file))
		if err != nil || strings.TrimSpace(string(got)) != want {
			t.Fatalf("%s: got %q, want %s: %v", file, got, want, err)
		}
		t.Log(file, want)
	}
}
