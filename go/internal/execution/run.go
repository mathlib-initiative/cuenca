package execution

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
)

const MaxCapturedOutput = 8 << 20

var (
	ErrOutputLimit   = errors.New("command output exceeds capture limit")
	ErrMissingOutput = errors.New("command did not produce a declared output")
)

type Command struct {
	Path      string
	Args      []string
	Env       map[string]string
	Directory string
	Outputs   []string
}

type Result struct {
	ExitCode                         int32
	Signal                           int32 // zero for a normal exit; ExitCode is 128+Signal otherwise
	CoreDumped                       bool  // the wait status reports a core dump
	Stdout, Stderr                   []byte
	StdoutTruncated, StderrTruncated bool
	OutputBytes                      int64
	Duration                         time.Duration
	// PeakRSSBytes is the process high-water RSS, not aggregate cgroup memory.
	// It is zero when the operating system does not supply this measurement.
	PeakRSSBytes int64
	// Memory measures the try's own cgroup (SetJobCgroups): the launcher and
	// every child. It is nil when the command shared the caller's cgroup.
	Memory *MemoryUsage
}

// Run removes stale outputs, kills the process group on cancellation, bounds
// diagnostics, and publishes a result only after all outputs are validated.
// On Linux the kernel kills the process when the caller's process dies.
// Admission and artifact registration belong to the caller.
func (c *Context) Run(ctx context.Context, command Command) (result Result, err error) {
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if !filepath.IsAbs(command.Path) {
		return result, fmt.Errorf("command path must be absolute")
	}
	directory := c.ResolveDirectory(command.Directory)
	outputs := make([]string, len(command.Outputs))
	for i, path := range command.Outputs {
		if !filepath.IsAbs(path) {
			path = filepath.Join(directory, path)
		}
		outputs[i] = path
	}
	rooted, err := c.openOutputs(outputs)
	if err != nil {
		return result, err
	}
	defer closeOutputs(rooted)
	published := false
	defer func() {
		if published {
			return
		}
		for i, path := range outputs {
			if e := removeOutput(path, rooted, i); e != nil && !errors.Is(e, os.ErrNotExist) {
				err = errors.Join(err, fmt.Errorf("remove partial output %q: %w", path, e))
			}
		}
	}()
	for i, path := range outputs {
		if err := prepareOutput(path, rooted, i); err != nil {
			return result, fmt.Errorf("prepare output: %w", err)
		}
		if err := removeOutput(path, rooted, i); err != nil && !errors.Is(err, os.ErrNotExist) {
			return result, fmt.Errorf("remove stale output: %w", err)
		}
	}
	cmd := exec.CommandContext(ctx, command.Path, command.Args...)
	cmd.Dir = directory
	cmd.Env = c.commandEnvironment(directory, command.Env)
	cmd.ExtraFiles = c.files
	finishSandbox, err := c.offlineCommand(cmd, command, directory)
	if err != nil {
		return result, err
	}
	group, err := c.newJobGroup()
	if err != nil {
		_ = finishSandbox()
		return result, fmt.Errorf("create job cgroup: %w", err)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	group.attach(cmd.SysProcAttr)
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 30 * time.Second
	stdout, stderr := &limitedBuffer{}, &limitedBuffer{}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	start := time.Now()
	runErr := run(cmd)
	result.Duration = time.Since(start)
	// Measure and remove the try's cgroup on every path, also after a
	// failed start, a signal or a cancellation. Killing what remains first
	// also closes descriptors that leftover processes hold.
	memory, groupErr := group.finish()
	result.Memory = memory
	sandboxErr := finishSandbox()
	if groupErr != nil {
		sandboxErr = errors.Join(sandboxErr, fmt.Errorf("remove job cgroup: %w", groupErr))
	}
	result.Stdout, result.Stderr = stdout.Bytes(), stderr.Bytes()
	result.StdoutTruncated, result.StderrTruncated = stdout.overflow, stderr.overflow
	if cmd.ProcessState != nil {
		result.ExitCode = int32(cmd.ProcessState.ExitCode())
		if wait, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && wait.Signaled() {
			result.Signal = int32(wait.Signal())
			result.CoreDumped = wait.CoreDump()
			result.ExitCode = 128 + result.Signal
		}
		if usage, ok := cmd.ProcessState.SysUsage().(*syscall.Rusage); ok {
			switch runtime.GOOS {
			case "linux":
				result.PeakRSSBytes = usage.Maxrss * 1024
			case "darwin":
				result.PeakRSSBytes = usage.Maxrss
			}
		}
	}
	if c.offline != nil && result.Signal != 0 {
		// This wait status belongs to bwrap, not the compiler. It must not be
		// exposed as a compiler signal (or confused with a compiler panic).
		sandboxErr = fmt.Errorf("sandbox launcher terminated by signal %d: %w", result.Signal, sandboxErr)
		result.Signal, result.CoreDumped = 0, false
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if sandboxErr != nil {
		return result, sandboxErr
	}
	if runErr != nil {
		if errors.Is(runErr, exec.ErrWaitDelay) {
			// The command exited 0, but its captured output is incomplete:
			// an executor fault, which another try can pass.
			return result, fmt.Errorf("command output did not end within %s of its exit: %w", cmd.WaitDelay, runErr)
		}
		if _, ok := errors.AsType[*exec.ExitError](runErr); !ok {
			return result, fmt.Errorf("start command: %w", runErr)
		}
		if result.ExitCode < 0 {
			return result, fmt.Errorf("command has no exit status: %w", runErr)
		}
	}
	if stdout.overflow || stderr.overflow {
		return result, ErrOutputLimit
	}
	if result.ExitCode != 0 {
		return result, nil
	}
	for i, path := range outputs {
		info, err := outputInfo(path, rooted, i)
		if err != nil || !info.Mode().IsRegular() {
			return result, fmt.Errorf("%w: %q", ErrMissingOutput, path)
		}
		result.OutputBytes += info.Size()
	}
	published = true
	return result, nil
}

type limitedBuffer struct {
	buf      bytes.Buffer
	overflow bool
}

func (b *limitedBuffer) Bytes() []byte { return b.buf.Bytes() }

func (b *limitedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	room := MaxCapturedOutput - b.buf.Len()
	if len(p) > room {
		p = p[:room]
		b.overflow = true
	}
	_, _ = b.buf.Write(p)
	return n, nil
}
