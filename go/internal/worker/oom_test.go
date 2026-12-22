package worker

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/execution"
	"github.com/mathlib-initiative/cuenca/go/internal/hostslots"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

func TestOOMRequiresKillAndNewEvent(t *testing.T) {
	for _, tc := range []struct {
		name          string
		signal, exit  int32
		offline       bool
		before, after int64
		want          bool
	}{
		{"direct", 9, 137, false, 3, 4, true},
		{"bubblewrap child", 0, 137, true, 0, 1, true},
		{"ordinary exit", 0, 137, false, 1, 2, false},
		{"no new event", 9, 137, false, 5, 5, false},
		{"missing initial count", 9, 137, false, -1, 3, false},
		{"other signal", 6, 134, false, 0, 1, false},
		{"sibling killed", 0, 0, true, 0, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := execution.Result{Signal: tc.signal, ExitCode: tc.exit}
			if oomKilled(r, tc.offline, tc.before, tc.after) != tc.want {
				t.Fatal(tc)
			}
		})
	}
}

func TestPrivateOOMCounterTakesPrecedence(t *testing.T) {
	r := execution.Result{Signal: 9, ExitCode: 137, Memory: &execution.MemoryUsage{OOMKills: -1}}
	if oomKilled(r, false, 3, 4) {
		t.Fatal("shared kill substituted for an unreadable private counter")
	}
	r.Memory.OOMKills = 1
	if !oomKilled(r, false, 3, 3) {
		t.Fatal("private kill missed with unchanged shared counter")
	}
}

func TestExecutorFailureKeepsItsTry(t *testing.T) {
	s := executionWorker(t)
	defer s.Close()
	s.workerID.Store(7)
	out := filepath.Join(s.cfg.Workspace, "out")
	r, err := s.Run(t.Context(), &pb.RunReq{Manifest: &pb.Manifest{JobId: "M", Cmd: "/bin/sh", Args: []string{"-c", "exit 0"}, Outputs: []string{out}}})
	if err != nil || r.ExecutorError == "" || len(r.Tries) != 1 {
		t.Fatalf("%v %v", r, err)
	}
	try := r.Tries[0]
	if try.WorkerId != 7 || try.ExitCode != 0 || try.OomKilled || try.Exclusive || try.MemoryLimitBytes != s.memory.LimitBytes() {
		t.Fatalf("try %v", try)
	}
	if try.OwnCgroup != (s.execution.JobCgroups() != "") {
		t.Fatalf("own cgroup %t with job cgroups %q", try.OwnCgroup, s.execution.JobCgroups())
	}
}

func TestWorkerRetriesOnlyOnce(t *testing.T) {
	for _, again := range []bool{false, true} {
		s := executionWorker(t)
		defer s.Close()
		// This test uses the shared counter, also inside a delegated unit.
		if err := s.execution.SetJobCgroups(""); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		s.cfg.HostSlotsDir, s.cfg.HostSlots = dir, 2
		s.memory = hostslots.Memory{Events: filepath.Join(dir, "memory.events")}
		if err := os.WriteFile(s.memory.Events, []byte("oom_kill 0"), 0600); err != nil {
			t.Fatal(err)
		}
		// Use real wait statuses with a fixture counter. The second run must
		// see neither the failed process's output nor its partial diagnostics.
		script := `
echo run >> runs
if test -e out; then exit 42; fi
if ! test -e once; then
 touch once
 echo partial >out
 echo partial
 echo oom_kill 1 > "$1"
 kill -9 $$
fi
`
		if again {
			script += `echo oom_kill 2 > "$1"; kill -9 $$`
		} else {
			script += "echo success >out; echo warning >&2"
		}
		out := filepath.Join(s.cfg.Workspace, "out")
		r, err := s.Run(t.Context(), &pb.RunReq{Manifest: &pb.Manifest{JobId: "Big.Module", Cmd: "/bin/sh", Args: []string{"-c", script, "sh", s.memory.Events}, Outputs: []string{out}}})
		if err != nil || r.ExecutorError != "" || len(r.Stdout) != 0 {
			t.Fatalf("%v %v", r, err)
		}
		runs, _ := os.ReadFile(filepath.Join(s.cfg.Workspace, "runs"))
		if string(runs) != "run\nrun\n" || hostslots.Retries(dir) != 1 {
			t.Fatalf("runs %q", runs)
		}
		// Each try has a record. Without its own cgroup a try reports no
		// memory.peak, and the shared counter decides the OOM.
		if len(r.Tries) != 2 {
			t.Fatalf("tries %v", r.Tries)
		}
		first, second := r.Tries[0], r.Tries[1]
		if !first.OomKilled || first.Exclusive || first.OwnCgroup || first.MemoryPeakBytes != 0 || first.Signal != 9 || first.ExitCode != 137 {
			t.Fatalf("first try %v", first)
		}
		if !second.Exclusive || second.OomKilled != again || second.OwnCgroup || second.PeakRssBytes <= 0 && runtime.GOOS == "linux" {
			t.Fatalf("second try %v", second)
		}
		if r.PeakRssBytes != max(first.PeakRssBytes, second.PeakRssBytes) {
			t.Fatalf("RSS %d is not the launcher's high-water mark over %v", r.PeakRssBytes, r.Tries)
		}
		if again {
			if r.ExitCode != 137 || len(r.Outputs) != 0 || !strings.Contains(string(r.Stderr), "out of memory again") {
				t.Fatal(r)
			}
		} else if r.ExitCode != 0 || len(r.Outputs) != 1 || string(r.Stderr) != "warning\n" {
			t.Fatal(r)
		}
	}
}
