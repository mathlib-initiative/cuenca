package cacheservice

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/controller"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls/servicetlstest"
)

// The controller reads an export over mutual TLS; another role of the
// trust file gets 403, and an unknown certificate no connection.
func TestExportOverMutualTLS(t *testing.T) {
	f, job := published(t)
	f.once()
	accepted := f.acks("published")[0].AcceptedMapSHA256
	cache, controllerID, other := servicetlstest.New(t, servicetls.ServiceCache), servicetlstest.New(t, servicetls.ServiceController), servicetlstest.New(t, servicetls.ServiceCache)
	receiver := servicetlstest.Receiver(t, cache, controllerID.Entry("controller", servicetls.RoleController), other.Entry("other", servicetls.RoleCache))
	f.service.config.ExportListen = "127.0.0.1:0"
	server := f.service.ExportServer(receiver)
	if server.Addr != "127.0.0.1:0" || server.TLSConfig == nil {
		t.Fatalf("export server: %s", server.Addr)
	}
	endpoint := servicetlstest.Server(t, receiver, server.Handler)
	exports := func(id servicetlstest.Identity) *controller.HTTPCacheExports {
		e, err := controller.NewHTTPCacheExports(id.TLS, controller.CacheServiceFile{URL: endpoint.URL, Certificate: cache.PEM})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	data, err := exports(controllerID).Metadata(t.Context(), job.Attempt, "req1", accepted)
	var metadata map[string]any
	if err != nil || json.Unmarshal(data, &metadata) != nil || metadata["accepted_map_sha256"] != accepted {
		t.Fatalf("metadata: %s %v", data, err)
	}
	if _, err := exports(other).Metadata(t.Context(), job.Attempt, "req1", accepted); !errors.Is(err, controller.ErrForbidden) {
		t.Fatalf("the role cache read an export: %v", err)
	}
	if _, err := exports(servicetlstest.New(t, servicetls.ServiceController)).Metadata(t.Context(), job.Attempt, "req1", accepted); !errors.Is(err, controller.ErrUnavailable) {
		t.Fatalf("an unknown certificate: %v", err)
	}
}

// The cache service calls a host and the controller with its identity. A
// receiver that does not trust it refuses the connection.
func TestClientsUseMutualTLS(t *testing.T) {
	cache, host, controllerID := servicetlstest.New(t, servicetls.ServiceCache), servicetlstest.New(t, servicetls.ServiceHost), servicetlstest.New(t, servicetls.ServiceController)
	locate := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Items map[string]LocateItem `json:"items"`
		}
		if r.URL.Path != "/v1/cache-outbox/locate" || json.NewDecoder(r.Body).Decode(&request) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		found := map[string]bool{}
		for name := range request.Items {
			found[name] = true
		}
		_ = json.NewEncoder(w).Encode(found)
	})
	trusting := servicetlstest.Serve(t, host, locate, cache.Entry("cache", servicetls.RoleCache))
	other := servicetlstest.Serve(t, host, locate, controllerID.Entry("controller", servicetls.RoleController))
	// A host with an expired certificate is unavailable; the other hosts are not.
	expired := servicetlstest.Expired(t, servicetls.ServiceHost)
	old := servicetlstest.Serve(t, expired, locate, cache.Entry("cache", servicetls.RoleCache))
	// A host whose certificate is not a host certificate is unavailable too.
	hosts := NewHostClient(cache.TLS, map[string]Host{"h1": {URL: trusting.URL, Certificate: host.PEM}, "h2": {URL: other.URL, Certificate: host.PEM},
		"h3": {URL: old.URL, Certificate: expired.PEM}, "h4": {URL: trusting.URL, Certificate: controllerID.PEM}})
	items := map[string]LocateItem{"0123456789abcdef.ltar": {Bytes: 1, SHA256: environment}}
	if found, err := hosts.Locate(t.Context(), "h1", environment, items); err != nil || !found["0123456789abcdef.ltar"] {
		t.Fatalf("locate: %v %v", found, err)
	}
	if _, err := hosts.Locate(t.Context(), "h2", environment, items); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("a host that does not trust the cache service: %v", err)
	}
	for _, h := range []string{"h3", "h4"} {
		if _, err := hosts.Locate(t.Context(), h, environment, items); !errors.Is(err, ErrUnreachable) {
			t.Fatalf("%s, a host without a valid certificate: %v", h, err)
		}
	}
	finalizations := servicetlstest.Serve(t, controllerID, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("after") != "42" {
			http.Error(w, "wrong cursor", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"jobs":[],"next":0}`))
	}), cache.Entry("cache", servicetls.RoleCache))
	client := NewControllerClient(cache.TLS, Endpoint{URL: finalizations.URL, Certificate: controllerID.PEM})
	if page, err := client.Finalizations(t.Context(), 42); err != nil || len(page.Jobs) != 0 || page.Next != 0 {
		t.Fatalf("finalizations: %v %v", page, err)
	}
	// The client trusts only the controller's certificate.
	for _, certificate := range []string{host.PEM, servicetlstest.New(t, servicetls.ServiceController).PEM} {
		client := NewControllerClient(cache.TLS, Endpoint{URL: finalizations.URL, Certificate: certificate})
		if _, err := client.Finalizations(t.Context(), 0); err == nil {
			t.Fatal("the client accepted another certificate")
		}
	}
}

func TestConfigNeedsTLSEndpointsAndALoopbackExport(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo"}, mapOf(t))
	if err := f.config.Validate(); err != nil {
		t.Fatal(err)
	}
	host := func(c *Config, change func(*Host)) {
		hosts := map[string]Host{}
		maps.Copy(hosts, c.Hosts)
		h := hosts["w1"]
		change(&h)
		hosts["w1"], c.Hosts = h, hosts
	}
	for name, change := range map[string]func(*Config){
		"export on the private network": func(c *Config) { c.ExportListen = "10.79.0.10:8101" },
		"export without a port":         func(c *Config) { c.ExportListen = "127.0.0.1" },
		"no export trust":               func(c *Config) { c.ExportTrust = "" },
		"no identity key":               func(c *Config) { c.Identity.Key = "" },
		"controller without TLS":        func(c *Config) { c.Controller.URL = "http://127.0.0.1:8095" },
		"host without TLS":              func(c *Config) { host(c, func(h *Host) { h.URL = "http://10.79.0.11:8090" }) },
	} {
		c := f.config
		change(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
