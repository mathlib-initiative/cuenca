package preparation

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
)

// maxSpecBytes bounds a PUT body.
const maxSpecBytes = 16 << 10

// Handler serves the preparation routes. The host mounts it behind its own
// role check; it authenticates nothing itself.
//
//	PUT    /v1/preparations/{name}         Spec -> Status (same content again: same answer)
//	GET    /v1/preparations/{name}         Status
//	POST   /v1/preparations/{name}/cancel  Status
//	GET    /v1/preparations/{name}/log     the sandbox log tail, at most MaxLogBytes
//	DELETE /v1/preparations/{name}         release: 204; an unknown name too
func Handler(s *Store) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /v1/preparations/{name}", func(w http.ResponseWriter, r *http.Request) {
		var spec Spec
		err := buildcontext.Decode(io.LimitReader(r.Body, maxSpecBytes), &spec)
		if err != nil {
			err = fmt.Errorf("%w: %w", ErrInvalid, err)
		} else if spec.Name != r.PathValue("name") {
			err = fmt.Errorf("%w: the name differs from the resource", ErrInvalid)
		}
		var status Status
		if err == nil {
			status, err = s.Accept(r.Context(), spec)
		}
		respond(w, status, err)
	})
	mux.HandleFunc("GET /v1/preparations/{name}", func(w http.ResponseWriter, r *http.Request) {
		status, err := s.Inspect(r.PathValue("name"))
		respond(w, status, err)
	})
	mux.HandleFunc("POST /v1/preparations/{name}/cancel", func(w http.ResponseWriter, r *http.Request) {
		status, err := s.Cancel(r.PathValue("name"))
		respond(w, status, err)
	})
	mux.HandleFunc("GET /v1/preparations/{name}/log", func(w http.ResponseWriter, r *http.Request) {
		if _, err := s.Load(r.PathValue("name")); err != nil && !errors.Is(err, errDamaged) {
			respond(w, Status{}, err)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_ = s.Log(r.PathValue("name"), w)
	})
	mux.HandleFunc("DELETE /v1/preparations/{name}", func(w http.ResponseWriter, r *http.Request) {
		if err := s.Remove(r.PathValue("name")); err != nil {
			respond(w, Status{}, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

func respond(w http.ResponseWriter, status Status, err error) {
	if err != nil {
		code := http.StatusInternalServerError
		switch {
		case errors.Is(err, ErrUnknown), errors.Is(err, os.ErrNotExist):
			code = http.StatusNotFound
		// 400: this host never takes the spec; 409: the name is spent; 429: later.
		case errors.Is(err, ErrInvalid), errors.Is(err, ErrProject):
			code = http.StatusBadRequest
		case errors.Is(err, ErrFull):
			code = http.StatusTooManyRequests
		case errors.Is(err, ErrConflict), errors.Is(err, ErrUsed), errors.Is(err, ErrRunning):
			code = http.StatusConflict
		}
		http.Error(w, err.Error(), code)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(status)
}
