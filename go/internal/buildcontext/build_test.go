package buildcontext

import (
	"context"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A child that outlives its group's first process, as after a kill that
// arrived during a fork, is killed too.
func TestEmptyGroupKillsTheChildrenThatAKillOfTheFirstProcessLeft(t *testing.T) {
	if _, err := exec.LookPath("pgrep"); err != nil {
		t.Skip("the test counts the members of a process group with pgrep")
	}
	cmd := exec.Command("sh", "-c", "sleep 100 & sleep 100 & wait")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := cmd.Process.Pid
	// The shell has started its children when the group has three members.
	members := func() int {
		out, _ := exec.Command("pgrep", "-g", strconv.Itoa(pgid)).Output()
		n := 0
		for _, b := range out {
			if b == '\n' {
				n++
			}
		}
		return n
	}
	for deadline := time.Now().Add(5 * time.Second); members() < 3; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the group has %d members", members())
		}
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if members() == 0 {
		t.Fatal("the kill of the shell left no child; the test proves nothing")
	}
	emptyGroup(pgid)
	for deadline := time.Now().Add(5 * time.Second); members() != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d processes of the group are still alive", members())
		}
	}
}

// buildWithCache is BuildReporting for a test that does not watch the end of
// Lake's build command.
func buildWithCache(ctx context.Context, filename string, args, base []string, cache *CacheProfile, outputs string, stdout, stderr io.Writer) error {
	return BuildReporting(ctx, filename, BuildRequest{Arguments: args}, base, cache, outputs, stdout, stderr, nil)
}

func TestUnsupportedFrontendFailsBeforeWorkspaceAccess(t *testing.T) {
	request := BuildRequest{Frontend: "/unknown"}
	err := BuildReporting(t.Context(), "missing", request, nil, nil, "", io.Discard, io.Discard, nil)
	if err == nil || !strings.Contains(err.Error(), "invalid build frontend") {
		t.Fatalf("unexpected error: %v", err)
	}
}
