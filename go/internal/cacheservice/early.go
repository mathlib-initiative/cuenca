package cacheservice

import (
	"context"
	"errors"
	"slices"

	"github.com/mathlib-initiative/cuenca/go/internal/cacheoutbox"
	"github.com/mathlib-initiative/cuenca/go/internal/controller"
)

// Early uploads overlap object uploads with compilation. While a native
// attempt runs, the head's stub appends one hint per finished native pack
// to the attempt's pack log. Authority and candidates come from owner APIs:
// the controller lists the running native-cache attempts (GET
// /v1/cache-uploads) and the head's host API reads the pack log and
// describes hinted archives (cacheoutbox hints and describe). A hint is only
// a lookup key: the head describes Lake's own cache entry, and only bytes
// whose Lake hash matches. Early uploads use the same uploader as finalization
// but read only from worker outboxes. The head's live files stay on the head.
// Early work records verified objects in the ledger and nothing else: no
// map, profile or acknowledgment. Cursors live in memory; after a restart a
// pack log is read again, and ledger hits need no host read.
const (
	earlyFiles   = 32        // archives in one early batch
	earlyBytes   = 256 << 20 // bytes of one early batch; larger archives wait for finalization
	earlyRetries = 3         // passes a missing hinted entry may hold its cursor
)

type earlyCursor struct {
	offset  int64
	retries int
}

type earlyState struct {
	cursors map[string]*earlyCursor
	last    string
}

func newEarlyState() *earlyState { return &earlyState{cursors: map[string]*earlyCursor{}} }

// earlyAuthority checks a running attempt against the pinned head and the
// enrolled hosts.
func (s *Service) earlyAuthority(u controller.CacheUpload) bool {
	entry, supported := s.config.Toolchains[u.Toolchain]
	if !supported || entry.SHA256 != u.ToolchainSHA256 {
		return false
	}
	if _, ok := s.config.Projects[u.Project]; !ok || !s.config.IsHead(u.Machine) ||
		u.CacheKey != entry.CacheKey || !namePattern.MatchString(u.Attempt) {
		return false
	}
	for _, w := range u.Workers {
		if _, ok := s.config.Hosts[w]; !ok {
			return false
		}
	}
	return true
}

// earlyOnce runs at most one bounded batch of one attempt, rotating after
// the attempt served last. It reports whether hints remain to read now.
func (s *Service) earlyOnce(ctx context.Context) (bool, error) {
	uploads, err := s.controller.Uploads(ctx)
	if err != nil {
		return false, err
	}
	live := map[string]controller.CacheUpload{}
	var names []string
	for _, u := range uploads {
		if s.earlyAuthority(u) {
			live[u.Attempt] = u
			names = append(names, u.Attempt)
		}
	}
	for name := range s.early.cursors {
		if _, ok := live[name]; !ok {
			delete(s.early.cursors, name)
		}
	}
	if len(names) == 0 {
		return false, nil
	}
	slices.Sort(names)
	order := names
	if i := slices.IndexFunc(names, func(n string) bool { return n > s.early.last }); i > 0 {
		order = append(append([]string{}, names[i:]...), names[:i]...)
	}
	for _, name := range order {
		progress, worked, err := s.earlyBatch(ctx, live[name])
		if worked || err != nil {
			s.early.last = name
			return progress, err
		}
	}
	return false, nil
}

// earlyBatch reads the hints after the attempt's cursor, skips hashes that
// the ledger records, describes at most earlyFiles archives on the
// head and ensures them from the workers' outboxes. worked reports a host
// call that found hints.
func (s *Service) earlyBatch(ctx context.Context, u controller.CacheUpload) (progress, worked bool, err error) {
	cursor := s.early.cursors[u.Attempt]
	if cursor == nil {
		cursor = &earlyCursor{}
		s.early.cursors[u.Attempt] = cursor
	}
	answer, err := s.hosts.Hints(ctx, u.Machine, u.CacheKey, u.Attempt, cursor.offset)
	if err != nil {
		return false, false, err
	}
	if len(answer.Hints) == 0 {
		cursor.offset = answer.Offset
		return false, false, nil
	}
	ledger := s.ledgers[u.Project]
	var chosen []string
	var passed []cacheoutbox.Hint
	var total int64
	next := cursor.offset
	for _, h := range answer.Hints {
		if _, known := ledger.Lookup(h.Hash); known || h.Bytes > earlyBytes {
			passed = append(passed, h)
			next = h.Next
			continue
		}
		if len(chosen) == earlyFiles || total+h.Bytes > earlyBytes {
			break
		}
		chosen = append(chosen, h.Hash+".ltar")
		passed = append(passed, h)
		total += h.Bytes
		next = h.Next
	}
	// Even if description or upload fails, the ledger can confirm other
	// hints in this batch. Check it after any successful uploads.
	defer s.learnRetryRows(u, answer.CatalogGeneration, passed)
	if len(chosen) == 0 {
		cursor.offset = next
		return next < answer.Size, true, nil
	}
	described, err := s.hosts.Describe(ctx, u.Machine, u.CacheKey, u.Attempt, chosen)
	if err != nil {
		return false, true, err
	}
	var artifacts []Artifact
	for _, name := range chosen {
		d := described[name]
		if d == nil {
			// Lake moves its cache entry into place just after the stub
			// returns. Hold the cursor for a few passes, then leave the
			// archive to the finalization.
			if cursor.retries+1 < earlyRetries {
				cursor.retries++
				return false, true, s.earlyEnsure(ctx, u, artifacts)
			}
			continue
		}
		artifacts = append(artifacts, Artifact{Name: name, Bytes: d.Bytes, SHA256: d.SHA256, MD5Base64: d.MD5Base64})
	}
	cursor.retries = 0
	err = s.earlyEnsure(ctx, u, artifacts)
	cursor.offset = next
	return err == nil && next < answer.Size, true, err
}

func (s *Service) earlyEnsure(ctx context.Context, u controller.CacheUpload, artifacts []Artifact) error {
	if len(artifacts) == 0 {
		return nil
	}
	// The head worker also spools packs. Keep the live store out of early uploads.
	workers := append([]string{u.Machine}, u.Workers...)
	stats, err := s.uploader(u.Project, u.CacheKey).ensure(ctx, artifacts, workers, "")
	s.log.Info("native cache early batch", "attempt", u.Attempt, "described", len(artifacts), "known", stats.Known,
		"located", stats.Located, "uploaded", stats.Uploaded, "readback_reconciled", stats.Reconciled)
	if errors.Is(err, ErrNotAvailable) {
		return nil
	}
	return err
}
