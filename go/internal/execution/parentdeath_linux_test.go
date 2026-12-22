package execution

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// processGone reports whether the process has ended. A process that ended
// stays a zombie until its parent reaps it; the parent of an orphan can be a
// process that never reaps, so a zombie counts as gone.
func processGone(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	// The state follows the command name, which is in parentheses.
	fields := strings.Fields(string(b[strings.LastIndexByte(string(b), ')')+1:]))
	return len(fields) > 0 && (fields[0] == "Z" || fields[0] == "X")
}

func TestCommandDiesWithItsWorker(t *testing.T) {
	if dir := os.Getenv("CUENCA_PARENT_DEATH_HELPER"); dir != "" {
		// The helper is the worker: it runs a long command and blocks.
		c, err := NewContext(dir, nil)
		if err != nil {
			panic(err)
		}
		go c.Run(context.Background(), Command{Path: "/bin/sh", Args: []string{"-c", "echo $$ > pid.tmp && mv pid.tmp pid && exec sleep 300"}})
		for {
			if b, err := os.ReadFile(filepath.Join(dir, "pid")); err == nil {
				fmt.Print(string(b))
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(time.Hour)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	helper := exec.Command(exe, "-test.run=^TestCommandDiesWithItsWorker$")
	helper.Env = append(os.Environ(), "CUENCA_PARENT_DEATH_HELPER="+t.TempDir())
	stdout, err := helper.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	defer helper.Wait()
	defer helper.Process.Kill()
	line := make(chan string, 1)
	go func() {
		s := bufio.NewScanner(stdout)
		s.Scan()
		line <- s.Text()
	}()
	var pid int
	select {
	case l := <-line:
		if pid, err = strconv.Atoi(strings.TrimSpace(l)); err != nil {
			t.Fatalf("helper printed %q", l)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the helper did not start its command")
	}
	defer syscall.Kill(pid, syscall.SIGKILL)
	if processGone(pid) {
		t.Fatal("the command ended while its worker lives")
	}
	if err := helper.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = helper.Wait()
	deadline := time.Now().Add(5 * time.Second)
	for !processGone(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("the command %d outlives its killed worker", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestCommandLivesWhileThreadsEnd(t *testing.T) {
	// The parent-death signal belongs to the thread that started the
	// command. Goroutines that lock their thread and return end that thread;
	// garbage collections move goroutines between threads. A command must
	// survive both while its worker lives.
	c, err := NewContext(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var churn sync.WaitGroup
	for range 4 {
		churn.Add(1)
		go func() {
			defer churn.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				done := make(chan struct{})
				go func() {
					runtime.LockOSThread()
					_ = make([]byte, 64<<10)
					close(done)
				}()
				<-done
				runtime.GC()
			}
		}()
	}
	var jobs sync.WaitGroup
	failures := make(chan error, 64)
	for range 8 {
		jobs.Add(1)
		go func() {
			defer jobs.Done()
			for range 4 {
				r, err := c.Run(t.Context(), Command{Path: "/bin/sleep", Args: []string{"0.5"}})
				if err != nil || r.ExitCode != 0 {
					failures <- fmt.Errorf("exit %d, %v", r.ExitCode, err)
					return
				}
			}
		}()
	}
	jobs.Wait()
	close(stop)
	churn.Wait()
	close(failures)
	for err := range failures {
		t.Error("a command of a living worker ended:", err)
	}
}
