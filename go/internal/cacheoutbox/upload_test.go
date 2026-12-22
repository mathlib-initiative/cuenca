package cacheoutbox

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// objectServer is a fake TLS object store. Its certificate names
// example.com; the client reaches it for the fixed R2 authority by dialing
// its listener and verifying that name.
type objectServer struct {
	*httptest.Server
	mu       sync.Mutex
	bodies   [][]byte
	headers  []http.Header
	queries  []string
	statuses []int
}

func newObjectServer(t *testing.T, statuses ...int) *objectServer {
	t.Helper()
	s := &objectServer{statuses: statuses}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.bodies = append(s.bodies, body)
		s.headers = append(s.headers, r.Header.Clone())
		s.queries = append(s.queries, r.URL.RawQuery)
		status := http.StatusOK
		if len(s.statuses) > 0 {
			status, s.statuses = s.statuses[0], s.statuses[1:]
		}
		s.mu.Unlock()
		if status == http.StatusTemporaryRedirect {
			w.Header().Set("Location", "https://example.net/redirected")
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *objectServer) requests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.bodies)
}

// route sends the outbox's production transport to server.
func route(o *Outbox, server *httptest.Server, trusted bool) {
	transport := o.client.Transport.(*http.Transport)
	// Pooled connections belong to the previous fake server.
	transport.CloseIdleConnections()
	address := server.Listener.Addr().String()
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}
	pool := x509.NewCertPool()
	if trusted {
		pool.AddCert(server.Certificate())
	}
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool, ServerName: "example.com"}
}

func uploadRequest(t *testing.T, data []byte) []byte {
	return encode(t, Upload, map[string]any{testHash + ".ltar": map[string]any{"grant": grantFor(data, "owner/base")}})
}

func TestProductionTransportUsesNoProxyOrRedirect(t *testing.T) {
	client := newClient()
	transport := client.Transport.(*http.Transport)
	if transport.Proxy != nil || !transport.DisableCompression || client.CheckRedirect == nil || client.Timeout != 0 {
		t.Fatal("upload transport differs from its fixed policy")
	}
}

func TestUploadSendsFrozenBytesWithSignedHeaders(t *testing.T) {
	o, dir := testOutbox(t)
	server := newObjectServer(t)
	route(o, server.Server, true)
	data := []byte("accepted archive bytes")
	preserve(t, dir, data)
	out, err := o.Handle(t.Context(), Upload, uploadRequest(t, data))
	if err != nil {
		t.Fatal(err)
	}
	var answer map[string]Acknowledgment
	if err := json.Unmarshal(out, &answer); err != nil {
		t.Fatal(err)
	}
	if answer[testHash+".ltar"] != (Acknowledgment{TicketID: strings.Repeat("b", 64), Status: "needs-verification", HTTPStatus: 200}) {
		t.Fatal(string(out))
	}
	g := grantFor(data, "owner/base")
	h := server.headers[0]
	if string(server.bodies[0]) != string(data) || h.Get("Content-MD5") != g["headers"].(map[string]string)["Content-MD5"] ||
		h.Get("If-None-Match") != "*" || h.Get("X-Amz-Meta-Sha256") != digest(data) || h.Get("Accept-Encoding") != "" ||
		server.queries[0] != "X-Amz-Signature=secret" {
		t.Fatalf("request differs: %q %v", server.bodies[0], h)
	}
	if entries, _ := os.ReadDir(filepath.Join(o.state, "cache-upload-tmp")); len(entries) != 0 {
		t.Fatal("frozen copy left in scratch", entries)
	}
}

func TestUploadRetriesTransientStatusAndAcceptsExistingObject(t *testing.T) {
	o, dir := testOutbox(t)
	server := newObjectServer(t, 503, 429, 412)
	route(o, server.Server, true)
	data := []byte("archive")
	preserve(t, dir, data)
	out, err := o.Handle(t.Context(), Upload, uploadRequest(t, data))
	if err != nil {
		t.Fatal(err)
	}
	// 412 proves only existence: the cache service verifies the object.
	if !strings.Contains(string(out), `"http_status":412`) || server.requests() != 3 {
		t.Fatal(string(out), server.requests())
	}
	for _, body := range server.bodies {
		if string(body) != string(data) {
			t.Fatal("retry did not resend the whole frozen file")
		}
	}
	server = newObjectServer(t, 503, 503, 503)
	route(o, server.Server, true)
	if _, err := o.Handle(t.Context(), Upload, uploadRequest(t, data)); err == nil || server.requests() != putAttempts {
		t.Fatal("bounded retries", err, server.requests())
	}
}

func TestUploadRefusesRedirectRejectionAndUntrustedCertificate(t *testing.T) {
	o, dir := testOutbox(t)
	data := []byte("archive")
	preserve(t, dir, data)
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusForbidden} {
		server := newObjectServer(t, status)
		route(o, server.Server, true)
		_, err := o.Handle(t.Context(), Upload, uploadRequest(t, data))
		if err == nil || server.requests() != 1 || strings.Contains(err.Error(), "secret") {
			t.Fatalf("HTTP %d: %v after %d requests", status, err, server.requests())
		}
	}
	var connections, requests atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	defer server.Close()
	route(o, server, false)
	_, err := o.Handle(t.Context(), Upload, uploadRequest(t, data))
	if err == nil || strings.Contains(err.Error(), "secret") || requests.Load() != 0 {
		t.Fatal("untrusted certificate", err)
	}
	if connections.Load() != 1 {
		t.Fatalf("certificate failure retried: %d connections", connections.Load())
	}
}

// Changed, redirected or missing outbox content never reaches the network.
func TestUploadRefusesUnacceptedBytesBeforeNetwork(t *testing.T) {
	o, dir := testOutbox(t)
	server := newObjectServer(t)
	route(o, server.Server, true)
	data := []byte("accepted")
	sha := digest(data)
	path := filepath.Join(dir, sha+".ltar")
	cases := map[string]func(){
		"missing":   func() {},
		"different": func() { _ = os.WriteFile(path, []byte("tampered"), 0600) },
		"longer":    func() { _ = os.WriteFile(path, []byte("accepted!"), 0600) },
		"symlink": func() {
			target := filepath.Join(t.TempDir(), "outside")
			_ = os.WriteFile(target, data, 0600)
			_ = os.Symlink(target, path)
		},
		"directory": func() { _ = os.Mkdir(path, 0700) },
	}
	for name, prepare := range cases {
		_ = os.RemoveAll(path)
		prepare()
		if _, err := o.Handle(t.Context(), Upload, uploadRequest(t, data)); err == nil {
			t.Errorf("%s uploaded", name)
		}
	}
	// A redirected outbox directory is refused as a whole.
	_ = os.RemoveAll(dir)
	real := filepath.Join(o.state, "elsewhere")
	_ = os.Mkdir(real, 0700)
	preserve(t, real, data)
	if err := os.Symlink(real, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := o.Handle(t.Context(), Upload, uploadRequest(t, data)); err == nil {
		t.Error("symlinked outbox uploaded")
	}
	if server.requests() != 0 {
		t.Fatalf("%d requests reached the object store", server.requests())
	}
}

func TestUploadBytesBoundPrecedesFileAccess(t *testing.T) {
	o, _ := testOutbox(t)
	items := map[string]any{}
	for i := range 2 {
		g := grantFor([]byte("x"), "owner/base")
		size := MaxArtifactBytes/2 + 1
		g["artifact"].(map[string]any)["bytes"] = size
		g["headers"].(map[string]string)["Content-Length"] = fmt.Sprint(size)
		name := fmt.Sprintf("%016x", i)
		g["artifact"].(map[string]any)["lake_hash"] = name
		g["url"] = testEndpoint + "/private-cache/artifacts/owner/base/" + name + ".art"
		items[name+".ltar"] = map[string]any{"grant": g}
	}
	if _, err := o.Handle(t.Context(), Upload, encode(t, Upload, items)); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal(err)
	}
}

// Frozen copies have no name while a PUT runs; cancellation releases them,
// and a restarted host removes copies that a crash left behind.
func TestFrozenScratchIsAnonymousAndCancellable(t *testing.T) {
	o, dir := testOutbox(t)
	started, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		close(started)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(release)
	route(o, server, true)
	data := []byte("archive")
	preserve(t, dir, data)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { _, err := o.Handle(ctx, Upload, uploadRequest(t, data)); done <- err }()
	<-started
	scratch := filepath.Join(o.state, "cache-upload-tmp")
	if entries, _ := os.ReadDir(scratch); len(entries) != 0 {
		t.Fatal("frozen copy has a name", entries)
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled upload succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("upload ignored cancellation")
	}
	if err := os.WriteFile(filepath.Join(scratch, frozenPrefix+"crash"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(testConfig(), o.state); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(scratch); len(entries) != 0 {
		t.Fatal("restart kept a frozen copy", entries)
	}
}

func TestUploadUsesIndependentDestinationsAndPublicHeaders(t *testing.T) {
	o, dir := testOutbox(t)
	o.config.Destinations = append(o.config.Destinations, Destination{Endpoint: "https://objects.example.org", Bucket: "public-cache"})
	if err := o.config.Validate(); err != nil {
		t.Fatal(err)
	}
	server := newObjectServer(t)
	route(o, server.Server, true)
	data := []byte("accepted archive bytes")
	preserve(t, dir, data)
	for _, tc := range []struct {
		endpoint, bucket, cacheControl string
		allowed                        bool
	}{
		{testEndpoint, "private-cache", "", true},
		{"https://objects.example.org", "public-cache", "public, max-age=31536000, immutable", true},
		{testEndpoint, "public-cache", "", false},
		{"https://objects.example.org", "private-cache", "", false},
		{"https://unknown.example.org", "public-cache", "", false},
		{"https://objects.example.org", "public-cache", "public, max-age=10", false},
	} {
		g := grantFor(data, "new/project")
		g["url"] = tc.endpoint + "/" + tc.bucket + "/artifacts/new/project/" + testHash + ".art?signature=secret"
		if tc.cacheControl != "" {
			g["headers"].(map[string]string)["Cache-Control"] = tc.cacheControl
		}
		before := server.requests()
		_, err := o.Handle(t.Context(), Upload, encode(t, Upload, map[string]any{testHash + ".ltar": map[string]any{"grant": g}}))
		if !tc.allowed {
			if !errors.Is(err, ErrInvalidRequest) || server.requests() != before {
				t.Fatalf("unconfigured upload reached storage: %+v: %v", tc, err)
			}
			continue
		}
		if err != nil || server.requests() != before+1 {
			t.Fatalf("allowed upload %+v: %v", tc, err)
		}
		if got := server.headers[before].Get("Cache-Control"); got != tc.cacheControl {
			t.Fatalf("Cache-Control %q, want %q", got, tc.cacheControl)
		}
	}
}
