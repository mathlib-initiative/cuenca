package cacheservice

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"sync"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/cacheoutbox"
	"github.com/mathlib-initiative/cuenca/go/internal/controller"
	"github.com/mathlib-initiative/cuenca/go/internal/retrymap"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
)

// Retry maps let an infrastructure retry of a trusted native publishing request
// restore the packs that its interrupted attempt finished, also on another
// head. Early uploads learn one row input hash -> <hash>.ltar from a pack hint
// with an input hash ("d", stub/packlog.go), and only once the ledger holds
// that archive with the hint's size and SHA-256. The rows stay in memory, per
// request, bound to its source, project, toolchain and the installed catalog
// generation; a restart forgets them, which costs the retry only compilation.
//
// The export API gives them to the controller (GET /v1/retries/{attempt})
// for the placement of the next attempt of the same request. They never
// enter a profile, an accepted map, a revision map or an acknowledgment:
// publication reads only the Lake output map of the attempt that it
// finalizes, and Lake records the restored outputs of that attempt.
const (
	// retryTTL limits retention when the controller cannot confirm activity.
	retryTTL = 2 * time.Hour
	// maxRetryRequests and maxRetryRows bound the rows that the service
	// keeps; past them a request learns nothing more.
	maxRetryRequests = 16
	maxRetryRows     = 2 * retrymap.MaxRows
)

type retryRequest struct {
	// binding is the request's binding; its Attempt is empty.
	binding  retrymap.Binding
	attempts map[string]bool
	rows     map[string]string
	// conflicts are input hashes that two hints gave other archives; they
	// never get a row again in this request.
	conflicts map[string]bool
	touched   time.Time
}

type retryState struct {
	mu       sync.Mutex
	requests map[string]*retryRequest
	rows     int
}

func newRetryState() *retryState { return &retryState{requests: map[string]*retryRequest{}} }

// retryRow is one candidate row of an early batch.
type retryRow struct{ input, archive string }

// retryBinding is the binding of an early upload's request, or false for an
// attempt that keeps no rows: a clean build, or one without a valid source.
func (s *Service) retryBinding(u controller.CacheUpload, generation *string) (retrymap.Binding, bool) {
	if u.CleanProject || generation == nil {
		return retrymap.Binding{}, false
	}
	current, err := s.loadInstalled(u.Project, u.CacheKey)
	if err != nil || current.profile.CatalogGeneration != *generation {
		return retrymap.Binding{}, false
	}
	b := retrymap.Binding{RequestID: u.RequestID, Attempt: u.Attempt, Project: u.Project, CacheKey: u.CacheKey,
		ToolchainSHA256: u.ToolchainSHA256, SourceSHA256: u.SourceSHA256, CatalogGeneration: current.profile.CatalogGeneration}
	if !b.Valid() {
		return retrymap.Binding{}, false
	}
	b.Attempt = ""
	return b, true
}

// learnRetryRows keeps the rows of one early batch whose archives the
// ledger holds with the digest computed while reading the completed pack.
func (s *Service) learnRetryRows(u controller.CacheUpload, generation *string, hints []cacheoutbox.Hint) {
	var rows []retryRow
	ledger := s.ledgers[u.Project]
	for _, h := range hints {
		if h.Input == "" {
			continue
		}
		e, ok := ledger.Lookup(h.Hash)
		if !ok || e.Bytes != h.Bytes || e.SHA256 != h.SHA256 {
			continue
		}
		rows = append(rows, retryRow{input: h.Input, archive: h.Hash + ".ltar"})
	}
	if len(rows) == 0 {
		return
	}
	b, ok := s.retryBinding(u, generation)
	if !ok {
		return
	}
	s.retries.learn(b, u.Attempt, rows, time.Now())
}

func (r *retryState) learn(b retrymap.Binding, attempt string, rows []retryRow, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	req := r.requests[b.RequestID]
	if req != nil && req.binding != b {
		// Another source, toolchain or catalog generation: nothing of the
		// earlier rows serves this request any more.
		r.drop(b.RequestID)
		req = nil
	}
	if req == nil {
		if len(r.requests) >= maxRetryRequests {
			return
		}
		req = &retryRequest{binding: b, attempts: map[string]bool{}, rows: map[string]string{}, conflicts: map[string]bool{}}
		r.requests[b.RequestID] = req
	}
	req.attempts[attempt], req.touched = true, now
	for _, row := range rows {
		if !retrymap.ValidRow(row.input, row.archive) || req.conflicts[row.input] {
			continue
		}
		if prior, ok := req.rows[row.input]; ok {
			if prior != row.archive {
				delete(req.rows, row.input)
				req.conflicts[row.input] = true
			}
			continue
		}
		if len(req.rows)+len(req.conflicts) >= retrymap.MaxRows || r.rows >= maxRetryRows {
			continue
		}
		req.rows[row.input] = row.archive
		r.rows++
	}
}

func (r *retryState) drop(request string) {
	if req := r.requests[request]; req != nil {
		r.rows -= len(req.rows) + len(req.conflicts)
		delete(r.requests, request)
	}
}

// A replacement head may have to wait for the full attempt deadline.
// Keep rows while the controller confirms the request is still active.
func (s *Service) pruneRetries(ctx context.Context, now time.Time) {
	s.retries.mu.Lock()
	var names []string
	for name := range s.retries.requests {
		names = append(names, name)
	}
	s.retries.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for _, name := range names {
		// After a timeout, still expire each unconfirmed request.
		var record controller.Record
		err := ctx.Err()
		if err == nil {
			record, err = s.controller.Record(ctx, name)
		}
		s.retries.mu.Lock()
		if req := s.retries.requests[name]; req != nil {
			switch {
			case errors.Is(err, ErrRequestGone), err == nil && record.Terminal():
				s.retries.drop(name)
			case err == nil:
				req.touched = now
			case now.Sub(req.touched) > retryTTL:
				s.retries.drop(name)
			}
		}
		s.retries.mu.Unlock()
	}
}

// retryMap encodes the rows of b's request for the retry after b.Attempt,
// or false when the service keeps none for exactly that binding now.
func (s *Service) retryMap(b retrymap.Binding) ([]byte, bool, error) {
	if _, ok := s.config.Projects[b.Project]; !ok {
		return nil, false, nil
	}
	current, err := s.loadInstalled(b.Project, b.CacheKey)
	if err != nil {
		return nil, false, err
	}
	b.CatalogGeneration = current.profile.CatalogGeneration
	key := b
	key.Attempt = ""
	s.retries.mu.Lock()
	req := s.retries.requests[b.RequestID]
	if req == nil || req.binding != key || !req.attempts[b.Attempt] || len(req.rows) == 0 {
		s.retries.mu.Unlock()
		return nil, false, nil
	}
	rows := make(map[string]string, len(req.rows))
	maps.Copy(rows, req.rows)
	s.retries.mu.Unlock()
	data, err := retrymap.Encode(b, rows)
	return data, err == nil, err
}

// exportRetry answers GET /v1/retries/{attempt}?request_id=&project=&
// cache_key=&toolchain_sha256=&source_sha256= with the retry map, or 404.
func (s *Service) exportRetry(role func(*http.Request) string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if role(r) != servicetls.RoleController {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		q := r.URL.Query()
		b := retrymap.Binding{RequestID: q.Get("request_id"), Attempt: r.PathValue("attempt"), Project: q.Get("project"),
			CacheKey: q.Get("cache_key"), ToolchainSHA256: q.Get("toolchain_sha256"), SourceSHA256: q.Get("source_sha256")}
		if !b.Valid() || len(q) != 5 {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		data, ok, err := s.retryMap(b)
		switch {
		case err != nil:
			exportError(w, err)
		case !ok:
			http.Error(w, "not found", http.StatusNotFound)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(data)
		}
	}
}
