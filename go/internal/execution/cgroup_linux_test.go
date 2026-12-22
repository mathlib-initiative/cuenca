package execution

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Run in a unit with the same delegation as the native units, with
// CUENCA_TEST_CGROUP naming the delegated cgroup (not the test's own leaf).
func delegatedContext(t *testing.T) (*Context, string) {
	t.Helper()
	parent := os.Getenv("CUENCA_TEST_CGROUP")
	if parent == "" {
		t.Skip("set CUENCA_TEST_CGROUP to a delegated cgroup")
	}
	c, err := NewContext(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SetJobCgroups(parent); err != nil {
		t.Fatal(err)
	}
	return c, parent
}

func assertNoTryCgroups(t *testing.T, parent string) {
	t.Helper()
	matches, _ := filepath.Glob(filepath.Join(parent, "job-*"))
	if len(matches) != 0 {
		t.Fatalf("try cgroups remain: %v", matches)
	}
}

func waitForFile(t *testing.T, path string) string {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if b, err := os.ReadFile(path); err == nil && len(b) > 0 && b[len(b)-1] == '\n' {
			return strings.TrimSpace(string(b))
		}
	}
	t.Fatalf("%s did not appear", path)
	return ""
}

// The try cgroup counts a child that the launcher never reaps, while the
// launcher's RSS stays its own. The child left behind dies with the try.
func TestTryCgroupMeasuresChildrenAndRemovesLeftovers(t *testing.T) {
	if os.Getenv("CUENCA_CGROUP_HELPER") == "1" {
		memory := make([]byte, 128<<20)
		for i := range memory {
			memory[i] = byte(i)
		}
		if err := os.WriteFile(os.Getenv("CUENCA_CGROUP_READY"), []byte(strconv.Itoa(os.Getpid())+"\n"), 0600); err != nil {
			os.Exit(1)
		}
		time.Sleep(time.Minute)
		runtime.KeepAlive(memory)
		os.Exit(0)
	}
	c, parent := delegatedContext(t)
	helper, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(t.TempDir(), "ready")
	r, err := c.Run(t.Context(), Command{Path: "/bin/sh", Args: []string{"-c",
		`CUENCA_CGROUP_HELPER=1 CUENCA_CGROUP_READY="$1" "$0" -test.run='^TestTryCgroupMeasuresChildrenAndRemovesLeftovers$' >/dev/null 2>&1 &
while ! test -s "$1"; do sleep 0.01; done
cat /proc/self/cgroup
exit 5`, helper, ready}})
	if err != nil || r.ExitCode != 5 || r.Memory == nil {
		t.Fatalf("%+v %v", r, err)
	}
	if !strings.Contains(string(r.Stdout), filepath.Base(parent)+"/job-") {
		t.Fatalf("the launcher ran outside a try cgroup: %s", r.Stdout)
	}
	if r.Memory.PeakBytes < 128<<20 || r.Memory.OOMKills != 0 {
		t.Fatalf("try memory %+v", *r.Memory)
	}
	if r.PeakRSSBytes <= 0 || r.PeakRSSBytes >= 128<<20 {
		t.Fatalf("launcher RSS %d includes the unreaped child", r.PeakRSSBytes)
	}
	pid, _ := strconv.Atoi(waitForFile(t, ready))
	if pid <= 0 {
		t.Fatal("helper pid")
	}
	if state, _ := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat")); len(state) > 0 && !strings.Contains(string(state), ") Z ") {
		t.Fatalf("leftover child still runs: %s", state)
	}
	assertNoTryCgroups(t, parent)
	t.Log("memory.peak", r.Memory.PeakBytes, "launcher RSS", r.PeakRSSBytes, "limit", r.Memory.LimitBytes)
}

// The process group stays in effect inside the try cgroup (run adds the
// parent-death signal to the same attributes), and a failed start, a
// cancellation or a signal leaves no cgroup behind.
func TestTryCgroupKeepsProcessGroupAndCleansUpAfterFailures(t *testing.T) {
	c, parent := delegatedContext(t)
	r, err := c.Run(t.Context(), Command{Path: "/bin/sh", Args: []string{"-c", `ps -o pgid= -p $$; echo $$`}})
	if err != nil || r.Memory == nil {
		t.Fatalf("%+v %v", r, err)
	}
	fields := strings.Fields(string(r.Stdout))
	if len(fields) < 2 || fields[0] != fields[1] {
		t.Fatalf("not a process group leader: %q", r.Stdout)
	}
	if _, err := c.Run(t.Context(), Command{Path: "/nonexistent/compiler"}); err == nil {
		t.Fatal("missing executable started")
	}
	assertNoTryCgroups(t, parent)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if _, err := c.Run(ctx, Command{Path: "/bin/sh", Args: []string{"-c", "sleep 60 & sleep 60"}}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancellation: %v", err)
	}
	assertNoTryCgroups(t, parent)
	// An ordinary exit 137 is not an OOM kill in the try's counter.
	r, err = c.Run(t.Context(), Command{Path: "/bin/sh", Args: []string{"-c", "kill -9 $$"}})
	if err != nil || r.Signal != int32(syscall.SIGKILL) || r.Memory == nil || r.Memory.OOMKills != 0 {
		t.Fatalf("%+v %v", r, err)
	}
	assertNoTryCgroups(t, parent)
}

// Leave a process alive in the try even when its worker is killed.
func startTrySleeper(t *testing.T, c *Context) string {
	t.Helper()
	g, err := c.newJobGroup()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := g.finish(); err != nil {
			t.Error(err)
		}
	})
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	g.attach(cmd.SysProcAttr)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return g.dir
}

func TestTryCgroupCleanupAfterWorkerKill(t *testing.T) {
	if ready := os.Getenv("CUENCA_TEST_WORKER_READY"); ready != "" {
		dir := startTrySleeper(t, &Context{jobCgroups: os.Getenv("CUENCA_TEST_CGROUP")})
		if err := os.WriteFile(ready, []byte(dir+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		return
	}

	c, parent := delegatedContext(t)
	sibling := startTrySleeper(t, c)
	ready := filepath.Join(t.TempDir(), "ready")
	worker := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$")
	worker.Env = append(os.Environ(), "CUENCA_TEST_WORKER_READY="+ready)
	worker.Stderr = os.Stderr
	if err := worker.Start(); err != nil {
		t.Fatal(err)
	}
	pid := worker.Process.Pid
	t.Cleanup(func() {
		if worker.ProcessState == nil {
			_ = worker.Process.Kill()
			_ = worker.Wait()
			_ = RemoveWorkerCgroups(parent, pid)
		}
	})
	dir := waitForFile(t, ready)
	if err := worker.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := worker.Wait(); err == nil {
		t.Fatal("worker exited successfully")
	}
	if cgroupField(filepath.Join(dir, "cgroup.events"), "populated") != 1 {
		t.Fatal("no surviving process to clean up")
	}
	if err := RemoveWorkerCgroups(parent, pid); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat after cleanup: %v", err)
	}
	if cgroupField(filepath.Join(sibling, "cgroup.events"), "populated") != 1 {
		t.Fatal("cleanup disturbed a sibling try")
	}
}
