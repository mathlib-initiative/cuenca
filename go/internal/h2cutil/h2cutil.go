// Package h2cutil constructs HTTP/2-cleartext clients for the workers'
// /artifact endpoints. The standard library's transport speaks HTTP/2 with
// prior knowledge on plain TCP (http.Protocols.SetUnencryptedHTTP2).
package h2cutil

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"time"
)

// NewClient returns an *http.Client speaking HTTP/2 cleartext with the
// given per-request timeout. timeout==0 means no timeout.
func NewClient(timeout time.Duration) *http.Client {
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	return &http.Client{
		Transport: &http.Transport{
			Protocols: protocols,
			HTTP2: &http.HTTP2Config{
				// Match the servers' 1 MiB frames: bulk GET bodies arrive
				// in fewer, larger frames than the 16 KiB default allows.
				MaxReadFrameSize: 1 << 20,
				// Health-check idle pooled connections so dead peers
				// surface as errors instead of timing out a request.
				SendPingTimeout: 30 * time.Second,
				PingTimeout:     15 * time.Second,
			},
		},
		Timeout: timeout,
	}
}

// Authorize makes client send the build capability with every request.
// Configure the transport before the call: the result wraps it. An empty
// token returns client unchanged.
func Authorize(client *http.Client, token string) *http.Client {
	if token == "" {
		return client
	}
	next := client.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	authorized := *client
	authorized.Transport = bearerTransport{token: token, next: next}
	return &authorized
}

type bearerTransport struct {
	token string
	next  http.RoundTripper
}

func (t bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	// A RoundTripper must not change the caller's request.
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+t.token)
	return t.next.RoundTrip(r)
}

// CloseIdleConnections passes through, so that a caller can close the pool
// of the wrapped transport.
func (t bearerTransport) CloseIdleConnections() {
	if c, ok := t.next.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// RequireBearer answers 401 to a request that does not carry the build
// capability, before next sees it. It compares digests in constant time. An
// empty token checks nothing.
func RequireBearer(token string, next http.Handler) http.Handler {
	if token == "" {
		return next
	}
	wanted := sha256.Sum256([]byte("Bearer " + token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		values := r.Header.Values("Authorization")
		ok := len(values) == 1
		if ok {
			got := sha256.Sum256([]byte(values[0]))
			ok = subtle.ConstantTimeCompare(got[:], wanted[:]) == 1
		}
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}
