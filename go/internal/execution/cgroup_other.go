//go:build !linux

package execution

import (
	"errors"
	"syscall"
)

func enableJobCgroups(string) error {
	return errors.New("job cgroups require Linux cgroup v2")
}

type jobGroup struct{}

func (c *Context) newJobGroup() (*jobGroup, error) { return nil, nil }

func (g *jobGroup) attach(*syscall.SysProcAttr) {}

func (g *jobGroup) finish() (*MemoryUsage, error) { return nil, nil }

func RemoveWorkerCgroups(string, int) error { return nil }
