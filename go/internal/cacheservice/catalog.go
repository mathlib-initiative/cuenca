package cacheservice

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/lakemap"
)

// mapRetention is how long a private map of the profile catalog stays after an
// advance replaced it. Its only reader is the profile sync of a head between
// its fetch of the earlier profile and its fetch of the map. A plan reads only
// the current selection. advance sets the modification time of the private maps
// that it replaces. Every other map that no profile selects has its write time:
// a map of an earlier installation, or an external map that the operator's
// baseline tool replaced.
const mapRetention = time.Hour

// CatalogStatus is the result of the last removal of old catalog maps.
type CatalogStatus struct {
	LastRun time.Time `json:"last_run,omitzero"`
	// Bytes is the size of the catalog's maps after the run.
	Bytes        int64 `json:"bytes"`
	Removed      int   `json:"removed,omitempty"`
	RemovedBytes int64 `json:"removed_bytes,omitempty"`
	// Kept counts the maps that no profile selects and that are too recent
	// to remove.
	Kept  int    `json:"kept,omitempty"`
	Error string `json:"error,omitempty"`
}

// pruneCatalog removes, in each profile directory of the catalog, the maps
// that the installed profile does not select and whose modification time is
// more than mapRetention before now. It holds the project's advance lock, so
// no advance selects a map while it decides. It also measures the catalog
// and keeps, for each project, the bytes of the private maps that its
// profile of each cache key selects.
func (s *Service) pruneCatalog(now time.Time) {
	status := CatalogStatus{LastRun: now.UTC()}
	accepted := map[string]map[string]int64{}
	var failures []string
	var keys []string
	for _, entry := range s.config.Toolchains {
		if !slices.Contains(keys, entry.CacheKey) {
			keys = append(keys, entry.CacheKey)
		}
	}
	slices.Sort(keys)
	for _, key := range keys {
		for _, project := range sortedKeys(s.config.Projects) {
			if _, err := os.Lstat(filepath.Join(s.config.Profiles, key, project)); os.IsNotExist(err) {
				continue
			}
			bytes, err := s.pruneProject(key, project, now, &status)
			if err != nil {
				failures = append(failures, project+": "+safeError(err))
				continue
			}
			if accepted[project] == nil {
				accepted[project] = map[string]int64{}
			}
			accepted[project][key] = bytes
		}
	}
	status.Error = strings.Join(failures, "; ")
	if status.Removed > 0 {
		s.log.Info("old catalog maps removed", "maps", status.Removed, "bytes", status.RemovedBytes)
	}
	if status.Error != "" {
		s.log.Warn("catalog maps not checked", "error", status.Error)
	}
	s.catalog, s.accepted = status, accepted
}

// pruneProject prunes one profile directory and returns the bytes of the
// private maps that its profile selects.
func (s *Service) pruneProject(key, project string, now time.Time, status *CatalogStatus) (int64, error) {
	unlock, err := s.lockAdvance(filepath.Join(key, project))
	if err != nil {
		return 0, err
	}
	defer unlock()
	installed, err := s.loadInstalled(project, key)
	if err != nil {
		return 0, err
	}
	selected := map[string]bool{}
	for _, m := range installed.profile.Mappings {
		selected[m.SHA256+".jsonl"] = true
	}
	private := map[string]bool{}
	_, privates := splitMappings(installed.profile)
	for _, m := range privates {
		private[m.SHA256+".jsonl"] = true
	}
	entries, err := os.ReadDir(installed.dir)
	if err != nil {
		return 0, err
	}
	var accepted int64
	for _, e := range entries {
		if !mapFilePattern.MatchString(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			return 0, err
		}
		switch {
		case selected[e.Name()]:
			if private[e.Name()] {
				accepted += info.Size()
			}
		case now.Sub(info.ModTime()) < mapRetention:
			status.Kept++
		default:
			if err := os.Remove(filepath.Join(installed.dir, e.Name())); err != nil {
				return 0, err
			}
			status.Removed++
			status.RemovedBytes += info.Size()
			continue
		}
		status.Bytes += info.Size()
	}
	return accepted, nil
}

// Status is the state of the cache service on the control volume, which it
// reports to the controller (POST /v1/cache-status). The controller keeps
// it as it comes.
type Status struct {
	// Journals and JournalBytes are the count and the size of the
	// publication journals. The service removes a journal with its request,
	// not for space.
	Journals     int   `json:"journals"`
	JournalBytes int64 `json:"journal_bytes"`
	// The bounds of a ledger and of an accepted map. At a bound,
	// publication of the project stops.
	MaxLedgerEntries int   `json:"max_ledger_entries"`
	MaxLedgerBytes   int64 `json:"max_ledger_bytes"`
	MaxMapBytes      int64 `json:"max_map_bytes"`
	// Projects gives the fill level of each project's ledger and accepted
	// maps.
	Projects []ProjectStatus `json:"projects"`
	// Catalog is the result of the last removal of old catalog maps.
	Catalog CatalogStatus `json:"catalog"`
}

// ProjectStatus is the fill level of one project's ledger, and the bytes
// of the private accepted map that its installed profile of each cache key
// selects.
type ProjectStatus struct {
	Name             string           `json:"name"`
	LedgerEntries    int              `json:"ledger_entries"`
	LedgerBytes      int64            `json:"ledger_bytes"`
	AcceptedMapBytes map[string]int64 `json:"accepted_map_bytes"`
}

// report sends the service's status to the controller.
func (s *Service) report(ctx context.Context) {
	status := Status{MaxLedgerEntries: MaxLedgerEntries, MaxLedgerBytes: maxLedgerBytes, MaxMapBytes: lakemap.MaxBytes,
		Projects: []ProjectStatus{}, Catalog: s.catalog}
	if entries, err := os.ReadDir(s.journals); err == nil {
		for _, e := range entries {
			if !e.IsDir() || !namePattern.MatchString(e.Name()) {
				continue
			}
			status.Journals++
			_ = filepath.WalkDir(filepath.Join(s.journals, e.Name()), func(_ string, d fs.DirEntry, err error) error {
				if err == nil && d.Type().IsRegular() {
					if info, err := d.Info(); err == nil {
						status.JournalBytes += info.Size()
					}
				}
				return nil
			})
		}
	}
	for _, name := range sortedKeys(s.config.Projects) {
		ledger := s.ledgers[name]
		status.Projects = append(status.Projects, ProjectStatus{Name: name, LedgerEntries: ledger.Len(), LedgerBytes: ledger.Bytes(),
			AcceptedMapBytes: s.accepted[name]})
	}
	if err := s.controller.ReportStatus(ctx, status); err != nil {
		s.log.Warn("cache service status not reported", "error", safeError(err))
	}
}
