package hostservice

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
)

// admitAttempt records the late workers of an attempt that runs here
// (attempt.Store.Admit). The body is the whole list. Each new worker must be
// a peer of this machine, so that the build can reach it. The build reads
// the list while Lake runs and prepares each new worker host.
func (s *Service) admitAttempt(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if s.Attempts == nil {
		respond(w, nil, os.ErrNotExist)
		return
	}
	var workers []attempt.Admission
	if err := buildcontext.Decode(http.MaxBytesReader(w, r.Body, attempt.MaxAdmissionBytes), &workers); err != nil {
		respondAttempt(w, nil, fmt.Errorf("%w: %w", attempt.ErrInvalid, err))
		return
	}
	stored, err := s.Attempts.Admitted(name)
	if err != nil {
		respondAttempt(w, nil, err)
		return
	}
	if len(workers) > len(stored) {
		// A worker that is admitted already needs no check again: the same
		// list can be sent again after the peers changed.
		peers := s.Peers
		if s.PeerNames != nil {
			if peers, err = s.PeerNames(); err != nil {
				respondAttempt(w, nil, fmt.Errorf("read worker peers: %w", err))
				return
			}
		}
		for _, worker := range workers[len(stored):] {
			if !peers[worker.Name] {
				respondAttempt(w, nil, fmt.Errorf("%w: the worker host %s is not known here", errRefused, worker.Name))
				return
			}
		}
	}
	if err := s.Attempts.Admit(name, workers); err != nil {
		respondAttempt(w, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// AdmitAttempt sends the whole list of the late workers of an attempt. A
// second call with the same list changes nothing.
func (c *Client) AdmitAttempt(ctx context.Context, name string, workers []attempt.Admission) error {
	if workers == nil {
		workers = []attempt.Admission{}
	}
	b, err := json.Marshal(workers)
	if err != nil {
		return err
	}
	r, err := c.request(ctx, "PUT", "/v1/attempts/"+url.PathEscape(name)+"/workers", bytes.NewReader(b))
	if err == nil {
		r.Body.Close()
	}
	return err
}
