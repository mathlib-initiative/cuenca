package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"sort"
	"time"
)

// Abandoned cache outboxes. The cache service releases the outboxes of the
// attempts that it publishes. An attempt that will never publish is the
// controller's decision: it writes one durable mark per machine of the
// attempt where it decides that, and releaseOutboxes delivers the decision
// through the host's control route, which runs the host's guarded outbox
// cleanup. A mark outlives its request, holds no compiler slot, and freezes
// the machine's installation identity and the cleanup binding.

// outboxLimit bounds one host cleanup call, as the cache service's does.
const outboxLimit = 40 * time.Second

// outboxMachine is a machine whose host can release an attempt's outbox.
type outboxMachine interface {
	// ReleaseOutbox runs one bounded cleanup step. It reports whether the
	// outbox of the attempt is gone; os.ErrNotExist when the host has no
	// outbox or does not know the binding's installation.
	ReleaseOutbox(ctx context.Context, attempt string, release OutboxRelease) (bool, error)
	// InstanceID is the machine's installation identity; empty when the
	// deployment gives none.
	InstanceID() string
}

// instanceOf is a machine's installation identity, also for a machine that a
// reload added; empty for an unknown machine or one without an identity.
func (c *Controller) instanceOf(machine string) string {
	if m, ok := c.machine(machine).(outboxMachine); ok {
		return m.InstanceID()
	}
	return ""
}

// outboxBinding is the fixed statement of an attempt that cannot publish.
func outboxBinding(record Record, a Attempt) (authority, ack string) {
	statement, _ := json.Marshal(map[string]any{"request": record.Request.RequestID, "attempt": a.Name, "head": a.Machine,
		"workers": append([]string{}, a.Workers...), "cache_key": a.CacheKey})
	sum := sha256.Sum256(statement)
	abandoned, _ := json.Marshal(map[string]string{"abandoned": a.Name})
	sum2 := sha256.Sum256(abandoned)
	return hex.EncodeToString(sum[:]), hex.EncodeToString(sum2[:])
}

// queueOutboxRelease marks the outboxes of an attempt that the controller
// decided will not publish, including an attempt that never publishes
// (Attempt.Publish). It writes nothing for an attempt without the native
// cache, which has no outboxes, or for one that can still publish, waits for
// cache preparation or holds its head for recovery.
func (c *Controller) queueOutboxRelease(record Record, a Attempt) error {
	if !a.NativeCache || a.CachePreparationPending || a.HeadRecoveryRequired ||
		(record.Cache != nil && record.Cache.Attempt == a.Name && record.Cache.State != "refused") {
		return nil
	}
	authority, ack := outboxBinding(record, a)
	for _, machine := range append([]string{a.Machine}, a.Workers...) {
		instance := c.instanceOf(machine)
		if instance == "" {
			continue
		}
		if err := c.store.AddPendingOutboxRelease(OutboxRelease{CacheKey: a.CacheKey, Attempt: a.Name, Machine: machine, InstanceID: instance,
			AuthoritySHA256: authority, AckSHA256: ack}); err != nil {
			return err
		}
	}
	return nil
}

// releaseOutboxes makes at most one host cleanup call per step, starting
// after the mark served last, so that every mark gets its turn. A host
// cleans its outbox while it runs other builds (cacheoutbox.LockFile).
func (c *Controller) releaseOutboxes(ctx context.Context, statuses map[string]*MachineStatus) error {
	marks, err := c.store.PendingOutboxReleases()
	if err != nil || len(marks) == 0 {
		return err
	}
	attempts, err := c.store.PendingReleases()
	if err != nil {
		return err
	}
	// held names the attempts with a pending release on any machine.
	held := map[string]bool{}
	for _, p := range attempts {
		held[p.Attempt] = true
	}
	key := func(o OutboxRelease) string { return o.Attempt + "@" + o.Machine }
	sort.Slice(marks, func(i, j int) bool { return key(marks[i]) < key(marks[j]) })
	first := sort.Search(len(marks), func(i int) bool { return key(marks[i]) > c.outboxCursor })
	for turn := range len(marks) {
		o := marks[(first+turn)%len(marks)]
		// A replaced or retired installation settles the mark: its outbox
		// is not the one the decision was about.
		if instance := c.instanceOf(o.Machine); instance != o.InstanceID {
			if err := c.store.RemovePendingOutboxRelease(o); err != nil {
				return err
			}
			continue
		}
		status := statuses[o.Machine]
		// The releases of the attempt on all its machines go first. The
		// head's release waits for the end of the build, and after it no
		// process of the attempt starts a worker that writes a receipt.
		if held[o.Attempt] || status == nil {
			continue
		}
		machine, ok := c.machine(o.Machine).(outboxMachine)
		if !ok {
			continue
		}
		c.outboxCursor = key(o)
		limit, stop := context.WithTimeout(ctx, outboxLimit)
		done, err := machine.ReleaseOutbox(limit, o.Attempt, o)
		stop()
		switch {
		case errors.Is(err, os.ErrNotExist) || err == nil && done:
			return c.store.RemovePendingOutboxRelease(o)
		case err != nil:
			c.log.Warn("release an abandoned outbox", "attempt", o.Attempt, "machine", o.Machine, "error", err)
		}
		return nil
	}
	return nil
}
