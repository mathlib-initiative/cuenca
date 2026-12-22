package execution

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestPeakRSSIsPerProcessAndSurvivesFailure(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("process RSS is not available on this operating system")
	}
	if os.Getenv("CUENCA_RSS_HELPER") == "1" {
		memory := make([]byte, 64<<20)
		for i := range memory {
			memory[i] = byte(i)
		}
		runtime.KeepAlive(memory)
		os.Exit(42)
	}
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c, _ := NewContext(t.TempDir(), nil)
	large, err := c.Run(t.Context(), Command{Path: path,
		Args: []string{"-test.run=^TestPeakRSSIsPerProcessAndSurvivesFailure$"},
		Env:  map[string]string{"CUENCA_RSS_HELPER": "1"}})
	if err != nil || large.ExitCode != 42 || large.PeakRSSBytes < 64<<20 {
		t.Fatalf("failed process measurement: exit=%d RSS=%d error=%v", large.ExitCode, large.PeakRSSBytes, err)
	}
	small, err := c.Run(t.Context(), Command{Path: "/bin/sh", Args: []string{"-c", "exit 0"}})
	if err != nil || small.PeakRSSBytes <= 0 || small.PeakRSSBytes >= large.PeakRSSBytes {
		t.Fatalf("measurement includes a previous process: large=%d small=%d error=%v", large.PeakRSSBytes, small.PeakRSSBytes, err)
	}
}

func TestContextFixesDirectoryAndEnvironment(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "asset"), []byte("snapshot"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := []string{"VALUE=before", "PWD=/wrong"}
	c, err := NewContext(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	base[0] = "VALUE=after"
	t.Setenv("VALUE", "ambient")
	for _, cwd := range []string{"", "."} {
		r, err := c.Run(t.Context(), Command{Path: "/bin/sh", Args: []string{"-c", `printf '%s:%s:' "$VALUE" "$PWD"; cat asset`}, Directory: cwd})
		want := "before:" + c.Directory() + ":snapshot"
		if err != nil || string(r.Stdout) != want {
			t.Fatalf("got %q, %v; want %q", r.Stdout, err, want)
		}
	}
	r, err := c.Run(t.Context(), Command{Path: "/bin/sh", Args: []string{"-c", `printf '%s' "$VALUE"`}, Env: map[string]string{"VALUE": "job"}})
	if err != nil || string(r.Stdout) != "job" {
		t.Fatalf("job overlay: %+v, %v", r, err)
	}
}

func TestOutputValidationAndDiagnosticLimit(t *testing.T) {
	dir := t.TempDir()
	c, _ := NewContext(dir, nil)
	for _, tc := range []struct {
		name, script string
		exit         int32
		want         error
	}{
		{"stale", "true", 0, ErrMissingOutput},
		{"partial", `printf partial > out; exit 42`, 42, nil},
		{"overflow", fmt.Sprintf(`printf partial > out; head -c %d /dev/zero`, MaxCapturedOutput+1), 0, ErrOutputLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(dir, "out")
			if err := os.WriteFile(out, []byte("stale"), 0o600); err != nil {
				t.Fatal(err)
			}
			r, err := c.Run(t.Context(), Command{Path: "/bin/sh", Args: []string{"-c", tc.script}, Outputs: []string{"out"}})
			if !errors.Is(err, tc.want) || r.ExitCode != tc.exit {
				t.Fatalf("exit %d, stdout bytes %d, error %v", r.ExitCode, len(r.Stdout), err)
			}
			if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unpublished output remains: %v", err)
			}
			if tc.name == "overflow" && (len(r.Stdout) != MaxCapturedOutput || !r.StdoutTruncated || r.StderrTruncated) {
				t.Fatal("overflow diagnostics were lost or not marked")
			}
		})
	}
}

func TestSignalPreservesProcessResult(t *testing.T) {
	dir := t.TempDir()
	c, _ := NewContext(dir, nil)
	r, err := c.Run(t.Context(), Command{Path: "/bin/sh", Args: []string{"-c",
		`ulimit -c 0; printf 'compiler stdout'; printf 'compiler panic' >&2; printf partial > out; kill -ABRT $$`}, Outputs: []string{"out"}})
	if err != nil || r.Signal != int32(syscall.SIGABRT) || r.ExitCode != 128+int32(syscall.SIGABRT) ||
		string(r.Stdout) != "compiler stdout" || string(r.Stderr) != "compiler panic" || r.Duration <= 0 || r.PeakRSSBytes <= 0 {
		t.Fatalf("lost signaled result: %+v, %v", r, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "out")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial output survived signal: %v", err)
	}
}

func TestCancellationStopsDescendants(t *testing.T) {
	dir := t.TempDir()
	c, _ := NewContext(dir, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := c.Run(ctx, Command{Path: "/bin/sh", Args: []string{"-c", `sleep 60 & echo $! > child; printf partial > out; wait`}, Outputs: []string{"out"}})
		done <- err
	}()
	var pid int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(filepath.Join(dir, "child"))
		if err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
			if pid > 0 {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if pid == 0 {
		t.Fatal("child did not start")
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("runner did not stop")
	}
	if _, err := os.Stat(filepath.Join(dir, "out")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial output remains: %v", err)
	}
	// A dead child can remain a zombie until the system reaps it. A signal probe
	// alone cannot distinguish that state from a running descendant.
	state, err := c.Run(t.Context(), Command{Path: "/bin/ps", Args: []string{"-o", "stat=", "-p", strconv.Itoa(pid)}})
	if err != nil {
		t.Fatal(err)
	}
	if s := strings.TrimSpace(string(state.Stdout)); s != "" && !strings.HasPrefix(s, "Z") {
		t.Fatalf("descendant still running: %s", s)
	}
}
