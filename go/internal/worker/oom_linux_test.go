package worker

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/hostslots"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

// Run in a unit with the same delegation as the native units, with
// CUENCA_TEST_CGROUP naming the delegated cgroup (not the test's own leaf).
// The test's limited child cgroup holds the try cgroups, so the supervisor
// leaf never sees their OOM kills; the retry must still run alone.
func TestOwnCgroupOOMRetriesAlone(t *testing.T) {
	if os.Getenv("CUENCA_OOM_HELPER") == "1" {
		memory := make([]byte, 256<<20)
		for i := range memory {
			memory[i] = byte(i)
		}
		runtime.KeepAlive(memory)
		os.Exit(0)
	}
	parent := os.Getenv("CUENCA_TEST_CGROUP")
	if parent == "" {
		t.Skip("set CUENCA_TEST_CGROUP to a delegated cgroup")
	}
	if err := os.WriteFile(filepath.Join(parent, "cgroup.subtree_control"), []byte("+memory +pids"), 0); err != nil {
		t.Fatal(err)
	}
	limited, err := os.MkdirTemp(parent, "limited-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(limited)
	if err := os.WriteFile(filepath.Join(limited, "memory.max"), []byte("67108864"), 0); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(limited, "memory.swap.max"), []byte("0"), 0); err != nil {
		t.Skip("cannot disable swap for the test cgroup:", err)
	}
	helper, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	s := executionWorker(t)
	defer s.Close()
	if err := s.execution.SetJobCgroups(limited); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	s.cfg.HostSlotsDir, s.cfg.HostSlots = dir, 2
	// The worker's own counter stays unchanged: only the try's counts.
	s.memory = hostslots.Memory{Events: filepath.Join(dir, "memory.events")}
	if err := os.WriteFile(s.memory.Events, []byte("oom_kill 0"), 0600); err != nil {
		t.Fatal(err)
	}
	// The first try's child exceeds the limit; the shell survives only as
	// the launcher whose own RSS stays small. The second try succeeds.
	script := `
if ! test -e once; then
 touch once
 CUENCA_OOM_HELPER=1 "$0" -test.run='^TestOwnCgroupOOMRetriesAlone$' &
 wait $!
 status=$?
 test $status -eq 137 && kill -9 $$
 exit $status
fi
echo done > out
`
	out := filepath.Join(s.cfg.Workspace, "out")
	r, err := s.Run(t.Context(), &pb.RunReq{Manifest: &pb.Manifest{JobId: "Big.Module", Cmd: "/bin/sh",
		Args: []string{"-c", script, helper}, Outputs: []string{out}}})
	if err != nil || r.ExecutorError != "" || r.ExitCode != 0 || len(r.Tries) != 2 {
		t.Fatalf("%v %v", r, err)
	}
	first, second := r.Tries[0], r.Tries[1]
	if !first.OwnCgroup || first.OomKills < 1 || !first.OomKilled || first.Exclusive ||
		first.MemoryLimitBytes != 64<<20 || first.MemoryPeakBytes < 32<<20 {
		t.Fatalf("first try %v", first)
	}
	if !second.OwnCgroup || second.OomKills != 0 || second.OomKilled || !second.Exclusive || second.MemoryLimitBytes != 64<<20 {
		t.Fatalf("second try %v", second)
	}
	if hostslots.Retries(dir) != 1 {
		t.Fatal("retry not recorded")
	}
	assertNoTryCgroups(t, limited)
	t.Log("first", first, "second", second)
}

func assertNoTryCgroups(t *testing.T, parent string) {
	t.Helper()
	matches, _ := filepath.Glob(filepath.Join(parent, "job-*"))
	if len(matches) != 0 {
		t.Fatalf("try cgroups remain: %v", matches)
	}
}
