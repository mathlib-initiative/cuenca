package hostservice

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/diaglog"
	"github.com/mathlib-initiative/cuenca/go/internal/hostexec"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

// StatusError is an answer of the host that refuses a request.
type StatusError struct {
	Code int
	Text string
}

func (e *StatusError) Error() string { return fmt.Sprintf("host HTTP %d: %s", e.Code, e.Text) }

// Remote reports whether err comes from a call to a host: the host was not
// reached, or it refused or failed the request. The host answers most errors
// of its own with the same status, a full disk like a wrong request, so the
// caller cannot tell them apart; the same request can pass on another host.
func Remote(err error) bool {
	var status *StatusError
	var transport *url.Error
	return errors.As(err, &status) || errors.As(err, &transport)
}

// Endpoint is the URL of a host service and its certificate (PEM). The
// caller trusts only this certificate (servicetls.CallerConfig).
type Endpoint struct {
	// PeerSince and TracksTopology are stable topology metadata from the
	// head's peers file. Neither changes the TLS identity of the host.
	PeerSince      int64  `json:"peer_since,omitempty"`
	TracksTopology bool   `json:"tracks_topology,omitempty"`
	URL            string `json:"url"`
	Certificate    string `json:"certificate"`
}

// Client calls one host service with mutual TLS.
type Client struct {
	url  string
	http *http.Client
	// streams carries the long requests (build logs and runtime logs of
	// attempts), which have no fixed time limit; the
	// caller's context bounds them.
	streams *http.Client
}

// NewClient makes a client of the host service of an endpoint. The caller
// presents identity, its own key and certificate. A host whose certificate
// is not valid is unavailable (servicetls.CallerConfig).
func NewClient(identity tls.Certificate, e Endpoint) (*Client, error) {
	u, err := url.Parse(e.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" && u.Path != "/" {
		return nil, fmt.Errorf("host URL must be an HTTPS origin")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy, transport.ForceAttemptHTTP2 = nil, false
	transport.TLSClientConfig = servicetls.CallerConfig(identity, servicetls.ServiceHost, e.URL, []byte(e.Certificate))
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{url: strings.TrimRight(e.URL, "/"), http: &http.Client{Transport: transport, Timeout: 5 * time.Minute, CheckRedirect: noRedirect},
		streams: &http.Client{Transport: transport, CheckRedirect: noRedirect}}, nil
}

// maxAnswerBytes bounds an answer of the host. maxAttemptAnswerBytes bounds an
// answer about an attempt, which carries the build's result.json of up to
// attempt.MaxResultBytes. The host's JSON encoder writes '<', '>' and '&' as
// six bytes each, so the answer can be six times as long.
const (
	maxAnswerBytes        = 256 << 10
	maxAttemptAnswerBytes = 6*attempt.MaxResultBytes + maxAnswerBytes
)

func (c *Client) call(ctx context.Context, method, path string, input, output any) error {
	return c.callLimit(ctx, method, path, input, output, maxAnswerBytes)
}

func (c *Client) callLimit(ctx context.Context, method, path string, input, output any, limit int64) error {
	var body io.Reader
	if input != nil {
		b, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	resp, err := c.request(ctx, method, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return buildcontext.Decode(io.LimitReader(resp.Body, limit), output)
}

func (c *Client) request(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	return c.send(c.http, ctx, method, path, body)
}

func (c *Client) stream(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	return c.send(c.streams, ctx, method, path, body)
}

func (c *Client) send(client *http.Client, ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	r, err := http.NewRequestWithContext(ctx, method, c.url+path, body)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(r)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var err error = &StatusError{Code: resp.StatusCode, Text: strings.TrimSpace(string(b))}
		if resp.StatusCode == http.StatusNotFound {
			// Callers test for os.ErrNotExist; the host's text says what is missing.
			return nil, fmt.Errorf("%w: %w", os.ErrNotExist, err)
		}
		return nil, err
	}
	return resp, nil
}

func (c *Client) Info(ctx context.Context) (v Info, err error) {
	err = c.call(ctx, "GET", "/v1/info", nil, &v)
	return
}

// HasSource reports whether the host holds the source object.
func (c *Client) HasSource(ctx context.Context, digest string) (bool, error) {
	r, err := c.request(ctx, "HEAD", "/v1/sources/"+url.PathEscape(digest), nil)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	r.Body.Close()
	return true, nil
}
func (c *Client) Upload(ctx context.Context, digest, path string) error {
	if !buildcontext.DigestValid(digest) {
		return fmt.Errorf("invalid digest")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	r, err := c.request(ctx, "PUT", "/v1/sources/"+digest, f)
	if err == nil {
		r.Body.Close()
	}
	return err
}
func (c *Client) Prepare(ctx context.Context, spec workspace.Spec) (v Prepared, err error) {
	// Source materialization and native restoration can both
	// take longer than a control call. The caller's context and host limit bound
	// preparation; the response keeps the normal bounded JSON contract.
	var data []byte
	data, err = json.Marshal(spec)
	if err != nil {
		return
	}
	var response *http.Response
	response, err = c.stream(ctx, "POST", "/v1/workspaces", bytes.NewReader(data))
	if err != nil {
		return
	}
	defer response.Body.Close()
	err = buildcontext.Decode(io.LimitReader(response.Body, maxAnswerBytes), &v)
	return
}
func (c *Client) Inspect(ctx context.Context, handle string) (v workspace.Record, err error) {
	err = c.call(ctx, "GET", "/v1/workspaces/"+url.PathEscape(handle), nil, &v)
	return
}
func (c *Client) Release(ctx context.Context, handle string) (v workspace.Record, err error) {
	err = c.call(ctx, "DELETE", "/v1/workspaces/"+url.PathEscape(handle), nil, &v)
	return
}

// Start starts the worker of a prepared workspace. token is the build's
// runtime capability; the host passes it to the worker's environment only.
func (c *Client) Start(ctx context.Context, spec hostexec.Spec, token string) (v hostexec.Status, err error) {
	err = c.call(ctx, "POST", "/v1/workers", hostexec.StartRequest{Spec: spec, BuildToken: token}, &v)
	return
}
func (c *Client) Renew(ctx context.Context, handle string) (v hostexec.Status, err error) {
	err = c.call(ctx, "POST", "/v1/workers/"+url.PathEscape(handle)+"/renew", nil, &v)
	return
}
func (c *Client) Stop(ctx context.Context, handle string) (v hostexec.Status, err error) {
	err = c.call(ctx, "DELETE", "/v1/workers/"+url.PathEscape(handle), nil, &v)
	return
}
func (c *Client) Status(ctx context.Context) (v Status, err error) {
	err = c.call(ctx, "GET", "/v1/status", nil, &v)
	return
}
func (c *Client) Log(ctx context.Context, handle string, out io.Writer) error {
	r, err := c.request(ctx, "GET", "/v1/workers/"+url.PathEscape(handle)+"/log", nil)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	_, err = io.Copy(out, io.LimitReader(r.Body, 16<<20))
	return err
}

// StartAttempt asks the host to run an attempt as its head. The source
// object must be on the host (Upload). A second call with the same content
// changes nothing.
// PutUpdate gives the host the update pin of its configuration.
func (c *Client) PutUpdate(ctx context.Context, pin UpdatePin) (v Info, err error) {
	err = c.call(ctx, "PUT", "/v1/update", pin, &v)
	return
}

func (c *Client) StartAttempt(ctx context.Context, spec attempt.Spec) (v attempt.Status, err error) {
	err = c.callLimit(ctx, "PUT", "/v1/attempts/"+url.PathEscape(spec.Name), spec, &v, maxAttemptAnswerBytes)
	return
}
func (c *Client) Attempt(ctx context.Context, name string) (v attempt.Status, err error) {
	err = c.callLimit(ctx, "GET", "/v1/attempts/"+url.PathEscape(name), nil, &v, maxAttemptAnswerBytes)
	return
}
func (c *Client) CancelAttempt(ctx context.Context, name string) (v attempt.Status, err error) {
	err = c.callLimit(ctx, "POST", "/v1/attempts/"+url.PathEscape(name)+"/cancel", nil, &v, maxAttemptAnswerBytes)
	return
}

// AttemptLog copies the build log of an attempt. The caller's context
// bounds the copy.

func (c *Client) AttemptLog(ctx context.Context, name string, out io.Writer) error {
	return c.attemptLog(ctx, name, "", out)
}

// AttemptLogView retains final diagnostics when a log exceeds the controller's
// storage budget. AttemptLog remains the complete raw stream.
func (c *Client) AttemptLogView(ctx context.Context, name string, out io.Writer) error {
	return c.attemptLog(ctx, name, "?view=bounded", out)
}

func (c *Client) attemptLog(ctx context.Context, name, query string, out io.Writer) error {
	_, err := c.AttemptLogStored(ctx, name, query, out)
	return err
}

// The headers of a build log answer.
const (
	// LogSegmentsHeader places a whole view in the written stream
	// (diaglog.Segments).
	LogSegmentsHeader = "Cuenca-Log-Segments"
	// LogStartHeader is the stream position of a range's first byte, and
	// LogTotalHeader the length of the stream so far.
	LogStartHeader = "Cuenca-Log-Start"
	LogTotalHeader = "Cuenca-Log-Total"
)

// MaxLogRange bounds one range of a followed build log.
const MaxLogRange = 1 << 20

// AttemptLogStored copies a view of the build log (query "" or
// "?view=bounded") with its segments, which are nil when the view is a cut
// unmanaged log.
func (c *Client) AttemptLogStored(ctx context.Context, name, query string, out io.Writer) (diaglog.Segments, error) {
	r, err := c.stream(ctx, "GET", "/v1/attempts/"+url.PathEscape(name)+"/log"+query, nil)
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()
	var segs diaglog.Segments
	if text, ok := r.Header[LogSegmentsHeader]; ok && len(text) == 1 {
		if segs, err = diaglog.ParseSegments(text[0]); err != nil {
			return nil, err
		}
	}
	_, err = io.Copy(out, r.Body)
	return segs, err
}

// AttemptLogRange opens the build log's stream from position from: at most
// MaxLogRange bytes, which start at stream position start, of a stream of
// total bytes so far. start is after from when rotation overwrote the bytes
// between them. The caller closes the body.
func (c *Client) AttemptLogRange(ctx context.Context, name string, from int64) (body io.ReadCloser, start, total int64, err error) {
	r, err := c.stream(ctx, "GET", "/v1/attempts/"+url.PathEscape(name)+"/log?from="+strconv.FormatInt(from, 10), nil)
	if err != nil {
		return nil, 0, 0, err
	}
	start, errS := strconv.ParseInt(r.Header.Get(LogStartHeader), 10, 64)
	total, errT := strconv.ParseInt(r.Header.Get(LogTotalHeader), 10, 64)
	if errS != nil || errT != nil || start < from {
		r.Body.Close()
		return nil, 0, 0, fmt.Errorf("host log range lacks its position")
	}
	return r.Body, start, total, nil
}

// AttemptRuntimeLogs copies the runtime logs of an ended attempt, as a
// tar stream. A stream that the host cut short gives an error.
func (c *Client) AttemptRuntimeLogs(ctx context.Context, name string, out io.Writer) error {
	r, err := c.stream(ctx, "GET", "/v1/attempts/"+url.PathEscape(name)+"/runtime-logs", nil)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	_, err = io.Copy(out, r.Body)
	return err
}

// ReleaseAttempt frees what the build of this name left on the host. With
// seal, the host first seals the head workspace as a template; a seal that
// fails does not fail the release.
// With seal, the answer is the outcome of the seal.
func (c *Client) ReleaseAttempt(ctx context.Context, name string, seal bool) (outcome SealOutcome, err error) {
	if seal {
		err = c.call(ctx, "DELETE", "/v1/attempts/"+url.PathEscape(name)+"?seal=1", nil, &outcome)
		if errors.Is(err, io.EOF) {
			// A host that answers without a body released without a seal.
			return SealOutcome{}, nil
		}
		return outcome, err
	}
	r, err := c.request(ctx, "DELETE", "/v1/attempts/"+url.PathEscape(name), nil)
	if err == nil {
		r.Body.Close()
	}
	return outcome, err
}

// DeleteSession removes what a build session keeps on the host: its
// templates and its live workspace.
func (c *Client) DeleteSession(ctx context.Context, id string) error {
	r, err := c.request(ctx, "DELETE", "/v1/sessions/"+url.PathEscape(id), nil)
	if err == nil {
		r.Body.Close()
	}
	return err
}

// AttemptCacheFile copies exact bounded native cache evidence of an ended attempt.
func (c *Client) AttemptCacheFile(ctx context.Context, name, kind string, out io.Writer) error {
	if kind != "outputs" && kind != "profile" {
		return fmt.Errorf("invalid native cache evidence kind")
	}
	r, err := c.stream(ctx, "GET", "/v1/attempts/"+url.PathEscape(name)+"/cache/"+kind, nil)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	_, err = io.Copy(out, r.Body)
	return err
}
