//go:build !linux

package execution

import "os/exec"

// run starts the command and waits for it. This system has no parent-death
// signal: a command outlives a worker that dies without a cancellation of
// its jobs.
func run(cmd *exec.Cmd) error {
	return cmd.Run()
}
