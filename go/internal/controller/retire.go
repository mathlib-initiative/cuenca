package controller

import (
	"fmt"
	"slices"
	"time"
)

// HeadRecoveryResolution records why a head recovery hold no longer holds.
type HeadRecoveryResolution struct {
	// Machine is the retired head that held the unretained outputs.
	Machine    string    `json:"machine"`
	ResolvedAt time.Time `json:"resolved_at"`
	Note       string    `json:"note"`
}

// Retirement is what RetireMachine changed and what it left.
type Retirement struct {
	// Released are the pending releases on the machine that were dropped:
	// attempts, preparations and abandoned outboxes.
	Released []PendingRelease
	// Resolved are the attempts whose head recovery hold was on the machine.
	Resolved []string
	// Unpublished are attempts with unpublished cache work whose head is the
	// machine. RetireMachine leaves them as they are.
	Unpublished []string
}

// RetireMachine forgets what the controller still expects from a machine
// that an operator retired: a machine that is not in the configuration any
// more and will not come back under this name. It runs offline: the caller
// holds the store, so no controller runs.
//
// It drops the pending releases on the machine, and clears a head recovery
// hold whose head is the machine. It never deletes data on a machine, and it
// never touches a hold or unpublished cache work on another machine. It
// refuses while an attempt that has not ended names the machine, and while a
// record cannot be read, because then the ownership is unknown.
func RetireMachine(store *Store, configured []string, name string, now time.Time) (Retirement, error) {
	var done Retirement
	if name == "" || slices.Contains(configured, name) {
		return done, fmt.Errorf("machine %q is in the configuration; remove it from the configuration first", name)
	}
	active, damaged, err := store.Active()
	if err != nil {
		return done, err
	}
	pending, damagedCache, err := store.PendingCaches()
	if err != nil {
		return done, err
	}
	if len(damaged)+len(damagedCache) != 0 {
		return done, fmt.Errorf("%d request records cannot be read; ownership is unknown", len(damaged)+len(damagedCache))
	}
	for _, record := range active {
		if a := record.Current(); a != nil && (a.Machine == name || slices.Contains(a.Workers, name)) {
			return done, fmt.Errorf("attempt %s on machine %s has not ended; retire the machine after it ends", a.Name, name)
		}
	}
	for _, record := range pending {
		changed := false
		for i := range record.Attempts {
			a := &record.Attempts[i]
			if a.HeadRecoveryRequired && a.Machine == name {
				a.HeadRecoveryRequired = false
				a.HeadRecoveryResolution = &HeadRecoveryResolution{Machine: name, ResolvedAt: now.UTC(), Note: "the head machine was retired; its unretained outputs are not recoverable through the controller"}
				done.Resolved = append(done.Resolved, a.Name)
				changed = true
			}
		}
		if changed {
			if err := store.Save(record); err != nil {
				return done, err
			}
		}
		if a := cacheAttempt(&record); a != nil && a.Machine == name && a.CachePreparationPending ||
			record.Cache != nil && record.Cache.Machine == name && cacheNeedsFollow(record) {
			done.Unpublished = append(done.Unpublished, record.Request.RequestID)
		}
	}
	releases, err := store.PendingReleases()
	if err != nil {
		return done, err
	}
	for _, release := range releases {
		if release.Machine != name {
			continue
		}
		if err := store.RemovePendingRelease(release); err != nil {
			return done, err
		}
		done.Released = append(done.Released, release)
	}
	preparations, err := store.PendingPreparationReleases()
	if err != nil {
		return done, err
	}
	for _, release := range preparations {
		if release.Machine == name {
			if err := store.RemovePendingPreparationRelease(release); err != nil {
				return done, err
			}
			done.Released = append(done.Released, release)
		}
	}
	outboxes, err := store.PendingOutboxReleases()
	if err != nil {
		return done, err
	}
	for _, o := range outboxes {
		if o.Machine == name {
			if err := store.RemovePendingOutboxRelease(o); err != nil {
				return done, err
			}
			done.Released = append(done.Released, PendingRelease{o.Attempt, o.Machine})
		}
	}
	return done, nil
}
