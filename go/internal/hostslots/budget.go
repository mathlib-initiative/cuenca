package hostslots

// Memory reservations across builds. A job that holds a host slot writes
// its memory estimate into the slot file. The kernel drops the slot lock of
// a worker that dies, and a free slot's contents count for nothing, so a
// reservation lives exactly as long as its slot. Reservations are read and
// written only under the exclusive admission gate.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Budget is the memory that one job asks of its host.
type Budget struct {
	// Estimate is the job's expected peak memory from the head's history.
	// Zero: unknown; the job reserves nothing and runs by slots alone.
	Estimate int64
	// Usable is the memory that the host's jobs may use together. Zero:
	// unknown; no reservation is checked.
	Usable    int64
	unit      string
	unitLimit int64
}

// Budget separates the shared slice from its systemd units. Outside the
// managed hierarchy, keep using the worker's effective limit for all slots.
func (m Memory) Budget(estimate int64) Budget {
	b := Budget{Estimate: max(estimate, 0), Usable: m.UsableBytes()}
	for i, dir := range m.groups {
		if i > 0 && filepath.Base(dir) == "cuenca.slice" && filepath.Dir(m.groups[i-1]) == dir {
			shared := m
			shared.groups = m.groups[i:]
			if limit := shared.LimitBytes(); limit > 0 {
				b.unit = filepath.Base(m.groups[i-1])
				b.unitLimit = b.Usable
				b.Usable = limit
			}
			break
		}
	}
	return b
}

// need is the reservation: at most the usable memory, so a job larger than
// its unit runs alone in that unit instead of waiting forever.
func (b Budget) need() int64 {
	if b.Estimate <= 0 || b.Usable <= 0 {
		return 0
	}
	need := min(b.Estimate, b.Usable)
	if b.unitLimit > 0 {
		return min(need, b.unitLimit)
	}
	return need
}

// UsableBytes is the memory that the worker's jobs may use together: the
// smallest cgroup memory.max over the worker's cgroup and its ancestors, or
// the host's MemTotal without one. Zero: unknown.
func (m Memory) UsableBytes() int64 {
	if limit := m.LimitBytes(); limit > 0 {
		return limit
	}
	if m.meminfo == "" {
		return 0
	}
	b, _ := os.ReadFile(m.meminfo)
	if total := field(string(b), "MemTotal:"); total > 0 {
		return total << 10
	}
	return 0
}

const waiterFile = "memory-waiter"

type memoryWaiter struct{ lock *os.File }

func (w *memoryWaiter) release() {
	if w.lock != nil {
		w.lock.Close()
		w.lock = nil
	}
}

// Only a job waiting for shared memory may hold the host waiter lock.
// A full unit must leave unrelated units free to use the slice.
func (w *memoryWaiter) check(s *Slot, b Budget) error {
	if w.lock == nil {
		f, err := lock(filepath.Join(s.dir, waiterFile), unix.LOCK_EX)
		if err != nil {
			return err
		}
		w.lock = f
	}
	host, unit, err := reservations(s.dir, s.slots, b)
	if err != nil {
		return err
	}
	need := b.need()
	// Draining other units cannot help a job that exceeds its own budget.
	if unit.limit < host.limit && unit.blocks(need) {
		w.release()
		return unix.EWOULDBLOCK
	}
	if host.blocks(need) {
		// Even a job without an estimate needs a slot once the host drains.
		return unix.EWOULDBLOCK
	}
	w.release()
	return nil
}

type usage struct {
	held            int
	reserved, limit int64
}

func (u usage) blocks(need int64) bool {
	return u.limit > 0 && u.held > 0 && (need >= u.limit || u.reserved >= u.limit || need > u.limit-u.reserved)
}

// reservations counts the held slots and sums their estimates.
func reservations(dir string, slots int, b Budget) (host, unit usage, err error) {
	host.limit, unit.limit = b.Usable, b.unitLimit
	for i := range slots {
		path := filepath.Join(dir, fmt.Sprintf("slot-%d", i))
		f, err := lock(path, unix.LOCK_EX)
		if err == nil {
			f.Close()
			continue
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return host, unit, err
		}
		host.held++
		data, err := os.ReadFile(path)
		if err != nil {
			return host, unit, err
		}
		// Slots record the estimate, shared limit and optional systemd unit.
		fields := strings.Fields(string(data))
		var estimate int64
		if len(fields) > 0 {
			if need, err := strconv.ParseInt(fields[0], 10, 64); err == nil && need > 0 {
				estimate = need
				host.reserved += estimate
			}
		}
		if len(fields) == 3 && fields[2] == b.unit {
			unit.held++
			unit.reserved += estimate
		}
		if len(fields) >= 2 {
			if n, err := strconv.ParseInt(fields[1], 10, 64); err == nil && n > 0 {
				host.limit = min(host.limit, n)
			}
		}
	}
	return host, unit, nil
}

func (s *Slot) reserve(b Budget) error {
	f := s.held[0]
	if err := f.Truncate(0); err != nil {
		return err
	}
	_, err := fmt.Fprintf(f, "%d %d %s", b.need(), b.Usable, b.unit)
	return err
}
