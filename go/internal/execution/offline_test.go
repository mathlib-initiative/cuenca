package execution

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// This fixture tests launcher protocol and host output confinement. Namespace
// enforcement needs the separate native Linux acceptance fixture with real bwrap.
func offlineFixture(t *testing.T) (*Context, string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("offline executor is Linux-only")
	}
	// The production service uses /state. /tmp is the supported isolated
	// fixture root, even when the outer harness sets TMPDIR elsewhere.
	base, err := os.MkdirTemp("/tmp", "offline-executor-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	workspace, rootfs, toolchain := filepath.Join(base, "source"), filepath.Join(base, "rootfs"), filepath.Join(base, "toolchain")
	for _, dir := range []string{workspace, rootfs, toolchain} {
		if err := os.Mkdir(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"proc", "dev", "tmp", "state", "opt/lean"} {
		if err := os.MkdirAll(filepath.Join(rootfs, path), 0755); err != nil {
			t.Fatal(err)
		}
	}
	launcher := filepath.Join(base, "bwrap")
	if err := os.WriteFile(launcher, []byte("#!/bin/sh\nwhile [ \"$1\" != -- ]; do\nif [ \"$1\" = --setenv ]; then export \"$2=$3\"; shift 3; else shift; fi\ndone\nshift\n\"$@\"\ncode=$?\nprintf '{\"exit-code\":%s}\\n' \"$code\" >&3\nexit \"$code\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	c, err := NewContext(workspace, []string{"PATH=/usr/bin:/bin", "TOP_SECRET=never", "LEAN_ABORT_ON_PANIC=1"})
	if err != nil {
		t.Fatal(err)
	}
	build := filepath.Join(workspace, ".lake", "build")
	if err := c.SetOffline(Profile{Mode: "offline", RootFS: rootfs, Bubblewrap: launcher}, toolchain, []string{build}); err != nil {
		t.Fatal(err)
	}
	return c, build
}

func TestOfflineExitStatusAndEnvironment(t *testing.T) {
	c, build := offlineFixture(t)
	out := filepath.Join(build, "result")
	result, err := c.Run(t.Context(), Command{Path: "/bin/sh", Env: map[string]string{"PROJECT_CFLAGS": "custom flag", "HOME": "/host/home"}, Args: []string{"-c", `test -z "$TOP_SECRET" && test "$PROJECT_CFLAGS" = 'custom flag' && test "$LEAN_ABORT_ON_PANIC" = 1 && test "$HOME" = /tmp && printf good > "$1"`, "sh", out}, Outputs: []string{out}})
	if err != nil || result.ExitCode != 0 || result.OutputBytes != 4 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	result, err = c.Run(t.Context(), Command{Path: "/bin/sh", Args: []string{"-c", "exit 134"}, Outputs: []string{out}})
	if err != nil || result.ExitCode != 134 || result.Signal != 0 {
		t.Fatalf("normalized bwrap exit must not imply a signal: %+v %v", result, err)
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed command kept output")
	}
}

func TestOfflineLauncherFailureIsExecutorError(t *testing.T) {
	c, build := offlineFixture(t)
	if err := os.WriteFile(c.offline.profile.Bubblewrap, []byte("#!/bin/sh\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	result, err := c.Run(t.Context(), Command{Path: "/bin/true", Outputs: []string{filepath.Join(build, "out")}})
	if err == nil || !strings.Contains(err.Error(), "completed child") || result.ExitCode != 1 {
		t.Fatalf("%+v %v", result, err)
	}
}

func TestOfflineCandidateLoaderVariablesNeverReachLauncher(t *testing.T) {
	c, _ := offlineFixture(t)
	command := Command{Path: "/bin/true", Env: map[string]string{"LD_LIBRARY_PATH": "/candidate/lib", "LD_PRELOAD": "/candidate/hook.so", "PROJECT": "value"}}
	cmd := exec.Command(command.Path)
	finish, err := c.offlineCommand(cmd, command, c.directory)
	if err != nil {
		t.Fatal(err)
	}
	// No process was started; finish closes both ends and reports that fact.
	defer finish()
	for _, entry := range cmd.Env {
		if strings.HasPrefix(entry, "LD_") || strings.HasPrefix(entry, "PROJECT=") {
			t.Fatalf("candidate variable on launcher: %s", entry)
		}
	}
	joined := strings.Join(cmd.Args, "\x00")
	for key, value := range command.Env {
		if !strings.Contains(joined, "--setenv\x00"+key+"\x00"+value) {
			t.Fatalf("child override missing: %s", key)
		}
	}
	if len(cmd.ExtraFiles) != 1 {
		t.Fatal("host ownership descriptors passed to launcher")
	}
}

func TestOfflineStatusRejectsDuplicateAndOversizedRecords(t *testing.T) {
	for name, script := range map[string]string{
		"duplicate": "printf '{\"exit-code\":0}\\n{\"exit-code\":0}\\n' >&3\n",
		"oversized": "head -c 5000 /dev/zero >&3\n",
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := offlineFixture(t)
			if err := os.WriteFile(c.offline.profile.Bubblewrap, []byte("#!/bin/sh\n"+script), 0755); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Run(t.Context(), Command{Path: "/bin/true"}); err == nil {
				t.Fatal("invalid sandbox status accepted")
			}
		})
	}
}

func TestOfflineOutputConfinementBeforeAndAfterCommand(t *testing.T) {
	c, build := offlineFixture(t)
	private := filepath.Join(t.TempDir(), "private")
	if err := os.WriteFile(private, []byte("preserved"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{private, filepath.Join(c.directory, "Source.lean")} {
		if _, err := c.Run(t.Context(), Command{Path: "/bin/true", Outputs: []string{path}}); err == nil {
			t.Fatalf("accepted output %s", path)
		}
	}
	link := filepath.Join(build, "escape")
	if err := os.Symlink(filepath.Dir(private), link); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Run(t.Context(), Command{Path: "/bin/true", Outputs: []string{filepath.Join(link, "private")}}); err == nil {
		t.Fatal("followed output parent symlink")
	}
	out := filepath.Join(build, "out")
	_, err := c.Run(t.Context(), Command{Path: "/bin/ln", Args: []string{"-s", private, out}, Outputs: []string{out}})
	if err == nil {
		t.Fatal("published escaping output symlink")
	}
	_, err = c.Run(t.Context(), Command{Path: "/usr/bin/mkfifo", Args: []string{out}, Outputs: []string{out}})
	if err == nil {
		t.Fatal("published special output")
	}
	b, err := os.ReadFile(private)
	if err != nil || string(b) != "preserved" {
		t.Fatalf("outside data changed: %q %v", b, err)
	}
}

func TestOfflineCancellation(t *testing.T) {
	c, _ := offlineFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.Run(ctx, Command{Path: "/bin/sleep", Args: []string{"10"}})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatalf("cancellation: %v %s", err, time.Since(start))
	}
}

func TestOfflineProfileRejectsUnsafeMounts(t *testing.T) {
	c, build := offlineFixture(t)
	p := c.offline.profile
	if err := c.SetOffline(p, c.offline.toolchain, []string{c.directory}); err == nil {
		t.Fatal("writable source root accepted")
	}
	if err := c.SetOffline(p, c.offline.toolchain, []string{build, filepath.Join(build, "nested")}); err == nil {
		t.Fatal("overlapping build roots accepted")
	}
	if err := c.SetOffline(p, c.offline.toolchain, []string{t.TempDir()}); err == nil {
		t.Fatal("outside build root accepted")
	}
	p.RootFS = "/"
	if err := p.Validate(); err == nil {
		t.Fatal("host root accepted as image")
	}
	p = c.offline.profile
	p.Mode = "trusted"
	if err := p.Validate(); err == nil {
		t.Fatal("ignored isolation settings")
	}
}
