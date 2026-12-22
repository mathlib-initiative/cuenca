package hostslots

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const gib = int64(1) << 30

func TestBudgetReservesAcrossWorkers(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// Two workers (two builds) share the host: 10 GiB, four slots.
	var one, two Worker
	first, err := one.AcquireBudget(ctx, dir, 4, ample, Budget{Estimate: 6 * gib, Usable: 10 * gib})
	if err != nil {
		t.Fatal(err)
	}
	short, stop := context.WithTimeout(ctx, 80*time.Millisecond)
	defer stop()
	if s, err := two.AcquireBudget(short, dir, 4, ample, Budget{Estimate: 6 * gib, Usable: 10 * gib}); !errors.Is(err, context.DeadlineExceeded) {
		if s != nil {
			s.Close()
		}
		t.Fatalf("admitted beyond the host's memory: %v", err)
	}
	if MemoryWaits(dir) != 1 {
		t.Fatal("memory wait not counted")
	}
	// A job that fits, and an unknown job, run beside it.
	fits, err := two.AcquireBudget(ctx, dir, 4, ample, Budget{Estimate: 3 * gib, Usable: 10 * gib})
	if err != nil {
		t.Fatal(err)
	}
	unknown, err := two.AcquireBudget(ctx, dir, 4, ample, Budget{Usable: 10 * gib})
	if err != nil {
		t.Fatal(err)
	}
	if host, _, err := reservations(dir, 4, Budget{}); err != nil || host.held != 3 || host.reserved != 9*gib {
		t.Fatalf("held %d reserved %d: %v", host.held, host.reserved, err)
	}
	// Release returns the reservation: a free slot's contents count for nothing.
	first.Close()
	fits.Close()
	unknown.Close()
	if host, _, _ := reservations(dir, 4, Budget{}); host.held != 0 || host.reserved != 0 {
		t.Fatalf("released slots still reserve: %d %d", host.held, host.reserved)
	}
	next, err := two.AcquireBudget(ctx, dir, 4, ample, Budget{Estimate: 6 * gib, Usable: 10 * gib})
	if err != nil {
		t.Fatal(err)
	}
	next.Close()
}

func TestOversizedJobRunsAlone(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var w Worker
	huge, err := w.AcquireBudget(ctx, dir, 3, ample, Budget{Estimate: 64 * gib, Usable: 8 * gib})
	if err != nil {
		t.Fatal("a job larger than the host must run alone", err)
	}
	var waiter memoryWaiter
	if err := waiter.check(huge, Budget{Usable: 32 * gib}); !errors.Is(err, unix.EWOULDBLOCK) {
		t.Fatalf("unmeasured job bypassed reservation: %v", err)
	}
	if waiter.lock == nil {
		t.Fatal("unmeasured job did not claim the next slot")
	}
	defer waiter.release()
	huge.Close()
	for range 2 {
		var later memoryWaiter
		if err := later.check(huge, Budget{Estimate: 8 * gib, Usable: 8 * gib}); !errors.Is(err, unix.EWOULDBLOCK) {
			t.Fatalf("whole-host job passed unmeasured waiter: %v", err)
		}
	}
	if err := waiter.check(huge, Budget{Usable: 8 * gib}); err != nil {
		t.Fatal(err)
	}
	var other Worker
	small, err := other.AcquireBudget(ctx, dir, 3, ample, Budget{Usable: 8 * gib})
	if err != nil {
		t.Fatal(err)
	}
	admitted := make(chan *Slot, 1)
	go func() {
		s, err := w.AcquireBudget(ctx, dir, 3, ample, Budget{Estimate: 64 * gib, Usable: 8 * gib})
		if err != nil {
			t.Error(err)
		}
		admitted <- s
	}()
	time.Sleep(150 * time.Millisecond)
	select {
	case <-admitted:
		t.Fatal("oversized job ran beside a reservation")
	default:
	}
	// The waiting job holds the waiter file: a later job that would fit
	// beside the small one waits behind it.
	short, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stop()
	if s, err := other.AcquireBudget(short, dir, 3, ample, Budget{Usable: 32 * gib}); !errors.Is(err, context.DeadlineExceeded) {
		if s != nil {
			s.Close()
		}
		t.Fatalf("a later job overtook the waiting one: %v", err)
	}
	small.Close()
	select {
	case s := <-admitted:
		if s == nil {
			t.Fatal("no slot")
		}
		s.Close()
	case <-ctx.Done():
		t.Fatal("oversized job never ran")
	}
	// The waiter file is free again.
	if f, err := lock(filepath.Join(dir, waiterFile), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	} else {
		f.Close()
	}
}

func TestDeadHolderReservesNothing(t *testing.T) {
	dir := t.TempDir()
	// A stale estimate in a slot that no process holds.
	if err := os.WriteFile(filepath.Join(dir, "slot-0"), []byte("1099511627776"), 0600); err != nil {
		t.Fatal(err)
	}
	var w Worker
	s, err := w.AcquireBudget(t.Context(), dir, 1, ample, Budget{Estimate: gib, Usable: 2 * gib})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if host, _, _ := reservations(dir, 1, Budget{}); host.reserved != gib {
		t.Fatalf("reserved %d, want the new holder's estimate", host.reserved)
	}
}

func TestUsableBytes(t *testing.T) {
	dir := t.TempDir()
	meminfo := filepath.Join(dir, "meminfo")
	if err := os.WriteFile(meminfo, []byte("MemTotal:       16384 kB\nMemAvailable:    8192 kB\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if n := (Memory{meminfo: meminfo}).UsableBytes(); n != 16384<<10 {
		t.Fatalf("host memory %d", n)
	}
	group := filepath.Join(dir, "group")
	if err := os.Mkdir(group, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(group, "memory.max"), []byte("4096\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if n := (Memory{meminfo: meminfo, groups: []string{group}}).UsableBytes(); n != 4096 {
		t.Fatalf("cgroup memory %d", n)
	}
	if n := (Memory{}).UsableBytes(); n != 0 {
		t.Fatalf("unknown memory %d", n)
	}
}

func TestIndependentBuildsShareSlice(t *testing.T) {
	root := t.TempDir()
	slice := filepath.Join(root, "cuenca.slice")
	build := func(name string) Memory {
		dir := filepath.Join(slice, name)
		if err := os.MkdirAll(filepath.Join(dir, SupervisorLeaf), 0700); err != nil {
			t.Fatal(err)
		}
		put(t, slice, "memory.max", "100")
		put(t, dir, "memory.max", "60")
		return memoryAt(root, "cuenca.slice/"+name+"/"+SupervisorLeaf)
	}
	a, b := build("a.service"), build("b.service")
	if a.UsableBytes() != 60 {
		t.Fatal("worker must advertise its unit limit")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	dir := t.TempDir()
	for _, m := range []Memory{a, b} {
		var w Worker
		slot, err := w.AcquireBudget(ctx, dir, 4, ample, m.Budget(35))
		if err != nil {
			t.Fatal(err)
		}
		defer slot.Close()
	}
	if got := a.Budget(120).need(); got != 60 {
		t.Fatalf("oversized reservation = %d, want 60", got)
	}
	var waiter memoryWaiter
	sibling := &Slot{dir: dir, slots: 4}
	// 26 exceeds only A's limit, 50 exceeds both A and the slice.
	for _, estimate := range []int64{26, 50} {
		if err := waiter.check(sibling, a.Budget(estimate)); !errors.Is(err, unix.EWOULDBLOCK) {
			t.Fatalf("unit A did not wait for %d: %v", estimate, err)
		}
		if waiter.lock != nil {
			waiter.release()
			t.Fatalf("unit A claimed the host waiter for %d", estimate)
		}
	}
	var other Worker
	slot, err := other.AcquireBudget(ctx, dir, 4, ample, b.Budget(10))
	if err != nil {
		t.Fatal("unit A blocked unit B", err)
	}
	slot.Close()
}

func TestPrivatePressureReleasesHostWaiter(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	dir := t.TempDir()
	var a, b Worker
	budget := Budget{Estimate: 5 * gib, Usable: 10 * gib}
	acquire := func(w *Worker) *Slot {
		t.Helper()
		slot, err := w.AcquireBudget(ctx, dir, 3, ample, budget)
		if err != nil {
			t.Fatal(err)
		}
		return slot
	}
	first := acquire(&a)
	defer first.Close()
	second := acquire(&b)
	// A first waits for shared memory. On retry only A is under pressure.
	pressure := make(chan struct{})
	checks := 0
	low := func() bool {
		checks++
		if checks == 2 {
			close(pressure)
		}
		return checks > 1
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		slot, err := a.AcquireBudget(ctx, dir, 3, low, budget)
		if err == nil {
			slot.Close()
			t.Error("admitted A under pressure")
		}
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-pressure:
		second.Close()
	case <-ctx.Done():
		second.Close()
		t.Fatal("A never retried")
	}
	acquire(&b).Close()
}
