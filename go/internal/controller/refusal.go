package controller

import (
	"errors"
	"fmt"
	"net/http"
	"os"
)

// The code words of a public error reply (go/docs/REQUEST-API.md).
// A client chooses its exit code and its next step from the code, never from
// the text.
const (
	CodeInvalidRequest   = "invalid_request"
	CodeInvalidPatch     = "invalid_patch"
	CodeSessionProject   = "session_project"
	CodeUnauthorized     = "unauthorized"
	CodeForbidden        = "forbidden"
	CodeLoginRequired    = "login_required"
	CodeNotFound         = "not_found"
	CodeSessionUnknown   = "session_unknown"
	CodeNameInUse        = "name_in_use"
	CodeSessionNameInUse = "session_name_in_use"
	CodeSessionBusy      = "session_busy"
	CodeSessionLimit     = "session_limit"
	CodeSessionEnded     = "session_ended"
	CodeSessionClosing   = "session_closing"
	CodeBusy             = "busy"
	CodeUnavailable      = "unavailable"
	CodeInternal         = "internal"
)

// The fixed texts of the public error reply.
const (
	textInvalidRequest    = "invalid request"
	textForbidden         = "project or commit is not allowed"
	textLoginRequired     = "a patch build and a build session need a GitHub login or a token with the patches permission"
	textNameInUse         = "request ID has different content or owner"
	textNotFound          = "not found"
	textUnauthorized      = "unauthorized"
	textBusy              = "the service takes no request at the moment"
	textShortOfSpace      = "the service is short of disk space and takes no request at the moment"
	textTooManySessions   = "you opened too many build sessions in the last hours"
	textUnavailable       = "temporarily unavailable"
	textInternal          = "internal error"
	textSessionBusyNoName = "the session has a build that has not ended; submit with supersede to cancel it"
)

// Refusal is a refusal of a public call with its public answer: the HTTP
// status, the code word and a text. The text is fixed text plus values that
// the caller sent or owns: a request name, a session name, a project name, a
// reason word. SessionID names the caller's session that the refusal is
// about (session_limit, session_ended, session_closing). Unwrap gives the sentinel of the
// refusal (ErrRefused, ErrForbidden, ErrConflict, ErrSessionBusy,
// ErrSessionLimit or os.ErrNotExist), so errors.Is keeps its meaning.
type Refusal struct {
	Status    int
	Code      string
	Text      string
	SessionID string
	kind      error
}

func (r *Refusal) Error() string { return r.Text }

func (r *Refusal) Unwrap() error { return r.kind }

func refuse(kind error, status int, code, text string) *Refusal {
	return &Refusal{Status: status, Code: code, Text: text, kind: kind}
}

// invalidRequest refuses the caller's request with a text that describes
// that request.
func invalidRequest(format string, args ...any) *Refusal {
	return refuse(ErrRefused, http.StatusBadRequest, CodeInvalidRequest, fmt.Sprintf(format, args...))
}

// invalidPatch refuses the caller's patch object. Its text describes that
// patch.
func invalidPatch(text string) *Refusal {
	return refuse(ErrRefused, http.StatusBadRequest, CodeInvalidPatch, "invalid patch: "+text)
}

// loginRequired refuses a patch build or a build session of a caller that is
// not a GitHub login.
func loginRequired() *Refusal {
	return refuse(ErrForbidden, http.StatusForbidden, CodeLoginRequired, textLoginRequired)
}

// shortOfSpace refuses a new request while the free space of the store's
// filesystem is below Config.ReserveBytes. It is a busy refusal: the caller
// tries again later.
func shortOfSpace() *Refusal {
	return refuse(ErrBusy, http.StatusTooManyRequests, CodeBusy, textShortOfSpace)
}

// tooManySessions refuses a new session of a caller that already uses its
// share of the session records (reserveSession).
func tooManySessions() *Refusal {
	return refuse(ErrBusy, http.StatusTooManyRequests, CodeBusy, textTooManySessions)
}

func forbidden() *Refusal {
	return refuse(ErrForbidden, http.StatusForbidden, CodeForbidden, textForbidden)
}

func sessionUnknown(id string) *Refusal {
	if !requestName.MatchString(id) {
		return refuse(os.ErrNotExist, http.StatusNotFound, CodeNotFound, textNotFound)
	}
	return refuse(os.ErrNotExist, http.StatusNotFound, CodeSessionUnknown, fmt.Sprintf("no session %s for this caller", id))
}

func sessionEnded(v Session) *Refusal {
	r := refuse(ErrRefused, http.StatusGone, CodeSessionEnded, fmt.Sprintf("session %s has ended (%s)", v.ID, v.Reason))
	r.SessionID = v.ID
	return r
}

// sessionClosing refuses a call that must wait until the caller's session v
// has closed. A new session of the project waits for it (409). A build of v
// can never run, so it gets 410, as for an ended session; the code tells the
// caller that a new session can open in a few seconds. The reply has
// Retry-After (publicAnswer).
func sessionClosing(v Session, build bool) *Refusal {
	r := refuse(ErrSessionLimit, http.StatusConflict, CodeSessionClosing,
		fmt.Sprintf("session %s is closing; try again in a few seconds", v.ID))
	if build {
		r = refuse(ErrRefused, http.StatusGone, CodeSessionClosing,
			fmt.Sprintf("session %s is closing; open a new session in a few seconds", v.ID))
	}
	r.SessionID = v.ID
	return r
}

func sessionProject(v Session) *Refusal {
	return refuse(ErrRefused, http.StatusBadRequest, CodeSessionProject, fmt.Sprintf("session %s is a session of project %s", v.ID, v.Project))
}

// noRequestOp marks the error of noRequest.
const noRequestOp = "find request"

// noRequest is the error of a request name that does not exist or that
// belongs to another caller. It is an *os.PathError of os.ErrNotExist, so
// os.IsNotExist and errors.Is hold; publicAnswer gives it the text
// "no request NAME for this caller". Another caller learns nothing.
func noRequest(name string) error {
	if !requestName.MatchString(name) {
		return os.ErrNotExist
	}
	return &os.PathError{Op: noRequestOp, Path: name, Err: os.ErrNotExist}
}

// publicRefusal maps an error to its public answer. Only a Refusal and a
// missing request carry a text with the caller's values; every other error
// gets the fixed text of its sentinel, so no text of the controller, a
// machine or the cache service reaches the caller.
func publicRefusal(err error) *Refusal {
	var refusal *Refusal
	var missing *os.PathError
	switch {
	case errors.As(err, &refusal):
		return refusal
	case errors.As(err, &missing) && missing.Op == noRequestOp:
		return refuse(os.ErrNotExist, http.StatusNotFound, CodeNotFound, fmt.Sprintf("no request %s for this caller", missing.Path))
	case errors.Is(err, ErrUnavailable):
		return refuse(ErrUnavailable, http.StatusServiceUnavailable, CodeUnavailable, textUnavailable)
	case errors.Is(err, ErrBusy):
		return refuse(ErrBusy, http.StatusTooManyRequests, CodeBusy, textBusy)
	case errors.Is(err, ErrForbidden):
		return forbidden()
	case errors.Is(err, ErrSessionBusy):
		return refuse(ErrSessionBusy, http.StatusConflict, CodeSessionBusy, textSessionBusyNoName)
	case errors.Is(err, ErrSessionLimit):
		return refuse(ErrSessionLimit, http.StatusConflict, CodeSessionLimit, "you already have an open session of this project")
	case errors.Is(err, ErrConflict):
		return refuse(ErrConflict, http.StatusConflict, CodeNameInUse, textNameInUse)
	case errors.Is(err, ErrRefused):
		return refuse(ErrRefused, http.StatusBadRequest, CodeInvalidRequest, textInvalidRequest)
	case errors.Is(err, os.ErrNotExist):
		return refuse(os.ErrNotExist, http.StatusNotFound, CodeNotFound, textNotFound)
	}
	return refuse(err, http.StatusInternalServerError, CodeInternal, textInternal)
}
