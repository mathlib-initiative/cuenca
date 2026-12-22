package client

import (
	"errors"
	"strconv"
	"strings"
)

// Exit codes. The top help and docs/users/client.md show the same table.
const (
	exitOK          = 0   // the command did its work; a build succeeded
	exitBuildFailed = 1   // the build ended and the sources are wrong
	exitUsage       = 2   // usage error; the client sent no request
	exitNoAnswer    = 3   // the build ended without an answer about the sources
	exitLogin       = 4   // the credentials are missing, expired or refused
	exitUnavailable = 5   // the service did not answer after the retries
	exitTimeout     = 6   // the client's timeout passed; the build continues
	exitRefused     = 7   // the service or the client refused the request as it is
	exitInterrupted = 130 // SIGINT or SIGTERM; the build continues
)

// failWith is a Failure with its exit code. fail(msg) is failWith(exitRefused, msg).
func failWith(code int, msg string) error { return &Failure{msg: msg, code: code} }

// failNext is failWith with next steps, which run prints after the message.
func failNext(code int, msg string, next ...string) error {
	return &Failure{msg: msg, code: code, next: next}
}

// noted adds a suffix to the message of err and next steps. The exit code
// stays the code of err.
type noted struct {
	err    error
	suffix string
	next   []string
}

func (n *noted) Error() string { return n.err.Error() + n.suffix }
func (n *noted) Unwrap() error { return n.err }

func note(err error, suffix string, next ...string) error {
	return &noted{err: err, suffix: suffix, next: next}
}

// exitCode maps an error to an exit code (docs/users/client.md, "Exit codes").
func exitCode(err error) int {
	var u usageError
	var f *Failure
	var h *HTTPFailure
	switch {
	case err == nil:
		return exitOK
	case errors.As(err, &u):
		return exitUsage
	case errors.As(err, &f):
		switch {
		case f.code != 0:
			return f.code
		case f.network:
			return exitUnavailable
		}
		return exitRefused
	case errors.As(err, &h):
		switch {
		case h.Status == 401 || h.Code == "login_required":
			return exitLogin
		case transientStatus(h.Status):
			return exitUnavailable
		}
		return exitRefused
	}
	return exitUnavailable
}

// message is the first stderr line of an error, without the "cuenca-client: "
// prefix. It holds fixed client texts and the controller's error text, which
// is fixed text plus values that the caller sent or owns. It never holds
// errors of net/http, net/url or encoding/json: they can hold URLs, signed
// grant queries or other service data.
func message(err error) string {
	var n *noted
	var f *Failure
	var h *HTTPFailure
	switch {
	case errors.As(err, &n):
		return message(n.err) + n.suffix
	case errors.As(err, &f):
		return f.msg
	case errors.As(err, &h):
		if h.Text != "" {
			return h.Text + " (HTTP " + strconv.Itoa(h.Status) + ")"
		}
		return "service answered HTTP " + strconv.Itoa(h.Status)
	}
	return "service unavailable"
}

// nextStep is the text after "next: " for err, or "". project is the
// project of the command, or "". Several steps are separate lines.
func nextStep(err error, project string) string {
	var n *noted
	var f *Failure
	var h *HTTPFailure
	switch {
	case errors.As(err, &n) && len(n.next) > 0:
		return strings.Join(n.next, "\n")
	case errors.As(err, &f):
		return strings.Join(f.next, "\n")
	case !errors.As(err, &h):
		return ""
	}
	switch {
	case h.Code == "login_required":
		return command(h.origin, "auth", "login") + ", then run the command without --token-file or --github-oidc; " +
			"an agent asks the operator for the patches permission of its token's principal"
	case h.Status == 401:
		return command(h.origin, "auth", "login")
	case (h.Code == "session_unknown" || h.Code == "session_ended") && project != "":
		return command(h.origin, "session", "open", project, "NEW_ID")
	case h.Code == "name_in_use":
		return "use a new --request-id"
	case h.Code == "session_limit" && h.SessionID != "":
		return "use --session " + h.SessionID + ", or run: " + command(h.origin, "session", "close", h.SessionID)
	case h.Code == "session_closing" && h.Status == 410 && project != "":
		// A build named a session that closes: a new session of the
		// project can open when the close ends.
		return "wait a few seconds, then run: " + command(h.origin, "session", "open", project, "NEW_ID")
	case h.Code == "session_closing":
		return "wait a few seconds, then run the same command again"
	}
	return ""
}

// command keeps follow-up commands on the same cluster even in a new shell.
func command(origin Origin, args ...string) string {
	parts := []string{"cuenca-client"}
	if origin.Scheme != "" {
		parts = append(parts, "--url", origin.String())
	}
	return strings.Join(append(parts, args...), " ")
}

// buildExit maps the "result" object of a status reply to an exit code
// (docs/users/client.md, "Exit codes"). done is true when the result is settled:
// the build is terminal and its cache cannot change.
func buildExit(result map[string]any) (code int, done bool) {
	done = result["settled"] == true
	state, failure := result["state"], result["failure"]
	switch {
	case state == "succeeded":
		return exitOK, done
	case state == "failed" && failure == "build":
		return exitBuildFailed, done
	case state == "failed" && failure == "preparation" && result["reason"] == "source":
		return exitBuildFailed, done
	}
	return exitNoAnswer, done
}

// transient reports a network error or a status of the retry list.
func transient(err error) bool {
	if f, ok := errors.AsType[*Failure](err); ok {
		return f.network
	}
	return transientStatus(httpStatus(err))
}

func transientStatus(status int) bool {
	switch {
	case status == 408, status == 429, status == 500, status == 502, status == 503, status == 504:
		return true
	}
	return status >= 520 && status <= 530
}
