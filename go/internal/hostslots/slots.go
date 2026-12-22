// Package hostslots bounds concurrent compiler jobs across all workers
// on one machine. The kernel releases a worker's locks if it dies.
package hostslots

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// Worker tracks ordinary jobs for one attempt. The retry gate serializes
// admissions across workers, but a job can finish at any time.
type Worker struct {
	Log     *slog.Logger
	running atomic.Int64
	lastLog atomic.Int64
}

type Slot struct {
	worker *Worker
	dir    string
	slots  int
	held   []*os.File
}

func (s *Slot) Close() {
	for _, f := range s.held {
		f.Close()
	}
	s.held = nil
	if s.worker != nil {
		s.worker.running.Add(-1)
		s.worker = nil
	}
}

func lock(path string, mode int) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(f.Fd()), mode|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func wait(ctx context.Context, try func() error) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := try(); !errors.Is(err, unix.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(20+rand.IntN(30)) * time.Millisecond):
		}
	}
}

// take locks one free slot, or every slot in order. Never wait while
// holding a partial set: several OOM victims can queue at once.
func (s *Slot) take(all bool) error {
	start := 0
	if !all {
		start = rand.IntN(s.slots)
	}
	for i := range s.slots {
		path := filepath.Join(s.dir, fmt.Sprintf("slot-%d", (start+i)%s.slots))
		f, err := lock(path, unix.LOCK_EX)
		if !all && errors.Is(err, unix.EWOULDBLOCK) {
			continue
		}
		if err != nil {
			s.Close()
			return err
		}
		s.held = append(s.held, f)
		if !all {
			return nil
		}
	}
	if all {
		return nil
	}
	return unix.EWOULDBLOCK
}

// Acquire lets an idle worker use any free host slot even under pressure.
// A busy worker waits for memory to recover or its own jobs to finish.
func (w *Worker) Acquire(ctx context.Context, dir string, slots int, low func() bool) (*Slot, error) {
	return w.AcquireBudget(ctx, dir, slots, low, Budget{})
}

// AcquireBudget is Acquire that also reserves the job's memory estimate
// among the jobs of every build that share dir (budget.go).
func (w *Worker) AcquireBudget(ctx context.Context, dir string, slots int, low func() bool, b Budget) (*Slot, error) {
	s := &Slot{dir: dir, slots: slots}
	if dir == "" || slots <= 0 {
		return s, nil
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	// waiter is held while this job waits for memory; later jobs leave it
	// a slot and its memory.
	var waiter memoryWaiter
	defer waiter.release()
	counted := false
	delay := func(n int64) {
		if !counted {
			// The exclusive gate protects the host counter. A failed
			// statistics write must not prevent the job from running.
			_ = increment(dir, "memory-waits")
			counted = true
		}
		last, now := w.lastLog.Load(), time.Now().Unix()
		if w.Log != nil && now-last >= 30 && w.lastLog.CompareAndSwap(last, now) {
			w.Log.Warn("waiting for memory before admitting compiler job", "running_jobs", n)
		}
	}
	err := wait(ctx, func() error {
		gate, err := lock(filepath.Join(dir, "retry"), unix.LOCK_EX)
		if err != nil {
			return err
		}
		defer gate.Close()
		if n := w.running.Load(); n > 0 && low() {
			// Pressure may be private to this unit. Let other builds proceed.
			waiter.release()
			delay(n)
			return unix.EWOULDBLOCK
		}
		if b.Usable > 0 {
			if err := waiter.check(s, b); err != nil {
				if errors.Is(err, unix.EWOULDBLOCK) {
					delay(w.running.Load())
				}
				return err
			}
		}
		if err := s.take(false); err != nil {
			return err
		}
		if err := s.reserve(b); err != nil {
			s.Close()
			return err
		}
		w.running.Add(1)
		s.worker = w
		return nil
	})
	return s, err
}

// Alone closes admission before giving up our ordinary slot. Each pending
// retry holds a shared gate lock until it finishes, so new jobs cannot
// slip in while siblings drain or between two exclusive retries.
func (s *Slot) Alone(ctx context.Context) error {
	var gate *os.File
	err := wait(ctx, func() error {
		var err error
		gate, err = lock(filepath.Join(s.dir, "retry"), unix.LOCK_SH)
		return err
	})
	if err != nil {
		return err
	}
	s.Close()
	if err := wait(ctx, func() error { return s.take(true) }); err != nil {
		gate.Close()
		return err
	}
	s.held = append(s.held, gate)
	return nil
}

// Retries is the cumulative count of exclusive reruns on this machine.
func Retries(dir string) uint64 {
	return count(dir, "oom-retries")
}

// MemoryWaits counts jobs delayed by memory pressure, once per admission.
func MemoryWaits(dir string) uint64 {
	return count(dir, "memory-waits")
}

func count(dir, name string) uint64 {
	if dir == "" {
		return 0
	}
	b, _ := os.ReadFile(filepath.Join(dir, name))
	n, _ := strconv.ParseUint(string(b), 10, 64)
	return n
}

// Only the job that holds every slot updates the count.
func (s *Slot) RecordRetry() error {
	return increment(s.dir, "oom-retries")
}

func increment(dir, name string) error {
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path+".tmp", []byte(strconv.FormatUint(count(dir, name)+1, 10)), 0600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}
