package controller

import (
	"fmt"
	"strings"
)

const BlockedCacheBackpressure = "cache_backpressure"

// unpublishedAttempts reconstructs capacity from existing durable ownership.
// A head and its workers share one obligation. Unknown ownership fails closed;
// neither a timeout nor a publisher acknowledgment proves that cleanup finished.
func (c *Controller) unpublishedAttempts(active []Record, damaged []string) (map[string]struct{}, error) {
	owned := map[string]struct{}{}
	add := func(record Record) error {
		if a := record.Current(); a != nil && a.Publish {
			owned[a.Name] = struct{}{}
		}
		for _, a := range record.Attempts {
			if a.HeadRecoveryRequired {
				owned[a.Name] = struct{}{}
			}
			if a.CachePreparationPending {
				if !a.Publish {
					return fmt.Errorf("cache admission: preparation ownership is invalid")
				}
				owned[a.Name] = struct{}{}
			}
		}
		if record.Cache != nil && cacheNeedsFollow(record) {
			for _, a := range record.Attempts {
				if a.Name == record.Cache.Attempt && a.Publish {
					owned[a.Name] = struct{}{}
					return nil
				}
			}
			return fmt.Errorf("cache admission: publication ownership is invalid")
		}
		return nil
	}
	if len(damaged) != 0 {
		return owned, fmt.Errorf("cache admission: %d active records cannot be read", len(damaged))
	}
	for _, record := range active {
		if err := add(record); err != nil {
			return owned, err
		}
	}
	pending, unreadable, err := c.store.PendingCaches()
	if err != nil {
		return owned, err
	}
	if len(unreadable) != 0 {
		return owned, fmt.Errorf("cache admission: %d pending cache records cannot be read", len(unreadable))
	}
	for _, record := range pending {
		if err := add(record); err != nil {
			return owned, err
		}
	}
	releases, err := c.store.PendingReleases()
	if err != nil {
		return owned, err
	}
	seen := map[string]bool{}
	for _, release := range releases {
		if seen[release.Attempt] {
			continue
		}
		seen[release.Attempt] = true
		i := strings.LastIndex(release.Attempt, "-a")
		if i <= 0 {
			return owned, fmt.Errorf("cache admission: pending release has no request identity")
		}
		record, err := c.store.Load(release.Attempt[:i])
		if err != nil {
			return owned, fmt.Errorf("cache admission: pending release ownership cannot be read: %w", err)
		}
		found := false
		for _, a := range record.Attempts {
			if a.Name == release.Attempt {
				found = true
				if a.Publish {
					owned[a.Name] = struct{}{}
				}
				break
			}
		}
		if !found {
			return owned, fmt.Errorf("cache admission: pending release attempt is missing")
		}
	}
	return owned, nil
}

func (c *Controller) setCacheBackpressure(name string, blocked bool) error {
	defer c.lock(name)()
	record, err := c.store.Load(name)
	if err != nil || record.Terminal() || record.Current() != nil {
		return err
	}
	reason := ""
	if blocked && !record.CancelRequested {
		reason = BlockedCacheBackpressure
	}
	if record.BlockedReason == reason {
		return nil
	}
	record.BlockedReason = reason
	return c.store.Save(record)
}
