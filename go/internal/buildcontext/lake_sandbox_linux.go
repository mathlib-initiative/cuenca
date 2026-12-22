package buildcontext

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"
)

// runSandboxed starts the bwrap launcher and waits for it. The kernel sends
// SIGKILL to the launcher when the thread that started it ends, so the
// sandbox dies with the build also when the build is killed; bwrap's
// --die-with-parent then ends the PID namespace. The parent-death signal
// belongs to the thread: the goroutine stays on its thread until the wait
// returns (as in execution/start_linux.go).
func runSandboxed(cmd *exec.Cmd) error {
	cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	return cmd.Run()
}

// cloneFile makes out share in's data extents (FICLONE). The clone is a
// snapshot: later writes to in do not change out.
func cloneFile(out, in *os.File) error {
	return unix.IoctlFileClone(int(out.Fd()), int(in.Fd()))
}

// renameNoReplace moves a file between two directories of one filesystem.
// renameat2(RENAME_NOREPLACE) fails with EEXIST and never replaces a name.
// A filesystem without that flag uses link and unlink of the same private
// file, which also never replaces a name.
func renameNoReplace(fromDir *os.File, from string, toDir *os.File, to string) error {
	err := unix.Renameat2(int(fromDir.Fd()), from, int(toDir.Fd()), to, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) {
		return linkNoReplace(fromDir, from, toDir, to)
	}
	return err
}
