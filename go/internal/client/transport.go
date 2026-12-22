package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildinfo"
)

// userAgent names the client and its revision.
var userAgent = "cuenca-client/" + buildinfo.Revision()

const (
	maxJSON     = 1 << 20
	maxLog      = 64<<20 + 1024
	maxMap      = 128 << 20
	maxArtifact = 1 << 30
	// JSON calls have a total deadline. Streams have a stall timer: 600 s for
	// the API, 120 s for objects.
	jsonTimeout = 600 * time.Second
	streamStall = 600 * time.Second
	objectStall = 120 * time.Second
	oidcTimeout = 10 * time.Second
)

// Failure is a client error with fixed text and an exit code. The client
// prints fixed client texts and the controller's error texts (HTTPFailure).
// The controller sends fixed texts plus values that the caller sent or
// owns, so the rule "no service data in errors" is the controller's rule.
// The client prints no other error text: errors of net/http, net/url and
// encoding/json can hold URLs, signed grant queries or service data.
type Failure struct {
	msg string
	// code is the exit code; 0 means exitRefused, or exitUnavailable with
	// network.
	code int
	// network marks a transport failure that the client retries.
	network bool
	// next holds the next steps, which run prints after the message.
	next []string
}

func (f *Failure) Error() string { return f.msg }

func fail(msg string) error { return &Failure{msg: msg} }

func unavailable() error { return &Failure{msg: "service unavailable", network: true} }

// invalidReply is a reply that is not valid: bad JSON, a bad length or
// another request. The client does not retry it.
func invalidReply(msg string) error { return failWith(exitUnavailable, msg) }

// HTTPFailure is a response status outside 2xx. A redirect is a failure too.
// Code, Text and SessionID come from the controller's JSON error reply
// {"error": TEXT, "code": WORD, "session_id": ID}; they are empty for
// another body.
type HTTPFailure struct {
	Status                int
	Code, Text, SessionID string
	// retryAfter is the wait in seconds that the reply names, or 0.
	retryAfter int64
	// origin is the service origin, for the next step.
	origin Origin
}

func (f *HTTPFailure) Error() string { return message(f) }

var codePattern = regexp.MustCompile(`^[a-z][a-z_]{0,39}$`)

// readFailure reads a reply outside 2xx: at most 4,096 bytes of its body.
// The error text loses its control characters; a text of more than 1,100
// characters is dropped.
func readFailure(resp *http.Response, origin Origin) *HTTPFailure {
	failure := &HTTPFailure{Status: resp.StatusCode, origin: origin}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	value, err := decodeObject(data, "")
	if err == nil {
		if text, ok := value["error"].(string); ok && len(text) <= 1100 {
			failure.Text = strings.TrimSpace(strings.Map(func(r rune) rune {
				if r < 32 || r == 127 || (r >= 0x80 && r < 0xa0) {
					return -1
				}
				return r
			}, text))
		}
		if code, ok := value["code"].(string); ok && codePattern.MatchString(code) {
			failure.Code = code
		}
		if id, ok := value["session_id"].(string); ok && namePattern.MatchString(id) {
			failure.SessionID = id
		}
	}
	if n, err := strconv.ParseInt(resp.Header.Get("Retry-After"), 10, 64); err == nil && n > 0 {
		failure.retryAfter = n
	} else if n, ok := integer(value["interval"]); ok && n > 0 {
		failure.retryAfter = n
	}
	return failure
}

func isNetwork(err error) bool {
	var f *Failure
	return errors.As(err, &f) && f.network
}

func httpStatus(err error) int {
	if h, ok := errors.AsType[*HTTPFailure](err); ok {
		return h.Status
	}
	return 0
}

// Origin is a canonical service origin: lowercase scheme and host, and no
// default port.
type Origin struct {
	Scheme   string
	Hostname string
	Port     int
}

func (o Origin) String() string {
	host := o.Hostname
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if o.Port != 0 {
		host += ":" + strconv.Itoa(o.Port)
	}
	return o.Scheme + "://" + host
}

func (o Origin) port() int {
	switch {
	case o.Port != 0:
		return o.Port
	case o.Scheme == "https":
		return 443
	}
	return 80
}

// loopback reports whether the host is a loopback IP literal. A host name can
// resolve anywhere, so plain HTTP needs an address.
func (o Origin) loopback() bool {
	ip := net.ParseIP(o.Hostname)
	return ip != nil && ip.IsLoopback()
}

// parseOrigin accepts a bare http or https origin, with an optional "/" path.
func parseOrigin(raw string) (Origin, bool) {
	if strings.ContainsAny(raw, "?#") {
		return Origin{}, false
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Opaque != "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawPath != "" {
		return Origin{}, false
	}
	o := Origin{Scheme: u.Scheme, Hostname: strings.ToLower(u.Hostname())}
	if o.Hostname == "" || strings.Contains(o.Hostname, "%") {
		return Origin{}, false
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return Origin{}, false
		}
		o.Port = n
	}
	if o.Port == (Origin{Scheme: o.Scheme}).port() {
		o.Port = 0
	}
	return o, true
}

// httpClient follows no redirect, keeps no cookies and asks for no
// compression, so that lengths and digests are exact.
func (e *env) httpClient(proxy func(*http.Request) (*url.URL, error), keepAlive bool) *http.Client {
	dial := e.dial
	if dial == nil {
		dial = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                  proxy,
			DialContext:            dial,
			TLSClientConfig:        &tls.Config{RootCAs: e.rootCAs, MinVersion: tls.VersionTLS12},
			TLSHandshakeTimeout:    30 * time.Second,
			DisableCompression:     true,
			DisableKeepAlives:      !keepAlive,
			MaxIdleConnsPerHost:    4,
			MaxResponseHeaderBytes: 64 << 10,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// stall cancels a context when a stream makes no progress for d.
type stall struct {
	timer *time.Timer
	d     time.Duration
}

func withStall(parent context.Context, d time.Duration) (context.Context, *stall, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	s := &stall{timer: time.AfterFunc(d, cancel), d: d}
	return ctx, s, func() { s.timer.Stop(); cancel() }
}

type stallReader struct {
	r io.Reader
	s *stall
}

func (r stallReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		r.s.timer.Reset(r.s.d)
	}
	return n, err
}

var (
	errOverLimit = errors.New("over limit")
	errRead      = errors.New("read")
	errWrite     = errors.New("write")
)

// copyBounded copies at most limit bytes and names the side that failed.
func copyBounded(dst io.Writer, src io.Reader, limit int64) (int64, error) {
	buf := make([]byte, 256<<10)
	var total int64
	for {
		n, err := src.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > limit {
				return total, errOverLimit
			}
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return total, errWrite
			}
		}
		if err == io.EOF {
			return total, nil
		}
		if err != nil {
			return total, errRead
		}
	}
}

// credential supplies the bearer token of one request.
type credential interface {
	token(ctx context.Context) (string, error)
	// invalidate drops a cached token. It reports whether one retry after a
	// 401 can help.
	invalidate() bool
}

type staticToken string

func (t staticToken) token(context.Context) (string, error) {
	return string(t), nil
}

func (staticToken) invalidate() bool {
	return false
}

// api sends requests to one origin. The token goes to that origin only.
type api struct {
	origin Origin
	cred   credential // nil: no Authorization header
	// login marks the stored GitHub login: a 401 means that it expired or
	// was revoked.
	login  bool
	client *http.Client
	env    *env
	// budget is the time after the first failure of a call in which the
	// client starts new tries; 0 means no retry.
	budget time.Duration
	// notice prints one line for each wait before a new try, or is nil.
	notice func(line string)
}

// within is a copy of a with another retry budget.
func (a *api) within(budget time.Duration) *api {
	b := *a
	b.budget = budget
	return &b
}

// The backoff between tries: 2, 4, 8, 16, 30, 30, ... seconds. Each wait
// gets a random change of plus or minus 20 percent.
var backoff = []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second}

// retrying runs try until it succeeds, fails in a way that a new try cannot
// change, or the budget ends. It retries a network error and the statuses
// of transientStatus; HTTP 500 one time only. The wait is the longer of the
// backoff and a Retry-After of 1 to 60 seconds, with the random change, and
// at most the budget that is left.
func (a *api) retrying(ctx context.Context, try func(context.Context) error) error {
	var first time.Time
	served500 := false
	for failures := 0; ; failures++ {
		err := try(ctx)
		if err == nil || !transient(err) || ctx.Err() != nil || a.env == nil {
			return err
		}
		var h *HTTPFailure
		isHTTP := errors.As(err, &h)
		if isHTTP && h.Status == http.StatusInternalServerError {
			if served500 {
				return err
			}
			served500 = true
		}
		now := a.env.now()
		if first.IsZero() {
			first = now
		}
		left := a.budget - now.Sub(first)
		if left <= 0 {
			return err
		}
		// A Retry-After never shortens the backoff: a service that answers
		// "1" under load must not make its clients come back faster.
		wait := backoff[min(failures, len(backoff)-1)]
		if isHTTP && h.retryAfter > 0 {
			wait = max(wait, time.Duration(clampInterval(h.retryAfter))*time.Second)
		}
		wait = min(time.Duration(float64(wait)*(0.8+0.4*a.env.random())), left)
		if a.notice != nil {
			reason := "service unavailable (network error)"
			if isHTTP {
				reason = "service unavailable (HTTP " + strconv.Itoa(h.Status) + ")"
			}
			a.notice(reason + "; retry in " + strconv.FormatInt(int64(max(1, (wait+time.Second/2)/time.Second)), 10) + " s")
		}
		if err := a.env.sleep(ctx, wait); err != nil {
			return err
		}
	}
}

// open sends one request and returns a 2xx response whose declared length is
// within limit. With workload identity, a 401 refreshes the token once. It
// does not retry.
func (a *api) open(ctx context.Context, method, path string, body []byte, limit int64) (*http.Response, error) {
	return a.openKind(ctx, method, path, body, "application/json", limit)
}

// openKind is open for a body of media type kind.
func (a *api) openKind(ctx context.Context, method, path string, body []byte, kind string, limit int64) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		var reader io.Reader
		if body != nil {
			// A bytes.Reader sets Content-Length; the service refuses chunked bodies.
			reader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, a.origin.String()+path, reader)
		if err != nil {
			return nil, fail("invalid request")
		}
		req.Header.Set("User-Agent", userAgent)
		if body != nil {
			req.Header.Set("Content-Type", kind)
		}
		if a.cred != nil {
			token, err := a.cred.token(ctx)
			if err != nil {
				return nil, err
			}
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := a.client.Do(req)
		if err != nil {
			return nil, unavailable()
		}
		if resp.StatusCode == http.StatusUnauthorized && a.cred != nil {
			if a.login {
				resp.Body.Close()
				return nil, loginRejected(a.origin)
			}
			if attempt == 0 && a.cred.invalidate() {
				resp.Body.Close()
				continue
			}
		}
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			failure := readFailure(resp, a.origin)
			resp.Body.Close()
			return nil, failure
		}
		if resp.ContentLength > limit {
			resp.Body.Close()
			return nil, invalidReply("controller response has an invalid length")
		}
		return resp, nil
	}
}

// exchange sends one request with a body of media type kind and returns the
// status and the bounded reply. It does not retry.
func (a *api) exchange(ctx context.Context, method, path string, body []byte, kind string) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, jsonTimeout)
	defer cancel()
	resp, err := a.openKind(ctx, method, path, body, kind, maxJSON)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	var reply bytes.Buffer
	n, err := copyBounded(&reply, resp.Body, maxJSON)
	switch {
	case err == errOverLimit:
		return 0, nil, invalidReply("controller response exceeds bound")
	case err != nil:
		return 0, nil, unavailable()
	case resp.ContentLength >= 0 && n != resp.ContentLength:
		return 0, nil, unavailable()
	}
	return resp.StatusCode, reply.Bytes(), nil
}

func encodeBody(value any) ([]byte, error) {
	if value == nil {
		return nil, nil
	}
	body, err := canonical(value)
	if err != nil {
		return nil, fail("invalid request")
	}
	return body, nil
}

// callStatus sends one JSON request with retry and returns the status and
// the bounded JSON reply. A retry sends the same bytes.
func (a *api) callStatus(ctx context.Context, method, path string, value any) (int, []byte, error) {
	body, err := encodeBody(value)
	if err != nil {
		return 0, nil, err
	}
	var status int
	var reply []byte
	err = a.retrying(ctx, func(ctx context.Context) error {
		status, reply, err = a.exchange(ctx, method, path, body, "application/json")
		return err
	})
	return status, reply, err
}

// call sends one JSON request with retry and returns the bounded JSON reply.
func (a *api) call(ctx context.Context, method, path string, value any) ([]byte, error) {
	_, reply, err := a.callStatus(ctx, method, path, value)
	return reply, err
}

// callOnce is call with one try.
func (a *api) callOnce(ctx context.Context, method, path string, value any) ([]byte, error) {
	body, err := encodeBody(value)
	if err != nil {
		return nil, err
	}
	_, reply, err := a.exchange(ctx, method, path, body, "application/json")
	return reply, err
}

// post sends a body of media type kind with retry, as the multipart submit.
func (a *api) post(ctx context.Context, path string, body []byte, kind string) ([]byte, error) {
	var reply []byte
	err := a.retrying(ctx, func(ctx context.Context) error {
		var err error
		_, reply, err = a.exchange(ctx, "POST", path, body, kind)
		return err
	})
	return reply, err
}

// fetch streams one bounded reply. It retries only before the first byte of
// the reply; a stream that breaks in the middle is a failure. sink is
// called only after a 2xx status, so a failed request creates no output.
func (a *api) fetch(ctx context.Context, method, path string, body []byte, limit int64, sink func() (io.Writer, error)) (int64, error) {
	ctx, s, stop := withStall(ctx, streamStall)
	defer stop()
	var resp *http.Response
	err := a.retrying(ctx, func(ctx context.Context) error {
		var err error
		resp, err = a.open(ctx, method, path, body, limit)
		return err
	})
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	s.timer.Reset(s.d)
	w, err := sink()
	if err != nil {
		return 0, err
	}
	n, err := copyBounded(w, stallReader{resp.Body, s}, limit)
	switch err {
	case errOverLimit:
		return n, invalidReply("controller response exceeds bound")
	case errRead:
		return n, failWith(exitUnavailable, "the reply stream broke")
	case errWrite:
		return n, fail("cannot write output")
	}
	if resp.ContentLength >= 0 && n != resp.ContentLength {
		return n, failWith(exitUnavailable, "the reply stream broke")
	}
	return n, nil
}
