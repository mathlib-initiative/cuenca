package attempt

import (
	"errors"
	"testing"
)

// Only a publishing worker-cache attempt of a project, not clean and not in
// a session, names a retry map.
func TestRetryMapNeedsAPublishingAttempt(t *testing.T) {
	good := spec("req1-a2")
	good.Project, good.Publish, good.WorkerCache, good.RetryMapSHA256 = "rh", true, true, digest
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Spec){
		"digest":     func(s *Spec) { s.RetryMapSHA256 = "AA" },
		"patch":      func(s *Spec) { s.Publish = false },
		"no project": func(s *Spec) { s.Project = "" },
		"clean":      func(s *Spec) { s.CleanProject = true },
		"no worker":  func(s *Spec) { s.WorkerCache = false },
		"session":    func(s *Spec) { s.Publish, s.Session = false, "s1" },
	} {
		s := good
		change(&s)
		if err := s.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
