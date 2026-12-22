package hostservice

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/cacheprofiles"
)

// errEvidencePending: the artifacts of an ended attempt are not in the shared
// store yet, because a live build holds the store. The caller asks again.
var errEvidencePending = errors.New("the attempt's native cache artifacts are not ingested yet")

// reclaimAttemptCache ingests what the sandboxed Lake of an ended attempt left
// in the store's build directory, before the host serves the attempt's cache
// evidence. A build ingests its own artifacts when Lake ends; this covers a
// build whose process died. The controller builds a publication only from
// that evidence, so publication never names an artifact that is still in a
// private upper. A directory that cannot be ingested stays in place.
func (s *Service) reclaimAttemptCache(name string) error {
	if s.CacheProfiles == "" || s.Attempts == nil {
		return nil
	}
	status, err := s.Attempts.Inspect(name)
	if err != nil {
		return err
	}
	if status.State != attempt.StateEnded {
		// OpenCacheFile refuses a running attempt.
		return nil
	}
	record, err := s.Attempts.Load(name)
	if err != nil {
		return err
	}
	if record.Spec.Project == "" {
		// An attempt without a project has no sandboxed build.
		return nil
	}
	profile, err := cacheprofiles.Load(filepath.Join(s.CacheProfiles, record.Spec.CacheKey), record.Spec.Project)
	if err != nil {
		return err
	}
	build := buildcontext.BuildOverlayDirectory(profile.Directory, name)
	if _, err := os.Lstat(build); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	err = buildcontext.ReclaimBuilds(profile.Directory, os.Stderr)
	if errors.Is(err, buildcontext.ErrStoreBusy) {
		return errEvidencePending
	}
	if err != nil {
		return err
	}
	if _, err := os.Lstat(build); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("the build directory of attempt %s remains after its recovery", name)
	}
	return nil
}

// ReclaimCaches ingests and removes the build directories that builds left
// in the stores of the installed profiles. cuenca-host calls it at start,
// before it serves. A store that a live build holds is skipped: that
// build reclaims before it builds, and the evidence route waits for it. A
// directory that fails stays for the evidence route to try again.
func ReclaimCaches(stores []string) error {
	var failed error
	for _, store := range stores {
		if err := buildcontext.ReclaimBuilds(store, os.Stderr); err != nil && !errors.Is(err, buildcontext.ErrStoreBusy) {
			failed = errors.Join(failed, fmt.Errorf("reclaim native cache builds in %s: %w", store, err))
		}
	}
	return failed
}
