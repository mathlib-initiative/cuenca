package execution

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// jobGroupRemoveTimeout bounds the wait for the kernel to empty a try's
// cgroup after its processes are killed.
const jobGroupRemoveTimeout = 10 * time.Second

func enableJobCgroups(parent string) error {
	if _, err := os.Stat(filepath.Join(parent, "cgroup.controllers")); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(parent, "cgroup.subtree_control"), []byte("+memory +pids"), 0)
}

// jobGroup is the cgroup of one command try. The command starts in it
// (clone3 CLONE_INTO_CGROUP), so even the launcher's first child is counted.
type jobGroup struct {
	dir string
	fd  *os.File
}

func (c *Context) newJobGroup() (*jobGroup, error) {
	if c.jobCgroups == "" {
		return nil, nil
	}
	dir, err := os.MkdirTemp(c.jobCgroups, jobPrefix(os.Getpid()))
	if err != nil {
		return nil, err
	}
	fd, err := os.Open(dir)
	if err != nil {
		_ = syscall.Rmdir(dir)
		return nil, err
	}
	return &jobGroup{dir: dir, fd: fd}, nil
}

// attach keeps the caller's process-group flag; run adds the parent-death
// signal.
func (g *jobGroup) attach(attr *syscall.SysProcAttr) {
	if g == nil {
		return
	}
	attr.UseCgroupFD = true
	attr.CgroupFD = int(g.fd.Fd())
}

// finish measures the try and removes its cgroup. It kills what is left of
// the try first, so also a failed or canceled try leaves no cgroup.
func (g *jobGroup) finish() (*MemoryUsage, error) {
	if g == nil {
		return nil, nil
	}
	usage := &MemoryUsage{
		PeakBytes:  cgroupNumber(filepath.Join(g.dir, "memory.peak")),
		OOMKills:   cgroupField(filepath.Join(g.dir, "memory.events"), "oom_kill"),
		LimitBytes: effectiveLimit(g.dir),
	}
	defer g.fd.Close()
	return usage, removeJobGroup(g.dir)
}

func removeJobGroup(dir string) error {
	// cgroup.kill needs Linux 5.14; otherwise kill the listed processes.
	killAll := func() {
		if err := os.WriteFile(filepath.Join(dir, "cgroup.kill"), []byte("1"), 0); err == nil || !errors.Is(err, os.ErrNotExist) {
			return
		}
		b, _ := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
		for line := range strings.Lines(string(b)) {
			if pid, err := strconv.Atoi(strings.TrimSpace(line)); err == nil && pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	}
	deadline := time.Now().Add(jobGroupRemoveTimeout)
	for {
		killAll()
		err := syscall.Rmdir(dir)
		if err == nil || errors.Is(err, syscall.ENOENT) {
			return nil
		}
		if !errors.Is(err, syscall.EBUSY) || time.Now().After(deadline) {
			return &os.PathError{Op: "rmdir", Path: dir, Err: err}
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func jobPrefix(pid int) string {
	return "job-" + strconv.Itoa(pid) + "-"
}

// RemoveWorkerCgroups removes tries left by a worker after its parent reaps it.
// Workers share the delegated parent, so match the complete PID field.
func RemoveWorkerCgroups(parent string, pid int) error {
	if parent == "" {
		return nil
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		return err
	}
	prefix := jobPrefix(pid)
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), prefix) {
			err = errors.Join(err, removeJobGroup(filepath.Join(parent, entry.Name())))
		}
	}
	return err
}
