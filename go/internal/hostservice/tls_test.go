package hostservice

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls/servicetlstest"
)

// The roles of the callers in the tests.
const (
	asController = servicetls.RoleController
	asHead       = servicetls.RoleHead
	asCache      = servicetls.RoleCache
	asObserver   = servicetls.RoleObserver
	asAdmin      = servicetls.RoleAdmin
)

// testRole gives the role in the Test-Role header. A test that calls a
// handler directly, without TLS, sets it in place of a certificate.
func testRole(r *http.Request) string { return r.Header.Get("Test-Role") }

// tlsHost is a service that serves mutual TLS, with a client for each role
// and one for a caller that is not in the trust file ("unknown").
type tlsHost struct {
	server   *httptest.Server
	identity servicetlstest.Identity
	clients  map[string]*Client
}

// serveTLS gives the service a trust file with one caller of each role, and
// its own certificate as the role admin. It serves the service's handler.
// configure can change the server before it starts.
func serveTLS(t *testing.T, service *Service, configure ...func(*http.Server)) tlsHost {
	t.Helper()
	h := tlsHost{identity: servicetlstest.New(t, servicetls.ServiceHost), clients: map[string]*Client{}}
	callers := map[string]servicetlstest.Identity{asAdmin: h.identity, "unknown": servicetlstest.New(t, servicetls.ServiceHost)}
	entries := []servicetls.Entry{h.identity.Entry("self", asAdmin)}
	for _, role := range []string{asController, asHead, asCache, asObserver} {
		callers[role] = servicetlstest.New(t, servicetls.RoleService(role))
		entries = append(entries, callers[role].Entry(role, role))
	}
	receiver := servicetlstest.Receiver(t, h.identity, entries...)
	service.Role = receiver.RequestRole
	handler, err := service.Handler()
	if err != nil {
		t.Fatal(err)
	}
	h.server = httptest.NewUnstartedServer(handler)
	h.server.TLS = receiver.TLSConfig()
	// The refused handshakes of the tests are expected.
	h.server.Config.ErrorLog = log.New(io.Discard, "", 0)
	for _, f := range configure {
		f(h.server.Config)
	}
	h.server.StartTLS()
	t.Cleanup(h.server.Close)
	for role, id := range callers {
		if h.clients[role], err = NewClient(id.TLS, h.endpoint()); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

func (h tlsHost) endpoint() Endpoint {
	return Endpoint{URL: h.server.URL, Certificate: h.identity.PEM}
}

// Each caller reaches the routes of its role over mutual TLS and gets 403
// elsewhere. A caller without a certificate, or with a certificate that is
// not in the trust file, gets no connection.
func TestEachRoleReachesOnlyItsRoutesOverTLS(t *testing.T) {
	_, _, service := host(t, filepath.Join(t.TempDir(), "toolchain"), environment)
	service.UpdatePinFile = filepath.Join(service.State, "pin.json")
	service.Publisher = &OutboxPublisher{busy: make(chan struct{}, 1),
		handle: func(context.Context, string, []byte) ([]byte, error) { return []byte(`{}`), nil }}
	h := serveTLS(t, service)
	ctx := t.Context()
	code := func(err error) int {
		if status, ok := errors.AsType[*StatusError](err); ok {
			return status.Code
		}
		if err != nil {
			return -1
		}
		return http.StatusOK
	}
	raw := func(c *Client, method, path, body string) int {
		r, err := c.request(ctx, method, path, strings.NewReader(body))
		if err == nil {
			r.Body.Close()
		}
		return code(err)
	}
	pin := UpdatePin{ID: strings.Repeat("b", 64), Runtime: json.RawMessage(`{"url":"https://example.org/r.tar.zst"}`), ToolchainSet: json.RawMessage(`{"version":1}`)}
	locate := fmt.Sprintf(`{"operation":"locate","cache_key":%q,"items":{}}`, environment)
	for _, check := range []struct {
		role                            string
		status, update, outbox, observe int
	}{
		{asController, 200, 200, 403, 403},
		{asHead, 200, 403, 403, 403},
		{asCache, 403, 403, 200, 403},
		{asObserver, 403, 403, 403, 200},
		{asAdmin, 200, 403, 200, 200},
	} {
		c := h.clients[check.role]
		_, err := c.Status(ctx)
		_, errUpdate := c.PutUpdate(ctx, pin)
		got := [4]int{code(err), code(errUpdate), raw(c, "POST", "/v1/cache-outbox/locate", locate), raw(c, "GET", "/v1/observation/status", "")}
		if want := [4]int{check.status, check.update, check.outbox, check.observe}; got != want {
			t.Errorf("%s: status, update, outbox, observation = %v, want %v", check.role, got, want)
		}
	}
	// The observer reaches no other route, and only reads. A head reaches
	// only the routes of a head (headRoute): the first 12 routes.
	observer, head := h.clients[asObserver], h.clients[asHead]
	handle := strings.Repeat("b", 64)
	for i, route := range [][2]string{
		{"GET", "/v1/info"}, {"HEAD", "/v1/sources/" + environment}, {"PUT", "/v1/sources/" + environment},
		{"POST", "/v1/workspaces"}, {"GET", "/v1/workspaces/" + handle}, {"DELETE", "/v1/workspaces/" + handle},
		{"POST", "/v1/workers"}, {"GET", "/v1/workers/" + handle}, {"POST", "/v1/workers/" + handle + "/renew"},
		{"DELETE", "/v1/workers/" + handle}, {"GET", "/v1/workers/" + handle + "/log"}, {"GET", "/v1/status"},
		{"DELETE", "/v1/sessions/s1"}, {"POST", "/v1/attempts/r-a1/outbox-release"},
		{"GET", "/v1/preparations/p1"},
		{"PUT", "/v1/attempts/r-a1"}, {"GET", "/v1/attempts/r-a1"}, {"PUT", "/v1/attempts/r-a1/workers"},
		{"POST", "/v1/attempts/r-a1/cancel"}, {"GET", "/v1/attempts/r-a1/log"}, {"GET", "/v1/attempts/r-a1/runtime-logs"},
		{"GET", "/v1/attempts/r-a1/cache/outputs"}, {"DELETE", "/v1/attempts/r-a1"},
		{"POST", "/v1/cache-outbox/upload"}, {"POST", "/v1/cache-outbox/cleanup"}, {"POST", "/v1/observation/status"},
	} {
		want := http.StatusForbidden
		if route[1] == "/v1/observation/status" {
			want = http.StatusMethodNotAllowed
		}
		if got := raw(observer, route[0], route[1], "{}"); got != want {
			t.Errorf("observer on %s %s: %d, want %d", route[0], route[1], got, want)
		}
		if got := raw(head, route[0], route[1], "{}"); (got == http.StatusForbidden) != (i >= 12) {
			t.Errorf("head on %s %s: %d", route[0], route[1], got)
		}
	}
	for _, path := range []string{"/v1/observation/attempts/r-a1/log", "/v1/observation/unknown", "/v1/observation"} {
		if got := raw(h.clients[asController], "GET", path, ""); got != http.StatusForbidden {
			t.Errorf("controller on %s: %d", path, got)
		}
	}
	// No connection: a certificate outside the trust file, or none.
	if _, err := h.clients["unknown"].Status(ctx); code(err) != -1 {
		t.Fatalf("an unknown certificate: %v", err)
	}
	plain := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: h.server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs,
		ServerName: servicetls.ServerName(servicetls.ServiceHost)}}}
	if response, err := plain.Get(h.server.URL + "/v1/status"); err == nil {
		response.Body.Close()
		t.Fatal("a caller without a certificate got an answer")
	}
}

// The role admin serves only a caller on this machine: a loopback address,
// or the local address of the connection.
func TestAdminOnlyFromThisMachine(t *testing.T) {
	_, _, handler := observationHost(t)
	local := &net.TCPAddr{IP: net.ParseIP("192.0.2.2"), Port: 8090}
	for _, check := range []struct {
		remote string
		want   int
	}{
		{"127.0.0.1:1234", http.StatusOK},
		{"[::1]:1234", http.StatusOK},
		{"192.0.2.2:1234", http.StatusOK},
		{"192.0.2.1:1234", http.StatusForbidden},
	} {
		r := httptest.NewRequest("GET", "/v1/status", nil)
		r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, local))
		r.RemoteAddr = check.remote
		r.Header.Set("Test-Role", asAdmin)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != check.want {
			t.Errorf("admin from %s: %d, want %d", check.remote, w.Code, check.want)
		}
	}
}
