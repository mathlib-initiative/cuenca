package identity

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/mathlib-initiative/cuenca/go/internal/policy"
)

// The /v1/auth route contract (go/docs/AUTH.md).
// Login IDs, codes, states and session tokens travel only in JSON bodies and
// the Authorization header. Every reply is JSON with "version": 1 and
// Cache-Control: no-store; errors are fixed text.
const (
	// MaxAuthBody is the largest body of a login route.
	MaxAuthBody    = 4096
	maxAuthHeaders = 16384
)

var authRoutes = map[string]string{
	"/v1/auth/config":       http.MethodGet,
	"/v1/auth/device":       http.MethodPost,
	"/v1/auth/device/poll":  http.MethodPost,
	"/v1/auth/web/start":    http.MethodPost,
	"/v1/auth/web/complete": http.MethodPost,
	"/v1/auth/session":      http.MethodGet,
	"/v1/auth/logout":       http.MethodPost,
}

// AuthHandler serves every /v1/auth/ route. With a nil broker, the config
// route reports login as disabled and the other routes are not found.
// Register it for the "/v1/auth/" prefix on the public listener only.
func AuthHandler(g *GitHubLogin) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status, value, header := authRoute(g, r)
		for k, v := range header {
			w.Header().Set(k, v)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(value)
	})
}

func failure(status int, message string, extra ...any) (int, LoginResult, map[string]string) {
	v := LoginResult{"version": 1, "error": message}
	for i := 0; i+1 < len(extra); i += 2 {
		v[extra[i].(string)] = extra[i+1]
	}
	return status, v, nil
}

func authRoute(g *GitHubLogin, r *http.Request) (int, LoginResult, map[string]string) {
	method, ok := authRoutes[r.URL.Path]
	// The raw target must be the plain path: no query, no escapes.
	if !ok || r.RequestURI != r.URL.Path {
		return failure(404, "not found")
	}
	if r.Method != method {
		status, v, _ := failure(405, "method not allowed")
		return status, v, map[string]string{"Allow": method}
	}
	size := 0
	for k, values := range r.Header {
		for _, v := range values {
			size += len(k) + len(v) + 4
		}
	}
	if size > maxAuthHeaders {
		return failure(431, "request headers are too large")
	}
	ctx := r.Context()
	var result LoginResult
	var err error
	switch {
	case r.URL.Path == "/v1/auth/config":
		if err = noBody(r); err == nil {
			if g == nil {
				return 200, LoginResult{"version": 1, "provider": "github", "enabled": false, "scopes": []string{}}, nil
			}
			result = g.PublicConfig()
		}
	case g == nil:
		return failure(404, "not found")
	case r.URL.Path == "/v1/auth/device":
		var body map[string]string
		if body, err = jsonBody(r, "scope"); err == nil {
			result, err = g.Start(ctx, body["scope"])
		}
	case r.URL.Path == "/v1/auth/device/poll":
		var body map[string]string
		if body, err = jsonBody(r, "login_id"); err == nil {
			result, err = g.Poll(ctx, body["login_id"])
		}
	case g.config.Browser == nil && (r.URL.Path == "/v1/auth/web/start" || r.URL.Path == "/v1/auth/web/complete"):
		return failure(404, "not found")
	case r.URL.Path == "/v1/auth/web/start":
		var body map[string]string
		if body, err = jsonBody(r, "redirect_uri"); err == nil {
			result, err = g.WebStart(body["redirect_uri"])
		}
	case r.URL.Path == "/v1/auth/web/complete":
		var body map[string]string
		if body, err = jsonBody(r, "login_id", "state", "code"); err == nil {
			result, err = g.WebComplete(ctx, body["login_id"], body["state"], body["code"])
		}
	case r.URL.Path == "/v1/auth/session":
		var token string
		if err = noBody(r); err == nil {
			if token, err = bearer(r); err == nil {
				result, err = g.Introspect(token)
			}
		}
	default: // logout
		var token string
		if err = noBody(r); err == nil {
			if token, err = bearer(r); err == nil {
				result, err = g.Logout(token)
			}
		}
	}
	var limited rateLimited
	switch {
	case err == nil:
		return 200, result, nil
	case errors.Is(err, ErrUnauthorized):
		return failure(401, "unauthorized")
	case errors.Is(err, errUnknownLogin):
		return failure(404, "unknown login")
	case errors.Is(err, errNotOffered):
		return failure(404, "not found")
	case errors.As(err, &limited):
		interval := max(1, min(maxInterval, limited.Interval))
		status, v, _ := failure(429, "too many login requests", "interval", interval)
		return status, v, map[string]string{"Retry-After": strconv.Itoa(interval)}
	case errors.Is(err, errInvalid):
		return failure(400, "invalid request")
	default:
		// Unavailable, or anything unexpected: never echo error text.
		return failure(503, "GitHub login is temporarily unavailable", "interval", retrySeconds)
	}
}

// single returns the one value of a framing or credential header.
func single(r *http.Request, name string) (string, bool, error) {
	values := r.Header.Values(name)
	if len(values) > 1 {
		return "", false, errInvalid
	}
	if len(values) == 0 {
		return "", false, nil
	}
	return values[0], true, nil
}

// noBody refuses any body. The server parsed the framing: ContentLength is
// -1 for a chunked body, and conflicting lengths never reach a handler.
func noBody(r *http.Request) error {
	if _, _, err := single(r, "Content-Length"); err != nil || len(r.TransferEncoding) > 0 || r.ContentLength != 0 {
		return errInvalid
	}
	return nil
}

// jsonBody reads one application/json object of at most 4096 bytes with
// exactly the given string keys and "version": 1.
func jsonBody(r *http.Request, keys ...string) (map[string]string, error) {
	n := r.ContentLength
	if _, _, err := single(r, "Content-Length"); err != nil || len(r.TransferEncoding) > 0 || n < 1 || n > MaxAuthBody {
		return nil, errInvalid
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, n+1))
	contentType, _, typeErr := single(r, "Content-Type")
	if err != nil || int64(len(data)) != n || typeErr != nil || contentType != "application/json" {
		return nil, errInvalid
	}
	var raw map[string]json.RawMessage
	if err := policy.Decode(data, &raw); err != nil || len(raw) != len(keys)+1 || string(raw["version"]) != "1" {
		return nil, errInvalid
	}
	body := map[string]string{}
	for _, key := range keys {
		var s string
		value, ok := raw[key]
		if !ok || json.Unmarshal(value, &s) != nil {
			return nil, errInvalid
		}
		body[key] = s
	}
	return body, nil
}

func bearer(r *http.Request) (string, error) {
	value, _, err := single(r, "Authorization")
	token, ok := cutBearer(value)
	if err != nil || !ok || !sessionPattern.MatchString(token) {
		return "", ErrUnauthorized
	}
	return token, nil
}

func cutBearer(value string) (string, bool) {
	const prefix = "Bearer "
	if len(value) <= len(prefix) || value[:len(prefix)] != prefix {
		return "", false
	}
	return value[len(prefix):], true
}
