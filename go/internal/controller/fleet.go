package controller

import (
	"fmt"
	"slices"
	"sort"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
)

// AddMachines admits an entire batch of new machines. Existing attempts retain
// their worker sets. New machines participate after a successful status poll;
// the normal environment and capacity checks still apply.
// The caller must persist membership before calling this method.
func (c *Controller) AddMachines(machines []Machine) error {
	c.fleetMu.Lock()
	defer c.fleetMu.Unlock()
	names := map[string]bool{}
	for _, m := range machines {
		if m == nil || !attempt.ValidName(m.Name()) {
			return fmt.Errorf("machine needs a valid name")
		}
		if names[m.Name()] || c.machines[m.Name()] != nil {
			return fmt.Errorf("machine %q already exists", m.Name())
		}
		names[m.Name()] = true
	}
	for _, m := range machines {
		c.machines[m.Name()] = m
		c.names = append(c.names, m.Name())
	}
	sort.Strings(c.names)
	c.signal()
	return nil
}

func (c *Controller) machine(name string) Machine {
	c.fleetMu.RLock()
	defer c.fleetMu.RUnlock()
	return c.machines[name]
}

func (c *Controller) machineNames() []string {
	c.fleetMu.RLock()
	defer c.fleetMu.RUnlock()
	return append([]string(nil), c.names...)
}

func (c *Controller) isDraining(name string) bool {
	c.fleetMu.RLock()
	defer c.fleetMu.RUnlock()
	return c.draining[name]
}

// SetDrain marks the configured machines that drain, and clears the mark of
// every other one. A draining machine takes no new preparation, attempt or
// worker; the sources of waiting requests that it holds are prepared again
// elsewhere. Its running attempts, their finalization and its releases
// continue.
func (c *Controller) SetDrain(names []string) error {
	c.fleetMu.Lock()
	defer c.fleetMu.Unlock()
	next := map[string]bool{}
	for _, name := range names {
		if c.machines[name] == nil {
			return fmt.Errorf("machine %q is not configured", name)
		}
		next[name] = true
	}
	c.draining = next
	c.signal()
	return nil
}

// MachineWork is what the controller still has on one machine. A machine is
// empty, and can leave the fleet, when every count is zero.
type MachineWork struct {
	// HeadAttempts and WorkerAttempts are the current attempts that run on
	// the machine as their head or that have a worker host there.
	HeadAttempts   int `json:"head_attempts"`
	WorkerAttempts int `json:"worker_attempts"`
	// Preparations are the current source preparations there; HeldSources
	// the prepared sources of waiting requests.
	Preparations int `json:"preparations"`
	HeldSources  int `json:"held_sources"`
	// PendingReleases are attempts, preparations and abandoned outboxes that
	// the machine has not released yet.
	PendingReleases int `json:"pending_releases"`
	// Unpublished are requests with cache work whose head is the machine.
	Unpublished int `json:"unpublished"`
}

// Empty reports whether the machine has no work of the controller.
func (w MachineWork) Empty() bool { return w == MachineWork{} }

// fleetWork counts the controller's work on every machine that has some.
func (c *Controller) fleetWork() (map[string]*MachineWork, error) {
	work := map[string]*MachineWork{}
	of := func(name string) *MachineWork {
		if work[name] == nil {
			work[name] = &MachineWork{}
		}
		return work[name]
	}
	active, damaged, err := c.store.Active()
	if err != nil {
		return nil, err
	}
	pending, damagedCache, err := c.store.PendingCaches()
	if err != nil {
		return nil, err
	}
	if len(damaged)+len(damagedCache) != 0 {
		return nil, fmt.Errorf("%d request records cannot be read; the work on the machines is unknown", len(damaged)+len(damagedCache))
	}
	for i := range active {
		r := &active[i]
		if a := r.Current(); a != nil {
			of(a.Machine).HeadAttempts++
			for _, w := range a.Workers {
				of(w).WorkerAttempts++
			}
		} else if r.Source != nil {
			of(r.Source.Machine).HeldSources++
		}
		if p := r.CurrentPreparation(); p != nil {
			of(p.Machine).Preparations++
		}
	}
	for i := range pending {
		r := &pending[i]
		if a := cacheAttempt(r); a != nil && a.CachePreparationPending {
			of(a.Machine).Unpublished++
		} else if r.Cache != nil && r.Cache.Machine != "" && cacheNeedsFollow(*r) {
			of(r.Cache.Machine).Unpublished++
		}
	}
	releases, err := c.store.PendingReleases()
	if err != nil {
		return nil, err
	}
	preparations, err := c.store.PendingPreparationReleases()
	if err != nil {
		return nil, err
	}
	for _, r := range append(releases, preparations...) {
		of(r.Machine).PendingReleases++
	}
	outboxes, err := c.store.PendingOutboxReleases()
	if err != nil {
		return nil, err
	}
	for _, o := range outboxes {
		of(o.Machine).PendingReleases++
	}
	return work, nil
}

// removable checks that every machine is configured, draining and empty
// (MachineWork). The caller holds the step lock.
func (c *Controller) removable(names []string) error {
	if len(names) == 0 {
		return nil
	}
	work, err := c.fleetWork()
	if err != nil {
		return err
	}
	for _, name := range names {
		if c.machine(name) == nil {
			return fmt.Errorf("machine %q is not configured", name)
		}
		if !c.isDraining(name) {
			return fmt.Errorf("machine %q is not draining; drain it before its removal", name)
		}
		if w := work[name]; w != nil && !w.Empty() {
			return fmt.Errorf("machine %q still has work: %+v", name, *w)
		}
	}
	return nil
}

// retireLocked clears what the controller still expects from checked
// machines (RetireMachine) while they are still in the fleet, so that a
// failure leaves the fleet as it was. The caller holds the step lock.
func (c *Controller) retireLocked(names []string) error {
	configured := slices.DeleteFunc(c.machineNames(), func(n string) bool { return slices.Contains(names, n) })
	for _, name := range names {
		if _, err := RetireMachine(c.store, configured, name, c.Now()); err != nil {
			return fmt.Errorf("retire machine %s: %w", name, err)
		}
	}
	return nil
}

// dropLocked takes retired machines out of the fleet. The caller holds the step lock.
func (c *Controller) dropLocked(names []string) {
	c.fleetMu.Lock()
	for _, name := range names {
		delete(c.machines, name)
		delete(c.draining, name)
		c.names = slices.DeleteFunc(c.names, func(n string) bool { return n == name })
	}
	c.fleetMu.Unlock()
	for _, name := range names {
		delete(c.unreachableSince, name)
	}
	c.signal()
}

// RemoveMachines takes drained, empty machines out of the fleet while the
// controller runs. It holds the step lock, so no placement uses a machine
// that it removes, and refuses the whole batch when one machine is not
// configured, not draining, or not empty.
func (c *Controller) RemoveMachines(names []string) error {
	c.stepping.Lock()
	defer c.stepping.Unlock()
	if err := c.removable(names); err != nil {
		return err
	}
	if err := c.retireLocked(names); err != nil {
		return err
	}
	c.dropLocked(names)
	return nil
}

// ApplyFleet applies a configuration reload (File.Reload) as one change: it
// checks and retires the removals first and changes nothing in the fleet
// when that fails. It then adds the new machines, sets the drain marks, and
// drops the machines that left the configuration.
func (c *Controller) ApplyFleet(change FleetChange) error {
	c.stepping.Lock()
	defer c.stepping.Unlock()
	if err := c.removable(change.Removed); err != nil {
		return err
	}
	for _, m := range change.Added {
		if m == nil || c.machine(m.Name()) != nil {
			return fmt.Errorf("machine %q already exists", m.Name())
		}
	}
	if err := c.retireLocked(change.Removed); err != nil {
		return err
	}
	if err := c.AddMachines(change.Added); err != nil {
		return err
	}
	if err := c.SetDrain(append(append([]string(nil), change.Draining...), change.Removed...)); err != nil {
		return err
	}
	// Replace clients under the fleet lock. An in-flight status call can
	// finish on its old client without racing a change to the desired view.
	c.fleetMu.Lock()
	for _, m := range change.refreshed {
		c.machines[m.Name()] = m
	}
	c.fleetMu.Unlock()
	c.dropLocked(change.Removed)
	return nil
}
