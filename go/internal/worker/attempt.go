package worker

import (
	"github.com/mathlib-initiative/cuenca/go/internal/attemptid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type attemptOwnership = attemptid.Ownership

func (s *Server) claimAttempt() error {
	var err error
	s.ownership, err = attemptid.ClaimRoots(s.cfg.AttemptID, s.cfg.Workspace, s.cfg.LakeDir)
	return err
}

// Close releases process ownership. The marker remains to reject stale reuse.
func (s *Server) Close() {
	if s.artifactRoot != nil {
		s.artifactRoot.Close()
	}
	s.ownership.Close()
	if s.useLock != nil {
		s.useLock.Close()
	}
}

func (s *Server) checkAttempt(id string) error {
	if id != s.cfg.AttemptID {
		return status.Error(codes.FailedPrecondition, "worker belongs to another build")
	}
	return nil
}
