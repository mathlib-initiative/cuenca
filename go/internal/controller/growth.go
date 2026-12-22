package controller

import (
	"context"
	"slices"
	"sort"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
)

// defaultLateWorkerSlots bounds the slots of one late worker when the project
// sets no WorkerSlots. A late worker's slots must have a finite bound before
// the attempt starts, because the head sizes Lake's job pool and the
// critical-path budget from the ceiling once. It is the slot count of one
// 32-vCPU worker host. A host still gets at most its own MaxSlots.
const defaultLateWorkerSlots = 32

// lateWorkerSlots is the most slots one late worker of the project takes.
func (p Project) lateWorkerSlots() int {
	if p.WorkerSlots > 0 {
		return p.WorkerSlots
	}
	return defaultLateWorkerSlots
}

// lateCeiling sets the attempt's frozen ceilings for workers that join after
// its start: the project's worker hosts (MaxRemoteWorkers) that the placement
// did not find, each with at most the project's slots per worker.
func lateCeiling(a *Attempt, project Project, wish int) {
	if wish <= len(a.Workers) {
		return
	}
	a.MaxLateWorkers = wish - len(a.Workers)
	a.MaxLateSlots = a.MaxLateWorkers * project.lateWorkerSlots()
}

// initialWorkers returns the worker hosts and slots of the attempt's start,
// in the form that the placement gave them (AttemptSpec). Late workers are the
// last LateWorkers entries of Workers.
func initialWorkers(a Attempt) (workers []string, slots int, byHost map[string]int) {
	workers = a.Workers[:len(a.Workers)-a.LateWorkers]
	if a.LateWorkers == 0 {
		return workers, a.WorkerSlots, a.WorkerSlotsByHost
	}
	if a.WorkerSlots != 0 {
		return workers, a.WorkerSlots, nil
	}
	// The placement used a map only when the slots differed.
	for _, w := range workers {
		if slots == 0 {
			slots = a.WorkerSlotsByHost[w]
		} else if a.WorkerSlotsByHost[w] != slots {
			byHost = map[string]int{}
			for _, w := range workers {
				byHost[w] = a.WorkerSlotsByHost[w]
			}
			return workers, 0, byHost
		}
	}
	return workers, slots, nil
}

// lateAdmissions lists the attempt's late workers in their admission order.
func lateAdmissions(a Attempt) []attempt.Admission {
	var list []attempt.Admission
	for _, w := range a.Workers[len(a.Workers)-a.LateWorkers:] {
		list = append(list, attempt.Admission{Name: w, Slots: a.WorkerSlotsByHost[w]})
	}
	return list
}

// admitter is a machine that takes late workers for the attempts that it runs
// as the head.
type admitter interface {
	Admit(ctx context.Context, attempt string, workers []attempt.Admission) error
}

// Admit sends the whole list of the attempt's late workers to its head.
func (m *HostMachine) Admit(ctx context.Context, name string, workers []attempt.Admission) error {
	return m.client.AdmitAttempt(ctx, name, workers)
}

// grow gives a running attempt the worker hosts that its placement did not
// find, up to its frozen ceilings, as they become free. It reserves a host in
// the record before the head hears of it: from then on the host counts in
// Workers, so its slots stay held, and every cleanup of the attempt covers
// it. The head then gets the whole list until it accepts it. An error leaves
// the reservation: the head may have accepted the list. A reservation ends
// with its attempt; a host that the build never prepared holds nothing.
func (c *Controller) grow(ctx context.Context, name string, statuses map[string]*MachineStatus, free map[string]*capacity) error {
	defer c.lock(name)()
	record, err := c.store.Load(name)
	if err != nil || record.Terminal() || record.State != StateRunning || record.CancelRequested {
		return err
	}
	a := record.Current()
	if a == nil || a.MaxLateWorkers == 0 || !a.Confirmed || !a.Overdue.IsZero() || !a.Seen.IsZero() || !a.Ended.IsZero() {
		return nil
	}
	head, ok := c.machine(a.Machine).(admitter)
	if !ok || statuses[a.Machine] == nil {
		return nil
	}
	project := c.config.Projects[record.Request.Project]
	used := 0
	for _, w := range lateAdmissions(*a) {
		used += w.Slots
	}
	var candidates []string
	for _, m := range c.machineNames() {
		s := statuses[m]
		if m == a.Machine || slices.Contains(a.Workers, m) || s == nil || s.Unfit != "" || !s.supports(record.Toolchain, c.config.Toolchains[record.Toolchain]) ||
			s.SourceFormat != project.SourceFormat || s.MaxWorkers < 1 || s.MaxSlots < 1 || s.FreeBytes < s.MinFreeBytes || free[m] == nil ||
			s.CuencaRevision != statuses[a.Machine].CuencaRevision || !statuses[a.Machine].Roster.Connected(s.Roster) {
			continue
		}
		candidates = append(candidates, m)
	}
	// The largest free capacity first.
	sort.SliceStable(candidates, func(i, j int) bool { return free[candidates[i]].slots > free[candidates[j]].slots })
	reserved := false
	for _, m := range candidates {
		if a.LateWorkers >= a.MaxLateWorkers || used >= a.MaxLateSlots {
			break
		}
		slots := min(project.lateWorkerSlots(), statuses[m].MaxSlots, a.MaxLateSlots-used)
		if free[m].workers < 1 || free[m].slots < slots {
			continue
		}
		if a.WorkerSlotsByHost == nil {
			a.WorkerSlotsByHost = map[string]int{}
			for _, w := range a.Workers {
				a.WorkerSlotsByHost[w] = a.WorkerSlots
			}
			a.WorkerSlots = 0
		}
		a.Workers = append(a.Workers, m)
		a.WorkerSlotsByHost[m] = slots
		a.LateWorkers++
		used += slots
		free[m].take(slots)
		reserved = true
	}
	if reserved {
		if err := c.store.Save(record); err != nil {
			return err
		}
	}
	if a.LateAdmitted >= a.LateWorkers {
		return nil
	}
	limit, stop := context.WithTimeout(ctx, callLimit)
	defer stop()
	if err := head.Admit(limit, a.Name, lateAdmissions(*a)); err != nil {
		c.log.Warn("admit late workers", "attempt", a.Name, "machine", a.Machine, "error", err)
		return nil
	}
	a.LateAdmitted = a.LateWorkers
	c.log.Info("late workers admitted", "attempt", a.Name, "workers", a.LateWorkers, "slots", used)
	return c.store.Save(record)
}
