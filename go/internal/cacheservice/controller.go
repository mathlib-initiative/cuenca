package cacheservice

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/controller"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
)

// Controller is the cache service's view of the controller's publisher
// routes. Tests replace it with a fake.
type Controller interface {
	// Finalizations lists the pending cache finalizations.
	Finalizations(ctx context.Context, after uint64) (controller.CachePage, error)
	// Evidence reads one evidence file ("result", "outputs", "profile").
	Evidence(ctx context.Context, request, kind string, limit int64) ([]byte, error)
	// Ack acknowledges a finalization.
	Ack(ctx context.Context, request string, ack controller.CacheAck) error
	// Record reads a request record; ErrRequestGone when it no longer exists.
	Record(ctx context.Context, request string) (controller.Record, error)
	// Uploads lists running native-cache attempts (early upload authority).
	Uploads(ctx context.Context) ([]controller.CacheUpload, error)
	// BuildRecordUploads lists the build records to copy to the bucket.
	BuildRecordUploads(ctx context.Context) ([]controller.BuildRecordUpload, error)
	// AckBuildRecord confirms the copy of the build record with this digest.
	AckBuildRecord(ctx context.Context, request, digest string) error
	// ReportStatus sends the service's status for the controller's status.
	ReportStatus(ctx context.Context, status Status) error
}

// ErrRequestGone: the controller no longer has the request.
var ErrRequestGone = errors.New("the controller has no such request")

// ControllerClient calls the controller's private API with mutual TLS. The
// controller gives the cache service's certificate the role cache, the
// publisher principal.
type ControllerClient struct {
	url    string
	client *http.Client
}

// NewControllerClient makes the client. The cache service presents
// identity, its own key and certificate. A controller certificate that is
// not valid makes each call fail (servicetls.CallerConfig).
func NewControllerClient(identity tls.Certificate, e Endpoint) *ControllerClient {
	return &ControllerClient{url: strings.TrimSuffix(e.URL, "/"), client: &http.Client{
		Transport: &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
			TLSClientConfig: servicetls.CallerConfig(identity, servicetls.ServiceController, e.URL, []byte(e.Certificate)), TLSHandshakeTimeout: 10 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second, MaxIdleConnsPerHost: 2},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (c *ControllerClient) do(ctx context.Context, method, path string, body any, limit int64) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(data)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, method, c.url+path, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := c.client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("controller unreachable")
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return nil, ErrRequestGone
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("controller answered HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("controller answer incomplete")
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("controller answer exceeds its bound")
	}
	if response.ContentLength >= 0 && int64(len(data)) != response.ContentLength {
		return nil, fmt.Errorf("controller answer length differs")
	}
	return data, nil
}

func (c *ControllerClient) Finalizations(ctx context.Context, after uint64) (controller.CachePage, error) {
	path := fmt.Sprintf("/v1/cache-finalizations?after=%d", after)
	data, err := c.do(ctx, http.MethodGet, path, nil, controller.CachePageBytes)
	if err != nil {
		return controller.CachePage{}, err
	}
	var page controller.CachePage
	if err := json.Unmarshal(data, &page); err != nil || page.Jobs == nil || len(page.Jobs) > controller.CachePageJobs ||
		page.Next != 0 && (page.Next <= after || len(page.Jobs) == 0) {
		return controller.CachePage{}, fmt.Errorf("invalid finalization page")
	}
	return page, nil
}

func (c *ControllerClient) Evidence(ctx context.Context, request, kind string, limit int64) ([]byte, error) {
	return c.do(ctx, http.MethodGet, "/v1/requests/"+request+"/cache/"+kind, nil, limit)
}

func (c *ControllerClient) Ack(ctx context.Context, request string, ack controller.CacheAck) error {
	_, err := c.do(ctx, http.MethodPost, "/v1/requests/"+request+"/cache/ack", ack, 1<<20)
	return err
}

func (c *ControllerClient) ReportStatus(ctx context.Context, status Status) error {
	_, err := c.do(ctx, http.MethodPost, "/v1/cache-status", status, 1<<16)
	return err
}

func (c *ControllerClient) Record(ctx context.Context, request string) (controller.Record, error) {
	data, err := c.do(ctx, http.MethodGet, "/v1/requests/"+request, nil, 1<<20)
	if err != nil {
		return controller.Record{}, err
	}
	var record controller.Record
	if err := json.Unmarshal(data, &record); err != nil {
		return controller.Record{}, fmt.Errorf("invalid controller record")
	}
	return record, nil
}

func (c *ControllerClient) Uploads(ctx context.Context) ([]controller.CacheUpload, error) {
	data, err := c.do(ctx, http.MethodGet, "/v1/cache-uploads", nil, 1<<20)
	if err != nil {
		return nil, err
	}
	var uploads []controller.CacheUpload
	if err := json.Unmarshal(data, &uploads); err != nil || len(uploads) > controller.MaxCacheUploads {
		return nil, fmt.Errorf("invalid upload authority list")
	}
	return uploads, nil
}
