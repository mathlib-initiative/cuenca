package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
)

func cacheNeedsFollow(record Record) bool {
	if len(record.Attempts) == 0 {
		return false
	}
	a := record.Attempts[len(record.Attempts)-1]
	if a.CachePreparationPending || a.HeadRecoveryRequired {
		return true
	}
	if record.Cache == nil {
		return false
	}
	return record.Cache.State == "pending" || !a.CacheReleaseQueued && (!record.Terminal() || !a.CachePublicationDeferredAt.IsZero())
}

// cacheAttempt also resolves a terminal compiler result whose evidence is retained.
// It never turns that attempt back into an executable request.
func cacheAttempt(record *Record) *Attempt {
	if a := record.Current(); a != nil {
		return a
	}
	if record.Terminal() && len(record.Attempts) > 0 {
		a := &record.Attempts[len(record.Attempts)-1]
		if a.CachePreparationPending {
			return a
		}
	}
	return nil
}

func cacheCompilerOutcome(result buildrun.Result) bool {
	return result.BuildExitCode != nil && (result.State == StateSucceeded && *result.BuildExitCode == 0 ||
		result.State == StateFailed && result.Failure == buildrun.FailureBuild && *result.BuildExitCode != 0)
}

func (c *Controller) beginCachePreparation(record *Record, result buildrun.Result) error {
	a := cacheAttempt(record)
	if a == nil || !a.Publish || !result.HeadRetained || !cacheCompilerOutcome(result) {
		return nil
	}
	a.CachePreparationPending = true
	if !record.Terminal() {
		record.State = StateFinalizing
	}
	if err := c.publicationDeadline(record); err != nil {
		return err
	}
	return c.store.Save(*record)
}

// A preparation failure can release scheduling capacity only after the original
// cleanup contract is satisfied. Its files and source remain retained for repair.
func (c *Controller) deferPreparation(ctx context.Context, record *Record, machine Machine) error {
	a := record.Current()
	if a == nil || !a.CachePreparationPending || c.Now().Before(a.CachePublicationDeadline) {
		return nil
	}
	raw, result, ok := c.heldResult(record)
	if !ok {
		return fmt.Errorf("cache preparation lost its original compiler result")
	}
	if !result.Cleanup {
		if err := c.reconcileNativeCleanup(ctx, record, machine, raw, result); err != nil {
			return c.cachePreparationError(record, "cache preparation waits for confirmed cleanup: "+err.Error())
		}
	}
	return c.deferCache(record)
}

func (c *Controller) repairDeferredPreparation(ctx context.Context, name string) error {
	defer c.lock(name)()
	record, err := c.store.Load(name)
	if err != nil {
		return err
	}
	a := cacheAttempt(&record)
	if !record.Terminal() || a == nil || !a.CachePreparationPending {
		return nil
	}
	raw, result, ok := c.heldResult(&record)
	if !ok {
		return fmt.Errorf("deferred preparation lost its original compiler result")
	}
	machine := c.machine(a.Machine)
	// A missing evidence file must not prevent the client from reading diagnostics.
	if machine != nil {
		dir := c.store.ResultPath(name, len(record.Attempts))
		if _, err := os.Stat(filepath.Join(dir, "build.log")); os.IsNotExist(err) {
			if err := c.copyLog(ctx, machine, a.Name, dir); err != nil {
				c.log.Warn("copy deferred cache build log", "attempt", a.Name, "error", err)
			}
		}
	}
	if err := c.preserveCacheEvidence(ctx, &record, machine, raw); err != nil {
		return c.cachePreparationError(&record, "preserve native cache evidence: "+err.Error())
	}
	return c.prepareCache(ctx, &record, machine, raw, result)
}

// PendingCaches is a durable index, not the scheduler's active request list.
// Completed compiler requests remain here until publication can release their
// retained head. Damaged entries stay marked and prevent retention expiry.
func (s *Store) PendingCaches() (records []Record, damaged []string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(filepath.Join(s.root, "pending-cache"))
	if err != nil {
		return nil, nil, err
	}
	for _, entry := range entries {
		if !requestName.MatchString(entry.Name()) {
			continue
		}
		record, err := s.load(s.requestDir(entry.Name()))
		if err == nil && cacheNeedsFollow(record) {
			records = append(records, record)
			continue
		}
		if err != nil && !os.IsNotExist(err) {
			damaged = append(damaged, entry.Name())
			continue
		}
		if err := os.Remove(filepath.Join(s.root, "pending-cache", entry.Name())); err != nil && !os.IsNotExist(err) {
			return nil, nil, err
		}
	}
	sort.Slice(records, func(i, j int) bool { return records[i].Sequence < records[j].Sequence })
	return records, damaged, nil
}

func (c *Controller) publicationDeadline(record *Record) error {
	a := cacheAttempt(record)
	if a == nil || !a.CachePublicationDeadline.IsZero() {
		return nil
	}
	// The deadline counts from the durable result-observation time, so a
	// restart never grants another wait period.
	anchor := a.Seen
	if anchor.IsZero() {
		anchor = c.Now().UTC()
	}
	a.CachePublicationDeadline = anchor.Add(time.Duration(c.config.CachePublicationWaitSeconds) * time.Second)
	return c.store.Save(*record)
}

func (c *Controller) deferCache(record *Record) error {
	a := record.Current()
	if a == nil || (!a.CachePreparationPending && (record.Cache == nil || record.Cache.State != "pending")) {
		return fmt.Errorf("no pending cache publication to defer")
	}
	raw, result, ok := c.heldResult(record)
	if !ok {
		return fmt.Errorf("deferred publication lost its copied compiler result")
	}
	if !result.Cleanup && a.CleanupReconciliation == nil {
		return fmt.Errorf("cannot release reservations before confirmed cleanup")
	}
	if !cacheCompilerOutcome(result) {
		return fmt.Errorf("cannot defer publication without an original compiler outcome")
	}
	a.Outcome, a.Failure, a.Reason, a.Error, a.Result, a.Ended = result.State, result.Failure, result.Reason, result.Error+a.ResultFilesNote, raw, c.Now().UTC()
	a.CachePublicationDeferredAt = c.Now().UTC()
	record.Error = a.Error
	// Deliberately do not queue head release. The pending marker protects the
	// copied evidence and publisher source until a validated acknowledgment.
	return c.decide(record)
}

func (c *Controller) finishDeferredCache(name string) error {
	defer c.lock(name)()
	record, err := c.store.Load(name)
	if err != nil {
		return err
	}
	if !record.Terminal() || record.Cache == nil || record.Cache.State == "pending" || !cacheNeedsFollow(record) {
		return nil
	}
	a := &record.Attempts[len(record.Attempts)-1]
	if a.CachePublicationDeferredAt.IsZero() {
		return fmt.Errorf("terminal cache publication lacks deferred provenance")
	}
	// A repeat after a crash rewrites the same release markers. It never
	// recompiles, changes the compiler outcome, or reclaims before acknowledgment.
	if err := c.queueRelease(*a, a.CleanupReconciliation != nil); err != nil {
		return err
	}
	if record.Cache.State == "refused" {
		if err := c.queueOutboxRelease(record, *a); err != nil {
			return err
		}
	}
	a.CacheReleaseQueued = true
	return c.store.Save(record)
}
