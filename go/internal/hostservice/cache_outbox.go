package hostservice

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"

	"errors"
	"fmt"
	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/cacheprofiles"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/cacheoutbox"
)

const outboxRequestLimit = 180 * time.Second

// OutboxPublisher serves the cache outbox routes to the role cache, which
// cannot operate the host control API (allowed). It locates and uploads
// preserved archives, and reclaims the archives of acknowledged builds; the
// outbox lock keeps the reclaim apart from the workers (cacheoutbox.LockFile).
type OutboxPublisher struct {
	stores map[string]*cacheoutbox.Store
	handle func(context.Context, string, []byte) ([]byte, error)
	// store serves /v1/cache-store/ on a head with native cache profiles.
	store func(context.Context, string, []byte) ([]byte, error)
	busy  chan struct{}
	// outboxes are the outboxes of the capability, by cache key.
	outboxes map[string]*cacheoutbox.Outbox
}

// SetStore adds the head store operations (describe, upload, hints) of the
// shared native artifact store to the publisher.
func (p *OutboxPublisher) SetStore(store *cacheoutbox.Store) {
	p.stores[store.CacheKey()] = store
	p.store = func(ctx context.Context, operation string, body []byte) ([]byte, error) {
		var request struct {
			CacheKey string `json:"cache_key"`
		}
		if json.Unmarshal(body, &request) != nil {
			return nil, cacheoutbox.ErrInvalidRequest
		}
		store := p.stores[request.CacheKey]
		if store == nil {
			return nil, cacheoutbox.ErrInvalidRequest
		}
		return store.Handle(ctx, operation, body)
	}
}

// NewOutboxPublisher binds the publisher to this host's outboxes. Neither an
// HTTP request nor a build can choose a command, a path or a destination.
func NewOutboxPublisher(outboxes ...*cacheoutbox.Outbox) (*OutboxPublisher, error) {
	if len(outboxes) == 0 {
		return nil, fmt.Errorf("the publisher needs a cache outbox")
	}
	boxes := map[string]*cacheoutbox.Outbox{}
	for _, outbox := range outboxes {
		boxes[outbox.CacheKey()] = outbox
	}
	handle := func(ctx context.Context, operation string, body []byte) ([]byte, error) {
		var request struct {
			CacheKey string `json:"cache_key"`
		}
		if json.Unmarshal(body, &request) != nil {
			return nil, cacheoutbox.ErrInvalidRequest
		}
		outbox := boxes[request.CacheKey]
		if outbox == nil {
			return nil, cacheoutbox.ErrInvalidRequest
		}
		return outbox.Handle(ctx, operation, body)
	}
	return &OutboxPublisher{stores: map[string]*cacheoutbox.Store{}, handle: handle, busy: make(chan struct{}, 1), outboxes: boxes}, nil
}

// serve runs one operation at a time on this host, bounded in request size
// and time. A cancelled request cancels its uploads.
func (p *OutboxPublisher) serve(w http.ResponseWriter, r *http.Request) {
	handle := p.handle
	operation, outbox := strings.CutPrefix(r.URL.Path, "/v1/cache-outbox/")
	valid := operation == cacheoutbox.Locate || operation == cacheoutbox.Upload || operation == cacheoutbox.Cleanup
	if !outbox {
		operation = strings.TrimPrefix(r.URL.Path, "/v1/cache-store/")
		handle = p.store
		valid = handle != nil && (operation == cacheoutbox.Describe || operation == cacheoutbox.Upload || operation == cacheoutbox.Hints)
	}
	if r.Method != http.MethodPost || !valid || r.URL.RawQuery != "" {
		http.NotFound(w, r)
		return
	}
	select {
	case p.busy <- struct{}{}:
		defer func() { <-p.busy }()
	default:
		w.Header().Set("Retry-After", "1")
		http.Error(w, "publisher operation busy", http.StatusServiceUnavailable)
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(10 * time.Second))
	input, err := io.ReadAll(http.MaxBytesReader(w, r.Body, cacheoutbox.RequestLimit))
	if err != nil {
		http.Error(w, "invalid publisher request", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), outboxRequestLimit)
	defer cancel()
	output, err := handle(ctx, operation, input)
	if errors.Is(err, cacheoutbox.ErrInvalidRequest) {
		http.Error(w, "invalid publisher request", http.StatusBadRequest)
		return
	}
	if err != nil {
		// The errors of the outbox and the store never carry a signed URL
		// or the request; keep the answer generic anyway.
		slog.Warn("publisher operation failed", "operation", operation, "cause", err)
		http.Error(w, "publisher operation failed", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(output)
}

// publisherPath reports a route of the outbox publisher.
func publisherPath(path string) bool {
	return strings.HasPrefix(path, "/v1/cache-outbox/") || strings.HasPrefix(path, "/v1/cache-store/")
}

// readOnlyPublisher reports an operation that reads only: it takes no host
// maintenance lock, like an observation.
func readOnlyPublisher(r *http.Request) bool {
	switch r.URL.Path {
	case "/v1/cache-outbox/locate", "/v1/cache-store/describe", "/v1/cache-store/hints":
		return r.Method == http.MethodPost
	}
	return false
}

// EarlyFiles gives the pack log and the head Lake overlay upper of a running
// attempt with a native cache profile (cacheoutbox.AttemptFiles).
func (s *Service) EarlyFiles(name string) (string, string, error) {
	if s.Attempts == nil || s.CacheProfiles == "" {
		return "", "", os.ErrNotExist
	}
	status, err := s.Attempts.Inspect(name)
	if err != nil {
		return "", "", err
	}
	if status.State != attempt.StateRunning {
		return "", "", fmt.Errorf("attempt %s is not running", name)
	}
	record, err := s.Attempts.Load(name)
	if err != nil {
		return "", "", err
	}
	profile, err := cacheprofiles.Load(filepath.Join(s.CacheProfiles, record.Spec.CacheKey), record.Spec.Project)
	if err != nil {
		return "", "", err
	}
	return filepath.Join(s.Attempts.ResultDirectory(name), buildcontext.PackLogName),
		filepath.Join(buildcontext.BuildOverlayDirectory(profile.Directory, name), "upper"), nil
}
