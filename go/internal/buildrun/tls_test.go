package buildrun

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls/servicetlstest"
)

// buildEntry is the trust entry of the build's identity (Config.Identity):
// on a worker host, the role head.
func buildEntry(cfg Config) servicetls.Entry {
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cfg.Identity.Certificate[0]})
	return servicetls.Entry{Name: "head", Role: servicetls.RoleHead, Certificate: string(certificate)}
}

// hostReceiver makes a host identity and a receiver that trusts the build.
func hostReceiver(t *testing.T, cfg Config) (servicetlstest.Identity, *servicetls.Receiver) {
	t.Helper()
	id := servicetlstest.New(t, servicetls.ServiceHost)
	return id, servicetlstest.Receiver(t, id, buildEntry(cfg))
}

// serveHost serves handler as a worker host with TLS that the build reaches.
func serveHost(t *testing.T, cfg Config, handler http.Handler) (hostservice.Endpoint, *httptest.Server) {
	t.Helper()
	id, receiver := hostReceiver(t, cfg)
	server := servicetlstest.Server(t, receiver, handler)
	return hostservice.Endpoint{URL: server.URL, Certificate: id.PEM}, server
}

// proxyTo gives a handler that sends each request on to the host of e, as
// the build.
func proxyTo(t *testing.T, cfg Config, e hostservice.Endpoint) func(http.ResponseWriter, *http.Request) {
	t.Helper()
	target, err := url.Parse(e.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{TLSClientConfig: servicetls.CallerConfig(cfg.Identity, servicetls.ServiceHost, e.URL, []byte(e.Certificate))}
	t.Cleanup(transport.CloseIdleConnections)
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = transport
	return proxy.ServeHTTP
}
