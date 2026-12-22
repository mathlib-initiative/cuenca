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

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/cacheoutbox"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
)

// Hosts is the cache service's view of the enrolled host APIs, on each host's
// cache outbox routes (role cache). Tests replace it with a fake.
type Hosts interface {
	// Locate reports which outbox archives (<hash>.ltar) a host holds.
	Locate(ctx context.Context, host, key string, items map[string]LocateItem) (map[string]bool, error)
	// Upload sends granted archives from a host's outbox (store false) or
	// from the head's shared artifact store (store true).
	Upload(ctx context.Context, host, key string, store bool, grants map[string]cacheoutbox.Grant) (map[string]cacheoutbox.Acknowledgment, error)
	// Describe hashes artifacts of the head's store; with an attempt, also
	// hinted archives in that running attempt's private upper.
	Describe(ctx context.Context, host, key, attempt string, names []string) (map[string]*cacheoutbox.Descriptor, error)
	// Hints reads a running attempt's pack hints after offset.
	Hints(ctx context.Context, host, key, attempt string, offset int64) (cacheoutbox.HintAnswer, error)
	// Cleanup releases one acknowledged build's outbox copies.
	Cleanup(ctx context.Context, host, key, build string, item CleanupItem) (json.RawMessage, error)
}

// LocateItem is the expected size and SHA-256 of an outbox archive.
type LocateItem struct {
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// CleanupItem binds one build's outbox release to its publication.
type CleanupItem struct {
	AuthoritySHA256 string `json:"authority_sha256"`
	AckSHA256       string `json:"ack_sha256"`
	InstanceID      string `json:"instance_id"`
}

// ErrBusy: the host is busy or in root maintenance; ask again later.
var ErrBusy = errors.New("host operation busy")

// ErrUnreachable: no answer reached the caller (dial, transport or read
// failure). An HTTP answer, including a refusal, is not this.
var ErrUnreachable = errors.New("host unreachable")

// HostClient calls the cache outbox routes of the hosts over the private
// network, with mutual TLS.
type HostClient struct {
	hosts map[string]hostEndpoint
}

// hostEndpoint is one host: its URL and a client that trusts only its
// certificate.
type hostEndpoint struct {
	url    string
	client *http.Client
}

// NewHostClient makes a client for each host. The cache service presents
// identity, its own key and certificate. A host whose certificate is not
// valid is unavailable (servicetls.CallerConfig).
func NewHostClient(identity tls.Certificate, hosts map[string]Host) *HostClient {
	c := &HostClient{hosts: map[string]hostEndpoint{}}
	for name, h := range hosts {
		c.hosts[name] = hostEndpoint{url: strings.TrimSuffix(h.URL, "/"), client: &http.Client{
			Transport: &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
				TLSClientConfig: servicetls.CallerConfig(identity, servicetls.ServiceHost, name, []byte(h.Certificate)), TLSHandshakeTimeout: 10 * time.Second,
				ResponseHeaderTimeout: 200 * time.Second, MaxIdleConnsPerHost: 2, IdleConnTimeout: time.Minute},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}}
	}
	return c
}

func (c *HostClient) call(ctx context.Context, host, key, path, operation string, items any, out any, timeout time.Duration) error {
	endpoint, ok := c.hosts[host]
	if !ok {
		return fmt.Errorf("host %s is not enrolled", host)
	}
	if !buildcontext.CacheKeyValid(key) {
		return fmt.Errorf("host request has no valid cache key")
	}
	body, err := json.Marshal(map[string]any{"operation": operation, "cache_key": key, "items": items})
	if err != nil || len(body) > cacheoutbox.RequestLimit {
		return fmt.Errorf("host request exceeds its bound")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.url+path+operation, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := endpoint.client.Do(request)
	if err != nil {
		return fmt.Errorf("%w: %s", ErrUnreachable, host)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, cacheoutbox.RequestLimit+1))
	if err != nil {
		return fmt.Errorf("%w: %s", ErrUnreachable, host)
	}
	if len(data) > cacheoutbox.RequestLimit {
		return fmt.Errorf("host %s answer exceeds its bound", host)
	}
	if response.StatusCode == http.StatusServiceUnavailable {
		return fmt.Errorf("%w: %s", ErrBusy, host)
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("host %s refused %s with HTTP %d", host, operation, response.StatusCode)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("host %s answer is invalid", host)
	}
	return nil
}

// The host bounds each operation at 180 s; the client waits slightly longer.
const hostTimeout = 190 * time.Second

func (c *HostClient) Locate(ctx context.Context, host, key string, items map[string]LocateItem) (map[string]bool, error) {
	var out map[string]bool
	if err := c.call(ctx, host, key, "/v1/cache-outbox/", cacheoutbox.Locate, items, &out, hostTimeout); err != nil {
		return nil, err
	}
	if len(out) != len(items) {
		return nil, fmt.Errorf("host %s locate answer differs", host)
	}
	for name := range items {
		if _, ok := out[name]; !ok {
			return nil, fmt.Errorf("host %s locate answer differs", host)
		}
	}
	return out, nil
}

func (c *HostClient) Upload(ctx context.Context, host, key string, store bool, grants map[string]cacheoutbox.Grant) (map[string]cacheoutbox.Acknowledgment, error) {
	items := map[string]any{}
	for name, g := range grants {
		items[name] = map[string]any{"grant": g}
	}
	path := "/v1/cache-outbox/"
	if store {
		path = "/v1/cache-store/"
	}
	var out map[string]cacheoutbox.Acknowledgment
	if err := c.call(ctx, host, key, path, cacheoutbox.Upload, items, &out, hostTimeout); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *HostClient) Describe(ctx context.Context, host, key, attempt string, names []string) (map[string]*cacheoutbox.Descriptor, error) {
	items := map[string]any{}
	for _, name := range names {
		if attempt != "" {
			items[name] = map[string]string{"attempt": attempt}
		} else {
			items[name] = map[string]string{}
		}
	}
	var out map[string]*cacheoutbox.Descriptor
	if err := c.call(ctx, host, key, "/v1/cache-store/", cacheoutbox.Describe, items, &out, hostTimeout); err != nil {
		return nil, err
	}
	for name := range out {
		if _, ok := items[name]; !ok {
			return nil, fmt.Errorf("host %s describe answer differs", host)
		}
	}
	return out, nil
}

func (c *HostClient) Hints(ctx context.Context, host, key, attempt string, offset int64) (cacheoutbox.HintAnswer, error) {
	var out map[string]cacheoutbox.HintAnswer
	items := map[string]any{attempt: map[string]int64{"offset": offset}}
	if err := c.call(ctx, host, key, "/v1/cache-store/", cacheoutbox.Hints, items, &out, 30*time.Second); err != nil {
		return cacheoutbox.HintAnswer{}, err
	}
	answer, ok := out[attempt]
	if !ok || len(out) != 1 || answer.Offset < offset {
		return cacheoutbox.HintAnswer{}, fmt.Errorf("host %s hint answer differs", host)
	}
	return answer, nil
}

func (c *HostClient) Cleanup(ctx context.Context, host, key, build string, item CleanupItem) (json.RawMessage, error) {
	var out json.RawMessage
	if err := c.call(ctx, host, key, "/v1/cache-outbox/", cacheoutbox.Cleanup, map[string]any{build: item}, &out, 40*time.Second); err != nil {
		return nil, err
	}
	return out, nil
}
