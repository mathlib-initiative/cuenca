package hostservice

import (
	"context"

	"github.com/mathlib-initiative/cuenca/go/internal/diskspace"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

// ExpireWorkspaces removes the released workspace records that are older
// than diskspace.RecordLifetime and counts the stale and the unreadable
// workspaces (workspace.ExpireReleased). A release moves its workspace out
// of the active inventory, so the task needs no lock of the host.
func (s *Service) ExpireWorkspaces(ctx context.Context) diskspace.Run {
	run := diskspace.Run{Start: s.now()}
	manager, ok := s.Workspaces.(interface {
		ExpireReleased(context.Context) (workspace.Expiry, error)
	})
	if !ok {
		return run
	}
	expiry, err := manager.ExpireReleased(ctx)
	run.Removed, run.Err = expiry.Removed, err
	run.Counts = map[string]int64{"stale": expiry.Stale, "unreadable": expiry.Unreadable}
	return run
}
