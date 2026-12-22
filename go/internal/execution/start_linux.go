package execution

import (
	"os/exec"
	"runtime"
	"syscall"
)

// run starts the command and waits for it. The kernel sends SIGKILL to the
// command when the thread that started it ends, so a command dies with its
// worker also when the worker is killed. The parent-death signal belongs to
// the thread, not to the process: the goroutine stays on its thread from the
// start until the wait returns, so that the Go runtime cannot end that thread
// while the command runs.
func run(cmd *exec.Cmd) error {
	cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	return cmd.Run()
}
