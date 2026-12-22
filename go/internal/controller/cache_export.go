package controller

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/identity"
	"github.com/mathlib-initiative/cuenca/go/internal/retrymap"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
)

// CacheUpload names a running native-cache attempt whose finished outbox
// archives the cache service may upload before its finalization. It is
// publication authority only for object uploads: maps, profiles and
// acknowledgments still wait for the finalization.
type CacheUpload struct {
	RequestID       string   `json:"request_id"`
	Project         string   `json:"project"`
	Toolchain       string   `json:"toolchain"`
	Attempt         string   `json:"attempt"`
	Machine         string   `json:"machine"`
	Workers         []string `json:"workers"`
	ToolchainSHA256 string   `json:"toolchain_sha256"`
	CacheKey        string   `json:"cache_key"`
	// SourceSHA256 and CleanProject bind the rows that the cache service
	// keeps for a retry of the request (retrymap); a clean build keeps none.
	SourceSHA256 string `json:"source_sha256,omitempty"`
	CleanProject bool   `json:"clean_project,omitempty"`
}

// MaxCacheUploads bounds one answer of CacheUploads.
const MaxCacheUploads = 64

// CacheUploads lists the running native-cache attempts of the publisher's
// projects: the active authority for early uploads.
func (c *Controller) CacheUploads(p Principal) ([]CacheUpload, error) {
	if !p.CachePublisher {
		return nil, ErrForbidden
	}
	active, _, err := c.store.Active()
	if err != nil {
		return nil, err
	}
	out := []CacheUpload{}
	for _, r := range active {
		a := r.Current()
		if r.State != StateRunning || r.CancelRequested || r.Cache != nil || a == nil || !a.Publish ||
			!p.allows(p.Projects, r.Request.Project) {
			continue
		}
		out = append(out, CacheUpload{RequestID: r.Request.RequestID, Project: r.Request.Project, Toolchain: r.Toolchain,
			Attempt: a.Name, Machine: a.Machine, Workers: append([]string{}, a.Workers...), CacheKey: a.CacheKey, ToolchainSHA256: a.ToolchainSHA256,
			SourceSHA256: r.SourceSHA256, CleanProject: r.Request.CleanProject})
		if len(out) == MaxCacheUploads {
			break
		}
	}
	return out, nil
}

// CacheExports is the controller's client of the cache service's export API.
// Each call names the published attempt, its request and the accepted map
// digest of the controller's record; the cache service refuses another one.
type CacheExports interface {
	Metadata(ctx context.Context, attempt, request, accepted string) (json.RawMessage, error)
	Map(ctx context.Context, attempt, request, accepted string, w io.Writer) error
	Reads(ctx context.Context, attempt, request, accepted string, artifacts []string) (json.RawMessage, error)
}

// RetryMaps is the part of the export client that fetches the private retry
// map of an interrupted attempt (retrymap). The controller asks only at the
// placement of an infrastructure retry of a trusted publishing request; the
// cache service answers os.ErrNotExist when it keeps nothing for b.
type RetryMaps interface {
	RetryMap(ctx context.Context, b retrymap.Binding) ([]byte, error)
}

// SetCacheExports enables client cache exports through the cache service.
// Call it before the API serves.
func (c *Controller) SetCacheExports(e CacheExports) { c.exports = e }

// MaxExportReads bounds the artifacts of one read grant batch.
const MaxExportReads = 16

// CacheExport answers one client cache export operation ("metadata", "map"
// or "read") for a request of the caller whose cache publication completed.
// The cache service checks the published journal against the record's
// attempt and accepted map digest.
func (c *Controller) CacheExport(ctx context.Context, caller identity.Caller, name, operation string, artifacts []string, w io.Writer) error {
	if c.exports == nil {
		return os.ErrNotExist
	}
	record, err := c.Get(caller, name)
	if err != nil {
		return err
	}
	cache := record.Cache
	if cache == nil || cache.State != "published" || cache.Ack == nil || cache.Ack.AcceptedMapSHA256 == "" {
		return fmt.Errorf("%w: the request has no published cache", ErrUnavailable)
	}
	attempt, accepted := cache.Attempt, cache.Ack.AcceptedMapSHA256
	switch operation {
	case "metadata":
		data, err := c.exports.Metadata(ctx, attempt, name, accepted)
		if err != nil {
			return err
		}
		_, err = w.Write(data)
		return err
	case "map":
		return c.exports.Map(ctx, attempt, name, accepted, w)
	case "read":
		if len(artifacts) == 0 || len(artifacts) > MaxExportReads {
			return fmt.Errorf("%w: a read names 1-%d artifacts", ErrRefused, MaxExportReads)
		}
		data, err := c.exports.Reads(ctx, attempt, name, accepted, artifacts)
		if err != nil {
			return err
		}
		_, err = w.Write(data)
		return err
	}
	return os.ErrNotExist
}

// ErrUnavailable: the operation cannot be answered now (HTTP 503).
var ErrUnavailable = fmt.Errorf("unavailable")

// HTTPCacheExports calls the export API of the cache service on loopback,
// with mutual TLS and the controller's identity.
type HTTPCacheExports struct {
	url    string
	client *http.Client
}

// NewHTTPCacheExports checks the URL of the cache service. A certificate that
// is not valid makes each call fail (servicetls.CallerConfig). The controller
// presents identity, its own key and certificate.
func NewHTTPCacheExports(identity tls.Certificate, e CacheServiceFile) (*HTTPCacheExports, error) {
	u, err := url.Parse(e.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Port() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("the cache service URL must be https://host:port")
	}
	return &HTTPCacheExports{url: strings.TrimSuffix(e.URL, "/"), client: &http.Client{
		Transport: &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
			TLSClientConfig: servicetls.CallerConfig(identity, servicetls.ServiceCache, e.URL, []byte(e.Certificate)), TLSHandshakeTimeout: 10 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second, MaxIdleConnsPerHost: 4},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (h *HTTPCacheExports) do(ctx context.Context, method, attempt, suffix, request, accepted string, body []byte, w io.Writer, limit int64) error {
	query := url.Values{"request_id": {request}, "accepted_map_sha256": {accepted}}
	target := h.url + "/v1/publications/" + url.PathEscape(attempt) + suffix + "?" + query.Encode()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	response, err := h.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: the cache service is unreachable", ErrUnavailable)
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return os.ErrNotExist
	case http.StatusBadRequest:
		return fmt.Errorf("%w: the cache service refused the artifacts", ErrRefused)
	case http.StatusForbidden:
		return ErrForbidden
	default:
		return fmt.Errorf("%w: cache export answered HTTP %d", ErrUnavailable, response.StatusCode)
	}
	n, err := io.Copy(w, io.LimitReader(response.Body, limit+1))
	if err == nil && n > limit {
		err = fmt.Errorf("cache export answer exceeds its bound")
	}
	return err
}

func (h *HTTPCacheExports) Metadata(ctx context.Context, attempt, request, accepted string) (json.RawMessage, error) {
	var buf bytes.Buffer
	err := h.do(ctx, http.MethodGet, attempt, "", request, accepted, nil, &buf, 1<<16)
	return buf.Bytes(), err
}

func (h *HTTPCacheExports) Map(ctx context.Context, attempt, request, accepted string, w io.Writer) error {
	return h.do(ctx, http.MethodGet, attempt, "/map", request, accepted, nil, w, 128<<20)
}

// RetryMap reads the retry map of b.Attempt; the caller checks it
// (retrymap.Decode and the binding).
func (h *HTTPCacheExports) RetryMap(ctx context.Context, b retrymap.Binding) ([]byte, error) {
	query := url.Values{"request_id": {b.RequestID}, "project": {b.Project}, "cache_key": {b.CacheKey},
		"toolchain_sha256": {b.ToolchainSHA256}, "source_sha256": {b.SourceSHA256}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.url+"/v1/retries/"+url.PathEscape(b.Attempt)+"?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	response, err := h.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: the cache service is unreachable", ErrUnavailable)
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, os.ErrNotExist
	default:
		return nil, fmt.Errorf("%w: retry map answered HTTP %d", ErrUnavailable, response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, retrymap.MaxBytes+1))
	if err == nil && len(data) > retrymap.MaxBytes {
		err = fmt.Errorf("retry map exceeds its bound")
	}
	return data, err
}

func (h *HTTPCacheExports) Reads(ctx context.Context, attempt, request, accepted string, artifacts []string) (json.RawMessage, error) {
	body, err := json.Marshal(map[string][]string{"artifacts": artifacts})
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	err = h.do(ctx, http.MethodPost, attempt, "/read", request, accepted, body, &buf, 256<<10)
	return buf.Bytes(), err
}
