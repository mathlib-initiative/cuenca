package buildcontext

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestLakeSandboxIsolationOnHost is opt-in, like TestOfflineNativeIsolation
// in package execution: it needs the pinned runtime root filesystem (with
// /bin/sh and coreutils), the operator's bwrap, and unprivileged overlayfs in
// a user namespace. It uses only generated dummy data below /tmp.
func TestLakeSandboxIsolationOnHost(t *testing.T) {
	rootfs, bwrap := os.Getenv("CUENCA_NATIVE_EXECUTOR_ROOTFS"), os.Getenv("CUENCA_NATIVE_EXECUTOR_BWRAP")
	if rootfs == "" || bwrap == "" {
		t.Skip("native executor fixture not configured")
	}
	sandbox := &LakeSandbox{Bubblewrap: bwrap, RootFS: rootfs}
	if err := sandbox.Validate(); err != nil {
		t.Fatal(err)
	}
	base, err := os.MkdirTemp("/tmp", "lake-sandbox-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = removeOverlayTree(base) })
	store := filepath.Join(base, "store")
	existing := artifactFileName("shared bytes", "olean")
	writeCacheTestFile(t, filepath.Join(store, "artifacts", existing), "shared bytes", 0444)
	// The published bytes of a name cover the bytes of an unpublished build.
	writeCacheTestFile(t, filepath.Join(store, UnpublishedDirectoryName, "artifacts", existing), "colliding bytes", 0444)
	writeCacheTestFile(t, filepath.Join(store, "projects", "other", privateIndexName, "secret"), "other project", 0600)
	writeCacheTestFile(t, filepath.Join(base, "config", "identity", "key.pem"), "dummy key", 0600)
	writeCacheTestFile(t, filepath.Join(base, "other-workspace", "decoy"), "other workspace", 0600)
	work := filepath.Join(base, "work")
	writeCacheTestFile(t, filepath.Join(work, "module.olean"), "workspace bytes", 0644)
	toolchain := filepath.Join(base, "toolchain")
	writeCacheTestFile(t, filepath.Join(toolchain, "bin", "lake"), `#!/bin/sh
set -u
report() { printf '%s\n' "$1" >> "$LAKE_DIST_PRODUCED_LOG"; }
artifacts="$LAKE_CACHE_DIR/artifacts"
test "$(cat "$artifacts/$LAKE_TEST_EXISTING" 2>/dev/null)" = 'shared bytes' && report lower-readable
printf hash > "$LAKE_TEST_WORK/.lake/packages/proofwidgets/widget/package-lock.json.hash" && report wrote-hash
printf 'new bytes' > "$artifacts/$LAKE_TEST_NEW" && report wrote-new
chmod u+w "$artifacts/$LAKE_TEST_EXISTING" 2>/dev/null && printf changed > "$artifacts/$LAKE_TEST_EXISTING" 2>/dev/null && report changed-own-view
ln "$LAKE_TEST_WORK/module.olean" "$artifacts/linked" 2>/dev/null && report hard-linked
test -e "$LAKE_TEST_BASE/config/identity/key.pem" && report saw-config
test -e /config && report saw-config-root
test -e "$LAKE_TEST_BASE/other-workspace/decoy" && report saw-other-workspace
test -e "$LAKE_TEST_STORE/projects/other" && report saw-other-index
test -e "$LAKE_TEST_STORE/artifacts" && report saw-store
touch "$LAKE_TEST_BASE/result/result.json" 2>/dev/null
test -n "${HOST_SECRET:-}" && report saw-secret
test -n "${LAKE_DIST_TOKEN:-}" && report has-token
grep -qF "$LAKE_DIST_TOKEN" /proc/1/cmdline && report token-in-arguments
command -v python3 >/dev/null || report no-python3
python3 -c '
import os, sys
pid, script, log = sys.argv[1], os.path.realpath(sys.argv[2]), os.environ["LAKE_DIST_PRODUCED_LOG"]
fds = "/proc/%s/fd" % pid
found = []
for name in sorted(os.listdir(fds), key=int):
    if int(name) <= 2:
        continue
    try:
        target = os.readlink(os.path.join(fds, name))
    except OSError:
        continue
    if target != script:
        found.append("inherited-descriptor:fd=%s:target=%s" % (name, target))
with open(log, "a") as out:
    for line in found:
        out.write(line + "\n")
' "$$" "$0"
exit 7
`, 0755)
	writeCacheTestFile(t, filepath.Join(work, ".lake/packages/proofwidgets/widget/package-lock.json"), "{}", 0644)
	produced := filepath.Join(base, "result", "produced.log")
	writeCacheTestFile(t, produced, "", 0600)
	view := filepath.Join(store, "projects", "tauceti", publicIndexWork)
	for _, path := range []string{filepath.Join(view, "outputs"), filepath.Join(view, "artifacts")} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	overlay, err := openBuildOverlay(&CacheProfile{Directory: store, Sandbox: sandbox}, "probe", nil)
	if err != nil {
		t.Fatal(err)
	}
	c := Description{Workspace: work, LakeDir: filepath.Join(work, ".lake"), ToolchainRoot: toolchain}
	lock, err := Lock(filepath.Join(store, "cuenca.lock"), true, true)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	runner := newHeadRunner(c, sandbox, nil)
	runner.sync = lock
	runner.mounts.writable = append(runner.mounts.writable, produced)
	runner.mounts.view, runner.mounts.store = view, store
	runner.mounts.lowers, runner.mounts.upper, runner.mounts.work = overlay.lowers, overlay.upper, overlay.work
	newName := artifactFileName("new bytes", "olean")
	env := []string{"PATH=/usr/bin:/bin", "HOST_SECRET=dummy", "LAKE_DIST_TOKEN=" + strings.Repeat("5c", 32), "LAKE_CACHE_DIR=" + view, "LAKE_DIST_PRODUCED_LOG=" + produced,
		"LAKE_TEST_EXISTING=" + existing, "LAKE_TEST_NEW=" + newName, "LAKE_TEST_WORK=" + work, "LAKE_TEST_BASE=" + base, "LAKE_TEST_STORE=" + store}
	var out bytes.Buffer
	err = runner.run(t.Context(), env, []string{"probe"}, &out, &out)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 7 || runner.unsettled {
		t.Fatalf("sandboxed Lake result: %v, unsettled %t, output %s", err, runner.unsettled, &out)
	}
	got := strings.Fields(readIndexTestText(t, produced))
	if want := []string{"lower-readable", "wrote-hash", "wrote-new", "changed-own-view", "has-token"}; !slices.Equal(got, want) {
		t.Fatalf("sandbox probe = %q, want %q; output %s", got, want, &out)
	}
	if text, mode := readTestArtifact(t, filepath.Join(store, "artifacts", existing)); text != "shared bytes" || mode.Perm() != 0444 {
		t.Fatalf("the shared artifact changed: %q %v", text, mode)
	}
	// The result directory is not bound; a write there stays in the tmpfs.
	if _, err := os.Lstat(filepath.Join(base, "result", "result.json")); !os.IsNotExist(err) {
		t.Fatalf("the sandbox wrote the result directory: %v", err)
	}
	if err := overlay.finish(nil, true, nil); err != nil {
		t.Fatal(err)
	}
	if text, _ := readTestArtifact(t, filepath.Join(store, UnpublishedDirectoryName, "artifacts", newName)); text != "new bytes" {
		t.Fatalf("the new artifact was not ingested: %q", text)
	}
	if _, err := os.Lstat(filepath.Join(store, "artifacts", newName)); !os.IsNotExist(err) {
		t.Fatalf("an unpublished build wrote to the published artifacts: %v", err)
	}
	if text, _ := readTestArtifact(t, filepath.Join(store, "artifacts", existing)); text != "shared bytes" {
		t.Fatalf("ingest replaced a shared artifact: %q", text)
	}
}
