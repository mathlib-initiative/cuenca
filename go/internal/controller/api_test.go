package controller

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/identity"
	"github.com/mathlib-initiative/cuenca/go/internal/policy"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
)

// testPolicy has two projects; "agent" builds tauceti, "ci" builds flt.
func testPolicy(t *testing.T) policy.Policy {
	t.Helper()
	build := policy.Build{DeadlineSeconds: 600}
	p := policy.Policy{Version: policy.Version, Projects: map[string]policy.Project{
		"tauceti": {Repository: "https://github.com/TauCetiProject/TauCeti", PackageDir: ".", Prepare: "locked", Build: build},
		"flt":     {Repository: "https://github.com/ImperialCollegeLondon/FLT", PackageDir: ".", Prepare: "locked", Build: build},
	}, Access: policy.Access{Principals: map[string]policy.Principal{
		"agent": {Projects: []string{"tauceti"}, Priority: 3},
		"ci":    {Projects: []string{"flt"}},
	}, Observer: &policy.Observer{Projects: []string{"tauceti"}}}}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	return p
}

func policyConfig(t *testing.T, p policy.Policy) Config {
	t.Helper()
	cfg := Config{Toolchains: fixtureToolchains(envA), ReserveBytes: 1}
	var err error
	if cfg.Projects, cfg.Priorities, err = ProjectsFromPolicy(p); err != nil {
		t.Fatal(err)
	}
	return cfg
}

type httpCaller struct {
	t      *testing.T
	server *httptest.Server
}

func (c httpCaller) call(token, method, path string, body any) (int, string, http.Header) {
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
	request, _ := http.NewRequest(method, c.server.URL+path, reader)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		c.t.Fatal(err)
	}
	defer response.Body.Close()
	text, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(text), response.Header
}

func TestLargeCacheReport(t *testing.T) {
	h := start(t, config())
	c := servePrivate(t, h, nil)
	var projects []map[string]any
	for i := range 512 {
		projects = append(projects, map[string]any{
			"name":               fmt.Sprintf("package-%d", i),
			"accepted_map_bytes": map[string]int{strings.Repeat("a", 64): i, strings.Repeat("b", 64): i},
		})
	}
	report, err := json.Marshal(map[string]any{"projects": projects})
	if err != nil {
		t.Fatal(err)
	}
	if code, _, _ := c.call(servicetls.RoleCache, "POST", "/v1/cache-status", string(report)); code != http.StatusOK {
		t.Fatalf("report status: %d", code)
	}
	if code, text, _ := c.call(servicetls.RoleAdmin, "GET", "/v1/status", nil); code != http.StatusOK || !strings.Contains(text, string(report)) {
		t.Fatalf("missing large cache report, status %d", code)
	}
}

// The public repository build contract: owner-only access, the status
// wrapper of the released client, and no internal capability.
func TestPublicAPI(t *testing.T) {
	pol := testPolicy(t)
	m1 := machine("m1", envA)
	h := start(t, policyConfig(t, pol), m1)
	agent, ci := strings.Repeat("a", 32), strings.Repeat("c", 32)
	auth, err := identity.NewAuthenticator(pol, identity.Credentials{Tokens: map[string]string{"agent": agent, "ci": ci}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	api := &PublicAPI{Controller: h.c, Auth: auth}
	handler, err := api.Handler()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	c := httpCaller{t, server}
	status := func(text string) publicStatus {
		t.Helper()
		var s publicStatus
		if err := json.Unmarshal([]byte(text), &s); err != nil {
			t.Fatalf("%s: %v", text, err)
		}
		return s
	}

	r := h.request("r1")
	for _, token := range []string{"", strings.Repeat("x", 32)} {
		if code, _, _ := c.call(token, "POST", "/v1/repo-builds", r); code != 401 {
			t.Fatalf("token %.4s: %d", token, code)
		}
	}
	// The private routes do not exist here.
	for _, path := range []string{"/v1/status", "/v1/cache-finalizations", "/v1/requests/r1", "/v1/observation/requests?limit=1"} {
		if code, _, _ := c.call(agent, "GET", path, nil); code != 404 {
			t.Fatalf("%s on the public listener: %d", path, code)
		}
	}
	if code, text, _ := c.call("", "GET", "/v1/auth/config", nil); code != 200 || !strings.Contains(text, `"enabled":false`) {
		t.Fatalf("auth config: %d %s", code, text)
	}

	// A caller that sends a login body slowly takes no place of the others.
	for range maxPublicInFlight {
		body, send := io.Pipe()
		slow := httptest.NewRequest("POST", "/v1/auth/device", body)
		slow.ContentLength = 100
		go handler.ServeHTTP(httptest.NewRecorder(), slow)
		if _, err := send.Write([]byte("{")); err != nil {
			t.Fatal(err)
		}
		defer send.Close()
	}

	code, text, _ := c.call(agent, "POST", "/v1/repo-builds", r)
	if s := status(text); code != 201 || s.State != StateQueued || s.Request.RequestID != "r1" || s.Controller.Owner != "agent" {
		t.Fatalf("submit: %d %s", code, text)
	}
	if code, text, _ := c.call(agent, "POST", "/v1/repo-builds", r); code != 200 || status(text).Controller.Sequence != 1 {
		t.Fatalf("submit again: %d %s", code, text)
	}
	changed := r
	changed.Targets = []string{"Mathlib"}
	if code, _, _ := c.call(agent, "POST", "/v1/repo-builds", changed); code != 409 {
		t.Fatalf("same name, other content: %d", code)
	}
	extended, _ := json.Marshal(h.request("r9"))
	if code, _, _ := c.call(agent, "POST", "/v1/repo-builds", strings.Replace(string(extended), "{", `{"source_sha256":"`+strings.Repeat("d", 64)+`",`, 1)); code != 400 {
		t.Fatalf("a client-chosen source: %d", code)
	}
	if code, _, _ := c.call(agent, "POST", "/v1/repo-builds", Request{RequestID: "r3", Project: "flt", Commit: commitA}); code != 403 {
		t.Fatalf("a project of another principal: %d", code)
	}
	// Another principal does not see the request, not even one with the
	// request's name in another project.
	for _, call := range [][2]string{{"GET", "/v1/repo-builds/r1"}, {"GET", "/v1/repo-builds/r1/log"}, {"POST", "/v1/repo-builds/r1/cancel"}, {"GET", "/v1/repo-builds/r1/cache"}} {
		if code, _, _ := c.call(ci, call[0], call[1], nil); code != 404 {
			t.Fatalf("%s %s by another owner: %d", call[0], call[1], code)
		}
	}
	if code, _, _ := c.call(ci, "POST", "/v1/repo-builds", r); code != 403 {
		t.Fatalf("another owner's request in a project it may not build: %d", code)
	}
	if code, _, _ := c.call(ci, "POST", "/v1/repo-builds", Request{RequestID: "r1", Project: "flt", Commit: commitA, Targets: []string{"FLT"}}); code != 409 {
		t.Fatalf("another owner's name: %d", code)
	}

	h.step()
	code, text, _ = c.call(agent, "GET", "/v1/repo-builds/r1", nil)
	if s := status(text); code != 200 || s.State != StateRunning || s.SourceSHA256 != sourceA || len(s.Controller.Attempts) != 1 {
		t.Fatalf("running: %d %s", code, text)
	}
	m1.end("r1-a1", "failed", "build", "")
	h.step()
	if code, text, _ := c.call(agent, "GET", "/v1/repo-builds/r1", nil); code != 200 || status(text).State != StateFailed {
		t.Fatalf("ended: %d %s", code, text)
	}
	if code, text, header := c.call(agent, "GET", "/v1/repo-builds/r1/log", nil); code != 200 || text != "log of r1-a1\n" || !strings.HasPrefix(header.Get("Content-Type"), "text/plain") {
		t.Fatalf("log: %d %q", code, text)
	}
	if code, _, _ := c.call(agent, "GET", "/v1/repo-builds/absent", nil); code != 404 {
		t.Fatalf("unknown request: %d", code)
	}
}

// The private API serves the internal principals only, each on the routes
// of its role, over mutual TLS.
func TestPrivateAPIServesOnlyInternalPrincipals(t *testing.T) {
	h := start(t, config(), machine("m1", envA))
	c := servePrivate(t, h, &Principal{Name: ObserverName, Observer: true, Projects: []string{"tauceti"}})
	h.submit(h.request("r1"))
	for _, check := range []struct {
		path                          string
		cache, observer, admin, other int
	}{
		{"/v1/status", 200, 403, 200, -1},
		{"/v1/requests/r1", 200, 403, 403, -1},
		{"/v1/cache-finalizations", 200, 403, 403, -1},
		{"/v1/observation/requests?ids=r1", 403, 200, 403, -1},
	} {
		got := [4]int{}
		for i, role := range []string{servicetls.RoleCache, servicetls.RoleObserver, servicetls.RoleAdmin, "unknown"} {
			got[i], _, _ = c.call(role, "GET", check.path, nil)
		}
		if want := [4]int{check.cache, check.observer, check.admin, check.other}; got != want {
			t.Errorf("%s: cache, observer, admin, unknown = %v, want %v", check.path, got, want)
		}
	}
	if code, _, _ := c.call("", "GET", "/v1/status", nil); code != -1 {
		t.Fatalf("a caller without a certificate: %d", code)
	}
	if code, text, _ := c.call(servicetls.RoleCache, "GET", "/v1/requests/r1", nil); code != 200 || !strings.Contains(text, `"request_id":"r1"`) {
		t.Fatalf("publisher read: %d %s", code, text)
	}
	for _, path := range []string{"/v1/requests", "/v1/sources/" + strings.Repeat("d", 64)} {
		if code, _, _ := c.call(servicetls.RoleCache, "PUT", path, nil); code != 404 && code != 405 {
			t.Fatalf("removed route %s: %d", path, code)
		}
	}
}
