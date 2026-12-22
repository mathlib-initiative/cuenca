package execution

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// MemoryUsage measures one command try in its own cgroup v2: the launcher and
// every child it starts. It is distinct from Result.PeakRSSBytes, the high-water
// RSS from wait statistics, which can include a reaped child on Linux.
type MemoryUsage struct {
	// PeakBytes is the try cgroup's memory.peak, including page cache charged
	// to the try. It is -1 when the kernel has no memory.peak.
	PeakBytes int64
	// OOMKills is oom_kill of the try cgroup's memory.events: processes of
	// this try killed by an OOM killer, wherever the limit was reached. A new
	// cgroup starts at zero. It is -1 when the counter is unavailable.
	OOMKills int64
	// LimitBytes is the smallest memory.max of the try cgroup and its
	// ancestors, the limit in effect for the try. Zero means no limit.
	LimitBytes int64
}

// SetJobCgroups runs each later command try in a fresh child cgroup of parent.
// parent must be a delegated cgroup v2 directory without processes of its
// own (systemd's Delegate= with DelegateSubgroup=). The context enables the
// memory and pids controllers for its children. Empty parent disables it:
// commands then share the caller's cgroup and Result.Memory stays nil.
func (c *Context) SetJobCgroups(parent string) error {
	if parent == "" {
		c.jobCgroups = ""
		return nil
	}
	if err := enableJobCgroups(parent); err != nil {
		return err
	}
	c.jobCgroups = parent
	return nil
}

// JobCgroups returns the parent set by SetJobCgroups.
func (c *Context) JobCgroups() string { return c.jobCgroups }

func cgroupNumber(path string) int64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return -1
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return -1
	}
	return n
}

func cgroupField(path, key string) int64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return -1
	}
	for line := range strings.Lines(string(b)) {
		parts := strings.Fields(line)
		if len(parts) >= 2 && parts[0] == key {
			if n, err := strconv.ParseInt(parts[1], 10, 64); err == nil {
				return n
			}
		}
	}
	return -1
}

// effectiveLimit walks from dir up through every cgroup directory (each has
// cgroup.controllers) and returns the smallest finite memory.max.
func effectiveLimit(dir string) int64 {
	var limit int64
	for {
		if n := cgroupNumber(filepath.Join(dir, "memory.max")); n > 0 && (limit == 0 || n < limit) {
			limit = n
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return limit
		}
		if _, err := os.Stat(filepath.Join(parent, "cgroup.controllers")); err != nil {
			return limit
		}
		dir = parent
	}
}
