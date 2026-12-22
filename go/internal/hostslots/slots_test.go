package hostslots

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestHostSlotsBoundConcurrencyAcrossWorkers(t *testing.T) {
	dir := t.TempDir()
	var running, peak atomic.Int32
	var wg sync.WaitGroup
	// Twelve workers share three host slots.
	for range 12 {
		wg.Go(func() {
			var w Worker
			slot, err := w.Acquire(t.Context(), dir, 3, ample)
			if err != nil {
				t.Error(err)
				return
			}
			n := running.Add(1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			time.Sleep(30 * time.Millisecond)
			running.Add(-1)
			slot.Close()
		})
	}
	wg.Wait()
	if peak.Load() > 3 || peak.Load() < 2 {
		t.Fatalf("peak concurrency %d with three host slots", peak.Load())
	}
	// A waiter gives up when its job is cancelled.
	var w Worker
	var held []*Slot
	for range 3 {
		slot, err := w.Acquire(t.Context(), dir, 3, ample)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, slot)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := w.Acquire(ctx, dir, 3, ample); err == nil {
		t.Fatal("acquired a fourth slot")
	}
	for _, slot := range held {
		slot.Close()
	}
	if slot, err := w.Acquire(t.Context(), "", 0, ample); err != nil {
		t.Fatal(err)
	} else {
		slot.Close()
	}
}

func ample() bool { return false }

func TestAdmissionUnderPressure(t *testing.T) {
	dir := t.TempDir()
	var logs bytes.Buffer
	w := Worker{Log: slog.New(slog.NewTextHandler(&logs, nil))}
	var other Worker
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	low := func() bool { return true }
	sibling, err := other.Acquire(ctx, dir, 3, ample)
	if err != nil {
		t.Fatal(err)
	}
	defer sibling.Close()
	first, err := w.Acquire(ctx, dir, 3, low)
	if err != nil {
		t.Fatal("idle worker must make progress on a busy machine", err)
	}
	defer first.Close()
	short, stop := context.WithTimeout(ctx, 80*time.Millisecond)
	defer stop()
	if _, err := w.Acquire(short, dir, 3, low); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected a memory wait until cancellation, got %v", err)
	}
	calls := 0
	second, err := w.Acquire(ctx, dir, 3, func() bool { calls++; return calls < 3 })
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if calls != 3 {
		t.Fatal("did not wait for memory to recover")
	}
	if n := MemoryWaits(dir); n != 2 {
		t.Fatalf("got %d waits, want one per delayed job", n)
	}
	if bytes.Count(logs.Bytes(), []byte("waiting for memory")) != 1 {
		t.Fatalf("expected one rate-limited warning, got %s", logs.String())
	}
	first.Close()
	second.Close()
	next, err := w.Acquire(ctx, dir, 3, low)
	if err != nil {
		t.Fatal("worker did not become idle", err)
	}
	next.Close()
}

func TestConcurrentRetriesDrainAndExcludeNewJobs(t *testing.T) {
	dir := t.TempDir()
	var w Worker
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	acquire := func() *Slot {
		slot, err := w.Acquire(ctx, dir, 4, ample)
		if err != nil {
			t.Fatal(err)
		}
		return slot
	}
	sibling, one, two := acquire(), acquire(), acquire()
	defer sibling.Close()
	ready := make(chan *Slot, 2)
	for _, s := range []*Slot{one, two} {
		go func() {
			if err := s.Alone(ctx); err != nil {
				s.Close()
				t.Error(err)
				return
			}
			ready <- s
		}()
	}
	// Wait until a retry has closed admission. There is still a spare slot.
	for {
		gate, err := lock(filepath.Join(dir, "retry"), unix.LOCK_EX)
		if errors.Is(err, unix.EWOULDBLOCK) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		gate.Close()
		if ctx.Err() != nil {
			t.Fatal("no pending retry")
		}
		time.Sleep(time.Millisecond)
	}
	blocked := func() {
		t.Helper()
		short, stop := context.WithTimeout(ctx, 80*time.Millisecond)
		defer stop()
		if s, err := w.Acquire(short, dir, 4, ample); !errors.Is(err, context.DeadlineExceeded) {
			if s != nil {
				s.Close()
			}
			t.Fatalf("admitted another job: %v", err)
		}
		select {
		case <-ready:
			t.Fatal("retry overlapped another job")
		default:
		}
	}
	blocked()
	sibling.Close()
	for range 2 {
		select {
		case s := <-ready:
			blocked()
			if err := s.RecordRetry(); err != nil {
				t.Fatal(err)
			}
			s.Close()
		case <-ctx.Done():
			t.Fatal("deadlock between retries")
		}
	}
	next, err := w.Acquire(ctx, dir, 4, func() bool { return true })
	if err != nil {
		t.Fatal("retry left worker busy", err)
	}
	next.Close()
	if Retries(dir) != 2 {
		t.Fatal("lost a retry")
	}
}

func TestCancelDrain(t *testing.T) {
	dir := t.TempDir()
	var w Worker
	first, err := w.Acquire(t.Context(), dir, 2, ample)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	victim, err := w.Acquire(t.Context(), dir, 2, ample)
	if err != nil {
		t.Fatal(err)
	}
	defer victim.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	if err := victim.Alone(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	next, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	s, err := w.Acquire(next, dir, 2, ample)
	if err != nil {
		t.Fatal("canceled retry left admission closed", err)
	}
	s.Close()
}
