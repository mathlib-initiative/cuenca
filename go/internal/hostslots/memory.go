package hostslots

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// Memory tracks the worker's cgroup. A delegated supervisor may have
// no limit of its own, and the slice also limits concurrent attempts.
type Memory struct {
	Events  string
	groups  []string
	meminfo string
}

func CurrentMemory() Memory {
	if path, ok := ownCgroup(); ok {
		return memoryAt("/sys/fs/cgroup", path)
	}
	return Memory{meminfo: "/proc/meminfo"}
}

func ownCgroup() (string, bool) {
	b, _ := os.ReadFile("/proc/self/cgroup")
	for line := range strings.Lines(string(b)) {
		if path, ok := strings.CutPrefix(strings.TrimSpace(line), "0::/"); ok {
			return path, true
		}
	}
	return "", false
}

// SupervisorLeaf names the leaf that systemd's DelegateSubgroup= gives the
// processes of a delegated native unit (deploy/host/native_executor.py).
const SupervisorLeaf = "supervisor"

// JobCgroups returns the delegated cgroup whose supervisor leaf holds this
// process. A worker starts each compiler try in a sibling of that leaf: the
// leaf's own memory.events does not count an OOM kill there. Empty means no
// usable delegation (a container, a test, an undelegated unit), and commands
// share the worker's cgroup.
func JobCgroups() string {
	path, ok := ownCgroup()
	if !ok {
		return ""
	}
	return jobCgroupsAt("/sys/fs/cgroup", path)
}

func jobCgroupsAt(root, path string) string {
	own := filepath.Join(root, filepath.Clean("/"+path))
	parent := filepath.Dir(own)
	if filepath.Base(own) != SupervisorLeaf || parent == root || !strings.HasPrefix(parent, root+"/") {
		return ""
	}
	// Delegation makes the parent's control files writable by this user.
	if syscall.Access(filepath.Join(parent, "cgroup.subtree_control"), 2) != nil ||
		syscall.Access(filepath.Join(parent, "cgroup.procs"), 2) != nil {
		return ""
	}
	return parent
}

func memoryAt(root, path string) Memory {
	m := Memory{meminfo: "/proc/meminfo"}
	for dir := filepath.Join(root, filepath.Clean("/"+path)); ; dir = filepath.Dir(dir) {
		// Shared commands run in the worker leaf, even when named supervisor.
		if m.Events == "" {
			events := filepath.Join(dir, "memory.events")
			if _, err := os.Stat(events); err == nil {
				m.Events = events
			}
		}
		if number(filepath.Join(dir, "memory.max")) > 0 {
			m.groups = append(m.groups, dir)
		}
		if dir == root {
			break
		}
	}
	return m
}

// Unavailable counters are distinct from zero: a failed initial read
// must not turn an old OOM into a new one.
func field(data, key string) int64 {
	for line := range strings.Lines(data) {
		parts := strings.Fields(line)
		if len(parts) >= 2 && parts[0] == key {
			if n, err := strconv.ParseInt(parts[1], 10, 64); err == nil {
				return n
			}
		}
	}
	return -1
}

func number(path string) int64 {
	b, _ := os.ReadFile(path)
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return -1
	}
	return n
}

func (m Memory) Kills() int64 {
	events, _ := os.ReadFile(m.Events)
	return field(string(events), "oom_kill")
}

func low(total, free int64) bool {
	// Scale the 8 GiB floor down for machines with less than 32 GiB.
	return free < max(total/10, min(8<<30, total/4))
}

func (m Memory) Low() bool {
	for _, dir := range m.groups {
		limit, current := number(filepath.Join(dir, "memory.max")), number(filepath.Join(dir, "memory.current"))
		if limit <= 0 || current < 0 || !low(limit, limit-current) {
			continue
		}
		// The kernel can keep file pages charged until it needs the space.
		// Count only the file lists reported by this cgroup, once each.
		b, _ := os.ReadFile(filepath.Join(dir, "memory.stat"))
		stat := string(b)
		current -= max(0, field(stat, "inactive_file")) + max(0, field(stat, "active_file"))
		if low(limit, limit-current) {
			return true
		}
	}
	if len(m.groups) > 0 {
		return false
	}
	b, _ := os.ReadFile(m.meminfo)
	info := string(b)
	total, available := field(info, "MemTotal:"), field(info, "MemAvailable:")
	return total > 0 && available >= 0 && low(total<<10, available<<10)
}

func (m Memory) Limit() string { return FormatLimit(m.LimitBytes()) }

// LimitBytes is the smallest memory.max from the worker's cgroup up to the
// root. Zero means no cgroup limit.
func (m Memory) LimitBytes() int64 {
	var limit int64
	for _, dir := range m.groups {
		if n := number(filepath.Join(dir, "memory.max")); n > 0 && (limit == 0 || n < limit) {
			limit = n
		}
	}
	return limit
}

func FormatLimit(limit int64) string {
	if limit <= 0 {
		return "no cgroup memory limit"
	}
	return fmt.Sprintf("memory limit %d MiB", limit>>20)
}
