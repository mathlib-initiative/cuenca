package buildrun

import (
	"fmt"
	"path/filepath"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

// LateWorker is a worker host that joins a build while Lake runs. Its
// caller reserved Slots compiler slots on the host.
type LateWorker struct {
	Endpoint hostservice.Endpoint
	Slots    int
}

// nextAdmissions reads the late workers and returns the ones that are new.
// The list only grows: the workers admitted before must be its prefix, with
// the same host and slots. It stays within the build's ceilings, which
// were fixed before Lake started (Config.MaxLateWorkers, MaxLateSlots), and
// names no host twice.
func nextAdmissions(cfg Config, initial []hostservice.Endpoint, admitted []LateWorker) ([]LateWorker, error) {
	list, err := cfg.Admission()
	if err != nil {
		return nil, err
	}
	if len(list) < len(admitted) {
		return nil, fmt.Errorf("admission must retain the admitted workers")
	}
	if len(list) > cfg.MaxLateWorkers || len(initial)+len(list) > workspace.MaxWorkers {
		return nil, fmt.Errorf("admission exceeds %d late workers", cfg.MaxLateWorkers)
	}
	seen, slots := map[string]bool{}, 0
	for _, endpoint := range initial {
		seen[endpoint.URL] = true
	}
	for i, w := range list {
		if i < len(admitted) && (w.Endpoint.URL != admitted[i].Endpoint.URL || w.Slots != admitted[i].Slots) {
			return nil, fmt.Errorf("admission changes late worker %d", i+1)
		}
		if w.Endpoint.URL == "" || seen[w.Endpoint.URL] {
			return nil, fmt.Errorf("admission repeats or omits a host URL")
		}
		if w.Slots < 1 || w.Slots > 1024 {
			return nil, fmt.Errorf("late worker slots must be between 1 and 1024")
		}
		seen[w.Endpoint.URL] = true
		slots += w.Slots
	}
	if slots > cfg.MaxLateSlots {
		return nil, fmt.Errorf("admission exceeds %d late worker slots", cfg.MaxLateSlots)
	}
	return list[len(admitted):], nil
}

// matchesSpec checks that a prepared workspace is the one that its spec
// asked for.
func matchesSpec(spec workspace.Spec, c buildcontext.Description) error {
	if c.Version != buildcontext.FlexibleVersion || c.AttemptID != spec.AttemptID || c.ParticipantID != spec.ParticipantID || c.SourceSHA256 != spec.Source.SHA256 || c.CacheKey != spec.CacheKey || c.ToolchainSHA256 != spec.ToolchainSHA256 {
		return fmt.Errorf("workspace description of %s does not match the requested identity", spec.ParticipantID)
	}
	return nil
}

// compatibleParticipant checks the prepared workspace of a worker against
// its spec and against the head. Every worker passes it before it starts,
// an initial worker as well as a late one.
func compatibleParticipant(spec workspace.Spec, c, head buildcontext.Description) error {
	if err := matchesSpec(spec, c); err != nil {
		return err
	}
	if c.Toolchain != head.Toolchain {
		return fmt.Errorf("%s has an incompatible toolchain", spec.ParticipantID)
	}
	sameLayout := func(headPath, workerPath string) bool {
		a, err := filepath.Rel(head.Workspace, headPath)
		b, other := filepath.Rel(c.Workspace, workerPath)
		return err == nil && other == nil && a == b
	}
	if !sameLayout(head.LakeDir, c.LakeDir) || (head.PackagesFile == "") != (c.PackagesFile == "") {
		return fmt.Errorf("%s has incompatible root relationships", spec.ParticipantID)
	}
	if len(head.BuildDirectories) != len(c.BuildDirectories) {
		return fmt.Errorf("%s has a different number of build directories", spec.ParticipantID)
	}
	for i, dir := range head.BuildDirectories {
		if !sameLayout(dir, c.BuildDirectories[i]) {
			return fmt.Errorf("%s has incompatible package build directories", spec.ParticipantID)
		}
	}
	return nil
}
