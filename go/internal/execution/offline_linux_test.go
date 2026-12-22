package execution

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestOfflineNativeIsolation is opt-in and uses only generated dummy data. Run
// the test binary in a native UID10001 service with the pinned /opt/lean mount,
// NNP, no capabilities, and bounded CPU/memory/tasks/time. It never contacts a
// fleet API or reads a credential. The environment supplies immutable fixtures,
// not an admission bypass in production.
func TestOfflineNativeIsolation(t *testing.T) {
	rootfs, bwrap := os.Getenv("CUENCA_NATIVE_EXECUTOR_ROOTFS"), os.Getenv("CUENCA_NATIVE_EXECUTOR_BWRAP")
	if rootfs == "" || bwrap == "" {
		t.Skip("native executor fixture not configured")
	}
	base, err := os.MkdirTemp("/tmp", "native-executor-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(base)
	source := filepath.Join(base, "source")
	build := filepath.Join(source, ".lake", "build")
	if err := os.MkdirAll(build, 0755); err != nil {
		t.Fatal(err)
	}
	private := filepath.Join(base, "host-private")
	if err := os.WriteFile(private, []byte("dummy-host-data"), 0600); err != nil {
		t.Fatal(err)
	}
	lock, err := os.Open(private)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	c, err := NewContext(source, []string{"PATH=/opt/lean/bin:/usr/bin:/bin", "LEAN_SYSROOT=/opt/lean", "LEAN_ABORT_ON_PANIC=1", "SECRET_DUMMY=must-not-cross"}, lock)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SetOffline(Profile{Mode: "offline", RootFS: rootfs, Bubblewrap: bwrap}, "/opt/lean", []string{build}); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	probe := filepath.Join(source, "probe")
	input, err := os.Open(self)
	if err != nil {
		t.Fatal(err)
	}
	output, err := os.OpenFile(probe, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0755)
	if err != nil {
		t.Fatal(err)
	}
	_, copyErr := io.Copy(output, input)
	input.Close()
	output.Close()
	if copyErr != nil {
		t.Fatal(copyErr)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	marker := filepath.Join(build, "probe-result")
	result, err := c.Run(ctx, Command{Path: probe, Args: []string{"-test.run=^TestOfflineNativeProbe$", "--", "offline-native-probe", source, private, listener.Addr().String(), marker}, Outputs: []string{marker}})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("isolation probe: %+v %v stderr=%s", result, err, result.Stderr)
	}
	leanFile := filepath.Join(source, "Probe.lean")
	if err := os.WriteFile(leanFile, []byte("theorem answer : (1 : Nat) + 1 = 2 := rfl\n"), 0644); err != nil {
		t.Fatal(err)
	}
	olean, ilean, cfile := filepath.Join(build, "Probe.olean"), filepath.Join(build, "Probe.ilean"), filepath.Join(build, "Probe.c")
	result, err = c.Run(ctx, Command{Path: "/opt/lean/bin/lean", Args: []string{"-o", olean, "-i", ilean, "-c", cfile, leanFile}, Outputs: []string{olean, ilean, cfile}})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("Lean compile: %+v %v stderr=%s", result, err, result.Stderr)
	}
	// Obtain the trace from ordinary pinned Lake. Native archives require its
	// real trace schema; a made-up JSON object is not a valid pack fixture.
	if err := os.WriteFile(filepath.Join(source, "lakefile.toml"), []byte("name = \"offline_fixture\"\n[[lean_lib]]\nname = \"Probe\"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	lake := exec.CommandContext(ctx, "/opt/lean/bin/lake", "--no-cache", "build", "+Probe:leanArts")
	lake.Dir = source
	lake.Env = []string{"PATH=/opt/lean/bin:/usr/bin:/bin", "HOME=" + base, "TMPDIR=" + base, "LEAN_SYSROOT=/opt/lean", "LEAN_ABORT_ON_PANIC=1", "LAKE_NO_CACHE=true", "LAKE_ARTIFACT_CACHE=false", "LAKE_RESTORE_ARTIFACTS=false"}
	if output, err := lake.CombinedOutput(); err != nil {
		t.Fatalf("ordinary Lake trace fixture: %v %s", err, output)
	}
	trace := filepath.Join(build, "lib", "lean", "Probe.trace")
	if _, err := os.Stat(trace); err != nil {
		t.Fatal(err)
	}
	library, ir := filepath.Join(build, "lib", "lean"), filepath.Join(build, "ir")
	archive := filepath.Join(ir, "Probe.ltar")
	packArgs := []string{"-C", library, "-C", ir, archive, "Probe.trace"}
	for _, suffix := range []string{"olean", "olean.server", "olean.private", "ilean", "ir"} {
		if _, err := os.Stat(filepath.Join(library, "Probe."+suffix)); err == nil {
			packArgs = append(packArgs, "-i", "0", "Probe."+suffix)
		}
	}
	packArgs = append(packArgs, "-i", "1", "Probe.c")
	result, err = c.Run(ctx, Command{Path: "/opt/lean/bin/leantar", Args: packArgs, Outputs: []string{archive}})
	if err != nil || result.ExitCode != 0 || result.OutputBytes == 0 {
		t.Fatalf("native pack: %+v %v stderr=%s", result, err, result.Stderr)
	}
	result, err = c.Run(ctx, Command{Path: "/bin/sh", Args: []string{"-c", "kill -ABRT $$"}})
	if err != nil || result.ExitCode != 134 || result.Signal != 0 {
		t.Fatalf("signal normalization: %+v %v", result, err)
	}
	t.Log("native isolation, descriptor closure, source protection, offline network, Lean compile, native pack, and normalized failure passed")
}

func TestOfflineNativeProbe(t *testing.T) {
	args := os.Args
	index := -1
	for i, arg := range args {
		if arg == "offline-native-probe" {
			index = i
			break
		}
	}
	if index < 0 {
		t.Skip("subprocess probe")
	}
	if len(args) != index+5 {
		t.Fatal("invalid fixture args")
	}
	source, private, endpoint, output := args[index+1], args[index+2], args[index+3], args[index+4]
	if _, err := os.ReadFile(private); err == nil {
		t.Fatal("outside host file visible")
	}
	if err := os.WriteFile(filepath.Join(source, "mutated"), []byte("x"), 0600); err == nil {
		t.Fatal("source is writable")
	}
	if os.Getenv("SECRET_DUMMY") != "" {
		t.Fatal("ambient secret crossed boundary")
	}
	for fd := 3; fd < 64; fd++ {
		dest, _ := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd))
		if dest == private {
			t.Fatal("host descriptor crossed boundary")
		}
	}
	if connection, err := net.DialTimeout("tcp", endpoint, 200*time.Millisecond); err == nil {
		connection.Close()
		t.Fatal("host network reachable")
	}
	if err := unix.Unshare(unix.CLONE_NEWUSER); err == nil {
		t.Fatal("nested user namespace permitted")
	}
	status, err := os.ReadFile("/proc/self/status")
	if err != nil || !strings.Contains(string(status), "NoNewPrivs:\t1") {
		t.Fatal("missing NNP/private proc")
	}
	if err := os.WriteFile(output, []byte("passed"), 0600); err != nil {
		t.Fatal(err)
	}
}
