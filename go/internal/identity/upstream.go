package identity

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The only upstream hosts. Nothing in a reply or a token selects a URL.
const (
	loginHost   = "github.com"
	apiHost     = "api.github.com"
	actionsHost = "token.actions.githubusercontent.com"
)

// upstream makes bounded HTTPS exchanges with the fixed GitHub hosts. It
// follows no redirect and reads no proxy setting. Tests replace origins.
type upstream struct {
	client  *http.Client
	origins map[string]string
	limit   int64
}

func newUpstream(timeout time.Duration, limit int64) *upstream {
	transport := &http.Transport{
		Proxy:               nil,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: timeout,
		MaxIdleConns:        4,
		IdleConnTimeout:     30 * time.Second,
	}
	return &upstream{
		client: &http.Client{
			Timeout:       timeout,
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		origins: map[string]string{loginHost: "https://" + loginHost, apiHost: "https://" + apiHost, actionsHost: "https://" + actionsHost},
		limit:   limit,
	}
}

// call sends one request and returns the status and the bounded body. Any
// transport failure, oversized or truncated body is ErrUnavailable.
func (u *upstream) call(ctx context.Context, host, method, path string, form url.Values, header map[string]string) (int, []byte, error) {
	origin, ok := u.origins[host]
	if !ok {
		return 0, nil, ErrUnavailable
	}
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, origin+path, body)
	if err != nil {
		return 0, nil, ErrUnavailable
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "cuenca-controller")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := u.client.Do(req)
	if err != nil {
		return 0, nil, ErrUnavailable
	}
	defer resp.Body.Close()
	if length := resp.Header.Get("Content-Length"); length != "" {
		if n, err := strconv.ParseInt(length, 10, 64); err != nil || n < 0 || n > u.limit {
			return 0, nil, ErrUnavailable
		}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, u.limit+1))
	if err != nil || int64(len(data)) > u.limit || (resp.ContentLength >= 0 && int64(len(data)) != resp.ContentLength) {
		return 0, nil, ErrUnavailable
	}
	return resp.StatusCode, data, nil
}

// object decodes a JSON object reply, or returns nil.
func object(data []byte) map[string]any {
	var value map[string]any
	d := json.NewDecoder(strings.NewReader(string(data)))
	d.UseNumber()
	if d.Decode(&value) != nil {
		return nil
	}
	return value
}

// integer returns a JSON integer value.
func integer(value any) (int64, bool) {
	n, ok := value.(json.Number)
	if !ok || strings.ContainsAny(string(n), ".eE") {
		return 0, false
	}
	i, err := strconv.ParseInt(string(n), 10, 64)
	return i, err == nil
}
