package controller

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls/servicetlstest"
)

// headerRole gives the role in the Test-Role header. A test that calls the
// private handler directly, without TLS, sets it in place of a certificate.
func headerRole(r *http.Request) string { return r.Header.Get("Test-Role") }

// privateCaller calls the private API over mutual TLS with a certificate of
// each role.
type privateCaller struct {
	t       *testing.T
	url     string
	clients map[string]*http.Client
}

// servePrivate serves the private API with the publisher (publisher) and
// the observer with mutual TLS. The roles cache and observer get a caller,
// and the role admin calls with the controller's own certificate. The role
// "unknown" has a certificate outside the trust file, and the role "" has
// none. configure can change the server before it starts.
func servePrivate(t *testing.T, h *harness, observer *Principal, configure ...func(*http.Server)) privateCaller {
	t.Helper()
	controller := servicetlstest.New(t, servicetls.ServiceController)
	entries := []servicetls.Entry{controller.Entry("controller", servicetls.RoleAdmin)}
	c := privateCaller{t: t, clients: map[string]*http.Client{
		servicetls.RoleAdmin: servicetlstest.Client(controller, servicetls.ServiceController, controller)}}
	for _, role := range []string{servicetls.RoleCache, servicetls.RoleObserver} {
		id := servicetlstest.New(t, servicetls.RoleService(role))
		entries = append(entries, id.Entry(role, role))
		c.clients[role] = servicetlstest.Client(id, servicetls.ServiceController, controller)
	}
	c.clients["unknown"] = servicetlstest.Client(servicetlstest.New(t, "unknown"), servicetls.ServiceController, controller)
	plain := servicetls.CallerConfig(controller.TLS, servicetls.ServiceController, "controller", []byte(controller.PEM))
	plain.Certificates = nil
	c.clients[""] = &http.Client{Transport: &http.Transport{TLSClientConfig: plain}}
	receiver := servicetlstest.Receiver(t, controller, entries...)
	handler, err := (&API{Controller: h.c, Store: h.store, Publisher: publisher(h), Observer: observer, Role: receiver.RequestRole}).Handler()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.TLS = receiver.TLSConfig()
	// The refused handshakes of the tests are expected.
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	for _, f := range configure {
		f(server.Config)
	}
	server.StartTLS()
	t.Cleanup(server.Close)
	c.url = server.URL
	return c
}

// call sends a request as the role. A refused connection gives the code -1.
func (c privateCaller) call(role, method, path string, body any) (int, string, http.Header) {
	c.t.Helper()
	var reader io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		reader = strings.NewReader(b)
	default:
		encoded, _ := json.Marshal(b)
		reader = bytes.NewReader(encoded)
	}
	request, _ := http.NewRequest(method, c.url+path, reader)
	response, err := c.clients[role].Do(request)
	if err != nil {
		return -1, err.Error(), nil
	}
	defer response.Body.Close()
	text, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(text), response.Header
}

// hostTLS is the mutual TLS of a test host service: the host's identity,
// and a controller (role controller) and a head (role head) that it trusts.
type hostTLS struct {
	host, controller, head servicetlstest.Identity
	receiver               *servicetls.Receiver
}

func newHostTLS(t *testing.T) hostTLS {
	t.Helper()
	h := hostTLS{host: servicetlstest.New(t, servicetls.ServiceHost), controller: servicetlstest.New(t, servicetls.ServiceController),
		head: servicetlstest.New(t, servicetls.ServiceHost)}
	h.receiver = servicetlstest.Receiver(t, h.host, h.controller.Entry("controller", servicetls.RoleController), h.head.Entry("head", servicetls.RoleHead))
	return h
}

// serve serves handler with the host's TLS and gives its endpoint.
func (h hostTLS) serve(t *testing.T, handler http.Handler) hostservice.Endpoint {
	t.Helper()
	server := servicetlstest.Server(t, h.receiver, handler)
	return hostservice.Endpoint{URL: server.URL, Certificate: h.host.PEM}
}

// machine serves handler and gives the machine that the controller calls.
func (h hostTLS) machine(t *testing.T, name string, handler http.Handler) *HostMachine {
	t.Helper()
	machine, err := NewHostMachine(name, h.controller.TLS, h.serve(t, handler))
	if err != nil {
		t.Fatal(err)
	}
	machine.head = true
	return machine
}

// tlsMachine serves handler as the host service of a machine.
func tlsMachine(t *testing.T, name string, handler http.Handler) *HostMachine {
	t.Helper()
	return newHostTLS(t).machine(t, name, handler)
}

// configTLS gives the fields "identity" and "trust" of a controller
// configuration file, and the certificate of a host as a JSON string. The
// trust file holds the cache service, the observer and the controller.
func configTLS(t *testing.T) (fields, hostCertificate string) {
	t.Helper()
	controller := servicetlstest.New(t, servicetls.ServiceController)
	trust := filepath.Join(t.TempDir(), "trust.json")
	servicetlstest.WriteTrust(t, trust, servicetlstest.New(t, servicetls.ServiceCache).Entry("cache", servicetls.RoleCache),
		servicetlstest.New(t, servicetls.ServiceObserver).Entry("observer", servicetls.RoleObserver), controller.Entry("controller", servicetls.RoleAdmin))
	identity, _ := json.Marshal(controller.Files())
	certificate, _ := json.Marshal(servicetlstest.New(t, servicetls.ServiceHost).PEM)
	return `"identity":` + string(identity) + `,"trust":"` + trust + `"`, string(certificate)
}
