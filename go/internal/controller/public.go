package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	"github.com/mathlib-initiative/cuenca/go/internal/identity"
	"github.com/mathlib-initiative/cuenca/go/internal/prep"
)

// PublicAPI is the controller's public API, on its own listener and mux
// (127.0.0.1:8097, behind the tunnel). It serves the repository build
// contract of the released Go client and the CI example, and the GitHub
// login routes; nothing else of the controller is reachable through it.
//
//	POST /v1/repo-builds                      {request_id, project, commit, targets, warnings_as_errors?, clean_project?}
//	POST /v1/repo-builds                      multipart/form-data: "request" (the JSON above with "patch"), then "patch" (the patch object)
//	GET  /v1/repo-builds/{id}                 status: {request, state, source_sha256, result, controller}
//	POST /v1/repo-builds/{id}/cancel
//	GET  /v1/repo-builds/{id}/log             the last build log, or the preparation diagnostic
//	GET  /v1/repo-builds/{id}/log?from=N      the current log from byte N, also of a running attempt (followLog)
//	GET  /v1/repo-builds/{id}/cache           published cache export metadata
//	GET  /v1/repo-builds/{id}/cache/map
//	POST /v1/repo-builds/{id}/cache/read      {artifacts}
//	POST /v1/sessions                         {session_id, project}: open a build session
//	GET  /v1/sessions                         {sessions}: the caller's sessions
//	GET  /v1/sessions/{id}                    a session of the caller
//	DELETE /v1/sessions/{id}                  close it
//	*    /v1/auth/...                         identity.AuthHandler
//
// Every build route authenticates through identity (static token, GitHub
// CLI session, GitHub Actions OIDC) and serves only the request's owner. The
// internal principals of the private API are not principals here. Each reply
// outside 2xx of a build route is {"error": TEXT, "code": WORD}
// (refusal.go).
type PublicAPI struct {
	Controller *Controller
	Auth       *identity.Authenticator
	// authenticate, when set, replaces Auth.Authenticate. A test uses it to
	// make a GitHub login caller, which identity issues only through a
	// login with GitHub.
	authenticate func(ctx context.Context, authorization string) (identity.Caller, error)
}

// Public bounds: a small body, a few requests at once.
const (
	maxPublicBody     = 16 << 10
	maxPublicInFlight = 8
	// maxPatchInFlight bounds the submissions with a patch object, so that
	// they leave places for the small calls. PatchTimeout bounds reading one.
	maxPatchInFlight = 2
	PatchTimeout     = 2 * time.Minute
	// PublicTimeout bounds reading a public request and writing its answer
	// (the server's timeouts); a log or a cache map is the longest answer.
	PublicTimeout = 15 * time.Second
)

// publicStatus is the reply of GET /v1/repo-builds/{id}, of a submission
// and of a cancellation. "result" is the stable view of the request
// (result.go); "controller" is the record, whose fields can change.
type publicStatus struct {
	Request      Request     `json:"request"`
	State        string      `json:"state"`
	SourceSHA256 string      `json:"source_sha256,omitempty"`
	Result       BuildResult `json:"result"`
	Controller   Record      `json:"controller"`
}

func statusOf(record Record) publicStatus {
	// The owner's GitHub evidence is the controller's; the status leaves it out.
	record.Authority = nil
	return publicStatus{Request: record.Request, State: record.State, SourceSHA256: record.SourceSHA256, Result: resultOf(record), Controller: record}
}

// Handler returns the public handler.
func (a *PublicAPI) Handler() (http.Handler, error) {
	if a.Controller == nil || a.Auth == nil {
		return nil, errors.New("the public API needs a controller and an authenticator")
	}
	authenticate := a.authenticate
	if authenticate == nil {
		authenticate = a.Auth.Authenticate
	}
	mux := http.NewServeMux()
	auth := identity.AuthHandler(a.Auth.Login())
	mux.Handle("/v1/auth/", auth)
	mux.Handle("/v1/auth", auth)
	// Every other path is not found, with the error reply of the build routes.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		publicError(w, http.StatusNotFound, CodeNotFound, textNotFound)
	})
	build := func(pattern string, f func(identity.Caller, http.ResponseWriter, *http.Request)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			values := r.Header.Values("Authorization")
			if len(values) != 1 {
				publicError(w, http.StatusUnauthorized, CodeUnauthorized, textUnauthorized)
				return
			}
			caller, err := authenticate(r.Context(), values[0])
			switch {
			case errors.Is(err, identity.ErrUnavailable):
				w.Header().Set("Retry-After", "10")
				publicError(w, http.StatusServiceUnavailable, CodeUnavailable, "authentication temporarily unavailable")
				return
			case err != nil:
				publicError(w, http.StatusUnauthorized, CodeUnauthorized, textUnauthorized)
				return
			}
			f(caller, w, r)
		})
	}
	c := a.Controller
	patches := make(chan struct{}, maxPatchInFlight)
	build("POST /v1/repo-builds", func(caller identity.Caller, w http.ResponseWriter, r *http.Request) {
		var request Request
		var record Record
		var created bool
		var err error
		if media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); media == "multipart/form-data" {
			select {
			case patches <- struct{}{}:
				defer func() { <-patches }()
			default:
				w.Header().Set("Retry-After", "5")
				publicError(w, http.StatusServiceUnavailable, CodeUnavailable, "too many patch submissions in flight")
				return
			}
			record, created, err = a.submitPatch(caller, w, r)
		} else if err = buildcontext.Decode(http.MaxBytesReader(w, r.Body, maxPublicBody), &request); err != nil {
			err = ErrRefused
		} else {
			record, created, err = c.Submit(caller, request)
		}
		if err != nil {
			publicAnswer(w, nil, err)
			return
		}
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		publicJSON(w, status, statusOf(record))
	})
	build("POST /v1/sessions", func(caller identity.Caller, w http.ResponseWriter, r *http.Request) {
		var open struct {
			SessionID string `json:"session_id"`
			Project   string `json:"project"`
		}
		if err := buildcontext.Decode(http.MaxBytesReader(w, r.Body, maxPublicBody), &open); err != nil {
			publicAnswer(w, nil, ErrRefused)
			return
		}
		v, created, err := c.OpenSession(caller, open.SessionID, open.Project)
		if err != nil {
			publicAnswer(w, nil, err)
			return
		}
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		publicJSON(w, status, c.sessionStatus(v))
	})
	build("GET /v1/sessions", func(caller identity.Caller, w http.ResponseWriter, r *http.Request) {
		list, err := c.ListSessions(caller)
		if err != nil {
			publicAnswer(w, nil, err)
			return
		}
		publicJSON(w, http.StatusOK, map[string][]SessionStatus{"sessions": list})
	})
	build("GET /v1/sessions/{id}", func(caller identity.Caller, w http.ResponseWriter, r *http.Request) {
		v, err := c.GetSession(caller, r.PathValue("id"))
		if err != nil {
			publicAnswer(w, nil, err)
			return
		}
		publicJSON(w, http.StatusOK, c.sessionStatus(v))
	})
	build("DELETE /v1/sessions/{id}", func(caller identity.Caller, w http.ResponseWriter, r *http.Request) {
		v, err := c.CloseSession(caller, r.PathValue("id"))
		if err != nil {
			publicAnswer(w, nil, err)
			return
		}
		publicJSON(w, http.StatusOK, c.sessionStatus(v))
	})
	build("GET /v1/repo-builds/{id}", func(caller identity.Caller, w http.ResponseWriter, r *http.Request) {
		record, err := c.Get(caller, r.PathValue("id"))
		if err != nil {
			publicAnswer(w, nil, err)
			return
		}
		publicJSON(w, http.StatusOK, statusOf(record))
	})
	build("POST /v1/repo-builds/{id}/cancel", func(caller identity.Caller, w http.ResponseWriter, r *http.Request) {
		record, err := c.Cancel(caller, r.PathValue("id"))
		if err != nil {
			publicAnswer(w, nil, err)
			return
		}
		publicJSON(w, http.StatusOK, statusOf(record))
	})
	build("GET /v1/repo-builds/{id}/log", func(caller identity.Caller, w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("from") {
			a.followLog(caller, w, r)
			return
		}
		out := &lazyWriter{w: w, kind: "text/plain; charset=utf-8"}
		w.Header().Set("Cache-Control", "no-store")
		if err := c.Log(caller, r.PathValue("id"), out); err != nil && !out.wrote {
			publicAnswer(w, nil, err)
		}
	})
	build("GET /v1/repo-builds/{id}/cache", func(caller identity.Caller, w http.ResponseWriter, r *http.Request) {
		out := &lazyWriter{w: w, kind: "application/json"}
		w.Header().Set("Cache-Control", "no-store")
		if err := c.CacheExport(r.Context(), caller, r.PathValue("id"), "metadata", nil, out); err != nil && !out.wrote {
			publicAnswer(w, nil, err)
		}
	})
	build("GET /v1/repo-builds/{id}/cache/map", func(caller identity.Caller, w http.ResponseWriter, r *http.Request) {
		out := &lazyWriter{w: w, kind: "application/vnd.reservoir.outputs+json-lines"}
		w.Header().Set("Cache-Control", "no-store")
		if err := c.CacheExport(r.Context(), caller, r.PathValue("id"), "map", nil, out); err != nil && !out.wrote {
			publicAnswer(w, nil, err)
		}
	})
	build("POST /v1/repo-builds/{id}/cache/read", func(caller identity.Caller, w http.ResponseWriter, r *http.Request) {
		var body struct {
			Artifacts []string `json:"artifacts"`
		}
		if err := buildcontext.Decode(http.MaxBytesReader(w, r.Body, maxPublicBody), &body); err != nil {
			publicAnswer(w, nil, ErrRefused)
			return
		}
		out := &lazyWriter{w: w, kind: "application/json"}
		w.Header().Set("Cache-Control", "no-store")
		if err := c.CacheExport(r.Context(), caller, r.PathValue("id"), "read", body.Artifacts, out); err != nil && !out.wrote {
			publicAnswer(w, nil, err)
		}
	})
	slots := make(chan struct{}, maxPublicInFlight)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A login route has no authenticated caller. Its body is read before
		// the request takes a place, so a slow sender holds none. identity
		// refuses a body that is short, chunked or too large.
		if n := r.ContentLength; strings.HasPrefix(r.URL.Path, "/v1/auth/") && n > 0 && n <= identity.MaxAuthBody {
			body, _ := io.ReadAll(io.LimitReader(r.Body, n))
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			w.Header().Set("Retry-After", "1")
			publicError(w, http.StatusServiceUnavailable, CodeUnavailable, "too many requests in flight")
			return
		}
		mux.ServeHTTP(w, r)
	}), nil
}

// followLog answers a range of the current log (Controller.OpenLog) from
// the stream position "from". Positions count the bytes that the build
// wrote. The headers place the range: Cuenca-Log-Attempt (0 for a
// preparation diagnostic), Cuenca-Log-Start (the position of the first byte;
// after "from" when rotation overwrote the bytes between them),
// Cuenca-Log-Size (the length of the stream so far) and Cuenca-Log-Live. A
// follower asks again from Start plus the bytes that it read; another
// attempt, or a size below its position, starts the log anew.
func (a *PublicAPI) followLog(caller identity.Caller, w http.ResponseWriter, r *http.Request) {
	from, err := strconv.ParseInt(r.URL.Query().Get("from"), 10, 64)
	if err != nil || from < 0 {
		publicAnswer(w, nil, ErrRefused)
		return
	}
	body, view, err := a.Controller.OpenLog(r.Context(), caller, r.PathValue("id"), from)
	if err != nil {
		publicAnswer(w, nil, err)
		return
	}
	defer body.Close()
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Cuenca-Log-Attempt", strconv.Itoa(view.Attempt))
	h.Set("Cuenca-Log-Start", strconv.FormatInt(view.Start, 10))
	h.Set("Cuenca-Log-Size", strconv.FormatInt(view.Total, 10))
	h.Set("Cuenca-Log-Live", strconv.FormatBool(view.Live))
	// A range is at most hostservice.MaxLogRange bytes.
	if _, err := io.Copy(w, io.LimitReader(body, hostservice.MaxLogRange)); err != nil {
		panic(http.ErrAbortHandler)
	}
}

// submitPatch reads a multipart submission: the request, then its patch
// object, which it stages in the store and checks before SubmitPatch.
func (a *PublicAPI) submitPatch(caller identity.Caller, w http.ResponseWriter, r *http.Request) (Record, bool, error) {
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(PatchTimeout))
	_ = rc.SetWriteDeadline(time.Now().Add(PatchTimeout + PublicTimeout))
	r.Body = http.MaxBytesReader(w, r.Body, prep.MaxPatchBytes+maxPublicBody+64<<10)
	parts, err := r.MultipartReader()
	if err != nil {
		return Record{}, false, ErrRefused
	}
	var request Request
	part, err := parts.NextPart()
	if err != nil || part.FormName() != "request" || buildcontext.Decode(io.LimitReader(part, maxPublicBody), &request) != nil {
		return Record{}, false, ErrRefused
	}
	if request.Patch == "" {
		return Record{}, false, invalidPatch("the request names no patch")
	}
	// A caller that may not build a patch sends no patch object.
	if !caller.MayBuildPatches() {
		return Record{}, false, loginRequired()
	}
	if err := caller.AuthorizePatch(request.Project, request.Commit); err != nil {
		return Record{}, false, forbidden()
	}
	if part, err = parts.NextPart(); err != nil || part.FormName() != "patch" {
		return Record{}, false, invalidPatch("the patch part must follow the request part")
	}
	path, digest, err := a.Controller.store.StagePatch(part, prep.MaxPatchBytes)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) || errors.Is(err, ErrPatchTooLarge) {
			return Record{}, false, invalidPatch(fmt.Sprintf("the patch exceeds %d bytes", prep.MaxPatchBytes))
		}
		return Record{}, false, err
	}
	defer os.Remove(path)
	if _, err := parts.NextPart(); err != io.EOF {
		return Record{}, false, invalidPatch("unexpected part after the patch")
	}
	if digest != request.Patch {
		return Record{}, false, invalidPatch("the patch object's SHA-256 is not the request's patch")
	}
	f, err := os.Open(path)
	if err != nil {
		return Record{}, false, err
	}
	patch, err := prep.ReadPatch(f, nil)
	f.Close()
	switch {
	case errors.Is(err, prep.ErrPatch):
		return Record{}, false, invalidPatch(boundedText(strings.TrimPrefix(err.Error(), prep.ErrPatch.Error()+": ")))
	case err != nil:
		return Record{}, false, err
	case patch.Base != request.Commit:
		return Record{}, false, invalidPatch("the patch's base is not the request's commit")
	}
	return a.Controller.SubmitPatch(caller, request, path)
}

func publicJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// publicReply is the public error reply.
type publicReply struct {
	Error     string `json:"error"`
	Code      string `json:"code"`
	SessionID string `json:"session_id,omitempty"`
}

func publicError(w http.ResponseWriter, status int, code, text string) {
	publicJSON(w, status, publicReply{Error: text, Code: code})
}

// publicAnswer writes v, or the public refusal of err (publicRefusal).
func publicAnswer(w http.ResponseWriter, v any, err error) {
	if err == nil {
		publicJSON(w, http.StatusOK, v)
		return
	}
	refusal := publicRefusal(err)
	switch {
	case refusal.Status == http.StatusServiceUnavailable, refusal.Code == CodeSessionClosing:
		w.Header().Set("Retry-After", "5")
	case refusal.Status == http.StatusTooManyRequests:
		w.Header().Set("Retry-After", "30")
	}
	publicJSON(w, refusal.Status, publicReply{Error: refusal.Text, Code: refusal.Code, SessionID: refusal.SessionID})
}
