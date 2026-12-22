package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
)

// API is the controller's private API, on the overlay. Only the internal
// principals reach it; public callers use PublicAPI. The API serves mutual
// TLS: the role of the caller's certificate (servicetls.Receiver) selects
// the principal. Every call is short and can be sent again.
//
// The cache publisher principal (role cache) reaches:
//
//	GET  /v1/status
//	GET  /v1/requests/{name}
//	GET  /v1/cache-finalizations, /v1/cache-uploads
//	GET  /v1/requests/{name}/cache/{kind}
//	POST /v1/requests/{name}/cache/ack
//	GET  /v1/build-records
//	POST /v1/build-records/{name}/ack
//	POST /v1/cache-status
//
// The role admin (the controller's own certificate) has no principal and
// reaches only GET /v1/status.
//
// The observer principal (role observer) reaches only the read-only
// observation routes, and no other principal reaches them:
//
//	GET       /v1/observation/requests?ids=a,b,… or ?limit=N (the newest)
//	GET       /v1/observation/requests/{name}/attempts/{number}/log?tail=N
//	GET       /v1/observation/requests/{name}/preparations/{number}/log?tail=N
//	GET       /v1/observation/requests/{name}/patch (ObservedPatch)
//
// A refusal has a status that says what the caller can do: 400 the request
// is wrong as it is, 403 the caller may not ask for it, 409 the name is in
// use, 429 with Retry-After the controller takes nothing at the moment, 404
// no such request or source for this caller.
type API struct {
	Controller *Controller
	Store      *Store
	// Publisher is the principal of the role cache. Observer is the
	// principal of the role observer; nil refuses that role.
	Publisher Principal
	Observer  *Principal
	// Role gives the role of the caller of a request
	// (servicetls.Receiver.RequestRole).
	Role func(*http.Request) string
}

// Handler returns the HTTP handler of the API.
func (a *API) Handler() (http.Handler, error) {
	if a.Controller == nil || a.Store == nil || a.Role == nil {
		return nil, fmt.Errorf("the API needs a controller, a store and roles")
	}
	mux := http.NewServeMux()
	// handle serves the routes of the role cache; another caller gets 403.
	handle := func(pattern string, f func(Principal, http.ResponseWriter, *http.Request)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if a.Role(r) != servicetls.RoleCache {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			f(a.Publisher, w, r)
		})
	}
	// observed serves the read-only observation routes to the role
	// observer only.
	observed := func(pattern string, f func(Principal, http.ResponseWriter, *http.Request)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if a.Observer == nil || a.Role(r) != servicetls.RoleObserver {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			f(*a.Observer, w, r)
		})
	}
	observed("GET /v1/observation/requests", func(p Principal, w http.ResponseWriter, r *http.Request) {
		if limit, ok := observedLimit(r); ok {
			answer(w, a.Controller.ObserveRecent(p, limit), nil)
			return
		}
		ids, ok := observedIDs(r)
		if !ok {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		answer(w, a.Controller.ObserveRequests(p, ids), nil)
	})
	observed("GET /v1/observation/requests/{name}/preparations/{number}/log", func(p Principal, w http.ResponseWriter, r *http.Request) {
		limit, ok := hostservice.LogTailLimit(r)
		if !ok {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		number, err := strconv.Atoi(r.PathValue("number"))
		path := ""
		if err == nil {
			path, err = a.Controller.ObservedPreparationLog(p, r.PathValue("name"), number)
		}
		if err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		body, truncated, err := hostservice.ReadLogTail(path, limit)
		if errors.Is(err, os.ErrNotExist) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if err != nil {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		hostservice.WriteLogTail(w, body, truncated)
	})
	observed("GET /v1/observation/requests/{name}/attempts/{number}/log", func(p Principal, w http.ResponseWriter, r *http.Request) {
		limit, ok := hostservice.LogTailLimit(r)
		if !ok {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		number, err := strconv.Atoi(r.PathValue("number"))
		path := ""
		if err == nil {
			path, err = a.Controller.ObservedLog(p, r.PathValue("name"), number)
		}
		if err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		body, truncated, err := hostservice.ReadLogTail(path, limit)
		if errors.Is(err, os.ErrNotExist) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if err != nil {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		hostservice.WriteLogTail(w, body, truncated)
	})
	observed("GET /v1/observation/requests/{name}/patch", func(p Principal, w http.ResponseWriter, r *http.Request) {
		view, err := a.Controller.ObservePatch(p, r.PathValue("name"))
		if errors.Is(err, os.ErrNotExist) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if err != nil {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		// The text is source code: keep <, > and & as they are.
		w.Header().Set("Content-Type", "application/json")
		encoder := json.NewEncoder(w)
		encoder.SetEscapeHTML(false)
		_ = encoder.Encode(view)
	})
	handle("GET /v1/requests/{name}", func(p Principal, w http.ResponseWriter, r *http.Request) {
		record, err := a.Controller.read(p, r.PathValue("name"))
		// Internal readers need state and cache; never the caller's evidence.
		record.Authority = nil
		answer(w, record, err)
	})
	handle("GET /v1/cache-finalizations", func(p Principal, w http.ResponseWriter, r *http.Request) {
		var after uint64
		if q := r.URL.Query(); q.Has("after") {
			var err error
			after, err = strconv.ParseUint(q.Get("after"), 10, 64)
			if err != nil {
				answer(w, nil, ErrRefused)
				return
			}
		}
		page, err := a.Controller.CacheFinalizations(p, after)
		answer(w, page, err)
	})
	handle("GET /v1/requests/{name}/cache/{kind}", func(p Principal, w http.ResponseWriter, r *http.Request) {
		out := &lazyWriter{w: w, kind: "application/octet-stream"}
		if err := a.Controller.CacheEvidence(p, r.PathValue("name"), r.PathValue("kind"), out); err != nil && !out.wrote {
			answer(w, nil, err)
		}
	})
	handle("POST /v1/requests/{name}/cache/ack", func(p Principal, w http.ResponseWriter, r *http.Request) {
		var ack CacheAck
		if err := buildcontext.Decode(http.MaxBytesReader(w, r.Body, 1<<20), &ack); err != nil {
			answer(w, nil, fmt.Errorf("%w: %v", ErrRefused, err))
			return
		}
		record, err := a.Controller.AckCache(p, r.PathValue("name"), ack)
		answer(w, record, err)
	})
	handle("GET /v1/cache-uploads", func(p Principal, w http.ResponseWriter, r *http.Request) {
		uploads, err := a.Controller.CacheUploads(p)
		answer(w, uploads, err)
	})
	handle("GET /v1/build-records", func(p Principal, w http.ResponseWriter, r *http.Request) {
		records, err := a.Controller.BuildRecordUploads(p)
		answer(w, records, err)
	})
	handle("POST /v1/build-records/{name}/ack", func(p Principal, w http.ResponseWriter, r *http.Request) {
		var ack BuildRecordAck
		if err := buildcontext.Decode(http.MaxBytesReader(w, r.Body, 4096), &ack); err != nil {
			answer(w, nil, fmt.Errorf("%w: %v", ErrRefused, err))
			return
		}
		answer(w, struct{}{}, a.Controller.AckBuildRecord(p, r.PathValue("name"), ack))
	})
	handle("POST /v1/cache-status", func(p Principal, w http.ResponseWriter, r *http.Request) {
		status, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxCacheReportBytes))
		if err != nil {
			answer(w, nil, fmt.Errorf("%w: %v", ErrRefused, err))
			return
		}
		answer(w, struct{}{}, a.Controller.SetCacheStatus(p, status))
	})
	// The status serves the roles cache and admin.
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, r *http.Request) {
		if role := a.Role(r); role != servicetls.RoleCache && role != servicetls.RoleAdmin {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		v, err := a.Controller.Overview()
		answer(w, v, err)
	})
	return mux, nil
}

// observedLimit reads ?limit=N (1..MaxObservedRequests) when it is the only
// query.
func observedLimit(r *http.Request) (int, bool) {
	q := r.URL.Query()
	values, present := q["limit"]
	if !present || len(values) != 1 || len(q) != 1 {
		return 0, false
	}
	n, err := strconv.Atoi(values[0])
	return n, err == nil && n >= 1 && n <= MaxObservedRequests
}

// observedIDs reads ?ids=a,b,…: 1..MaxObservedRequests distinct, nonempty IDs.
func observedIDs(r *http.Request) ([]string, bool) {
	q := r.URL.Query()
	values, present := q["ids"]
	if !present || len(values) != 1 || len(q) != 1 {
		return nil, false
	}
	ids := strings.Split(values[0], ",")
	if len(ids) > MaxObservedRequests {
		return nil, false
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" || seen[id] {
			return nil, false
		}
		seen[id] = true
	}
	return ids, true
}

// lazyWriter sets the content type at the first byte of a stream.
type lazyWriter struct {
	w     http.ResponseWriter
	kind  string
	wrote bool
}

func (l *lazyWriter) Write(p []byte) (int, error) {
	if !l.wrote {
		l.w.Header().Set("Content-Type", l.kind)
		l.wrote = true
	}
	return l.w.Write(p)
}

func answer(w http.ResponseWriter, v any, err error) {
	if err == nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
		return
	}
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, ErrUnavailable):
		code = http.StatusServiceUnavailable
		w.Header().Set("Retry-After", "5")
	case errors.Is(err, ErrBusy):
		code = http.StatusTooManyRequests
		w.Header().Set("Retry-After", "30")
	case errors.Is(err, ErrForbidden):
		code = http.StatusForbidden
	case errors.Is(err, ErrConflict):
		code = http.StatusConflict
	case errors.Is(err, ErrRefused):
		code = http.StatusBadRequest
	case errors.Is(err, os.ErrNotExist):
		code = http.StatusNotFound
		err = errors.New("not found")
	}
	http.Error(w, err.Error(), code)
}
