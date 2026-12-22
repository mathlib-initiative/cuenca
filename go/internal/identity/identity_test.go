package identity

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/mathlib-initiative/cuenca/go/internal/policy"
)

const (
	ciToken   = "ci-token-0123456789abcdef0123456789abcdef"
	tauCommit = "1111111111111111111111111111111111111111"
	pinnedSHA = "2222222222222222222222222222222222222222"
)

// testPolicy is the shipped example plus a caller_sha workflow for TauCeti.
func testPolicy(t *testing.T) policy.Policy {
	t.Helper()
	p, err := policy.Load("../../../examples/deployment/policy-reference.json")
	if err != nil {
		t.Fatal(err)
	}
	p.Access.GitHubOIDC.Projects["tauceti"] = policy.Workflow{Principal: "ci", Repository: "TauCetiProject/TauCeti",
		RepositoryID: "300", RepositoryOwnerID: "301", Ref: "refs/heads/main",
		WorkflowRef:    "TauCetiProject/TauCeti/.github/workflows/build.yml@refs/heads/main",
		JobWorkflowRef: "TauCetiProject/TauCeti/.github/workflows/cuenca.yml@" + pinnedSHA}
	p.Access.GitHubLogin.ClientID = "Iv23liEXAMPLE"
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	return p
}

// clock is a settable time source.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *clock) Add(d time.Duration) { c.mu.Lock(); c.now = c.now.Add(d); c.mu.Unlock() }
func newClock() *clock               { return &clock{now: time.Unix(1_800_000_000, 0)} }
func sequence() func() string {
	var n int
	var mu sync.Mutex
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		n++
		s := sha256.Sum256(fmt.Append(nil, n))
		return base64.RawURLEncoding.EncodeToString(s[:])
	}
}
func fakeUpstream(s *httptest.Server) *upstream {
	u := newUpstream(5*time.Second, maxUpstream)
	u.client = s.Client()
	u.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	for host := range u.origins {
		u.origins[host] = s.URL
	}
	return u
}

// github is a fake of the three GitHub hosts behind one TLS server.
type github struct {
	mu        sync.Mutex
	jwks      []byte
	jwksDown  bool
	polls     []string // device poll replies, in order: "pending", "slow_down", "token:<access>", "error500"
	challenge string
	calls     int
}

func (g *github) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	reply := func(status int, v any) { w.WriteHeader(status); json.NewEncoder(w).Encode(v) }
	r.ParseForm()
	switch {
	case r.URL.Path == jwksPath:
		if g.jwksDown {
			reply(500, nil)
			return
		}
		w.Write(g.jwks)
	case r.URL.Path == devicePath:
		reply(200, map[string]any{"device_code": "device-1", "user_code": "WDJB-MJHT", "verification_uri": "https://github.com/login/device", "expires_in": 900, "interval": 5})
	case r.URL.Path == tokenPath && r.Form.Get("grant_type") == deviceGrant:
		next := g.polls[0]
		g.polls = g.polls[1:]
		switch {
		case next == "error500":
			reply(500, map[string]any{"error_description": "SECRET-UPSTREAM-TEXT"})
		case strings.HasPrefix(next, "token:"):
			reply(200, map[string]any{"access_token": strings.TrimPrefix(next, "token:"), "token_type": "bearer"})
		default:
			reply(200, map[string]any{"error": map[string]string{"pending": "authorization_pending", "slow_down": "slow_down", "denied": "access_denied"}[next]})
		}
	case r.URL.Path == tokenPath:
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		if r.Form.Get("client_secret") != "client-secret" || r.Form.Get("code") != "callback-code" || base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
			reply(200, map[string]any{"error": "bad_verification_code"})
			return
		}
		reply(200, map[string]any{"access_token": "gho_user583231", "token_type": "bearer"})
	case r.URL.Path == userPath:
		switch r.Header.Get("Authorization") {
		case "Bearer gho_user583231":
			reply(200, map[string]any{"id": 583231, "login": "octocat"})
		case "Bearer gho_other":
			reply(200, map[string]any{"id": 999, "login": "stranger"})
		default:
			reply(401, nil)
		}
	default:
		reply(404, nil)
	}
}

func jwks(keys map[string]*rsa.PublicKey) []byte {
	set := []map[string]string{}
	for kid, k := range keys {
		set = append(set, map[string]string{"kty": "RSA", "alg": "RS256", "use": "sig", "kid": kid,
			"n": base64.RawURLEncoding.EncodeToString(k.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(k.E)).Bytes())})
	}
	data, _ := json.Marshal(map[string]any{"keys": set})
	return data
}

type harness struct {
	policy policy.Policy
	clock  *clock
	gh     *github
	server *httptest.Server
	key    *rsa.PrivateKey
	oidc   *GitHubOIDC
	login  *GitHubLogin
	auth   *Authenticator
	file   string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{policy: testPolicy(t), clock: newClock(), key: key, file: filepath.Join(t.TempDir(), "sessions.json")}
	h.gh = &github{jwks: jwks(map[string]*rsa.PublicKey{"k1": &key.PublicKey})}
	h.server = httptest.NewTLSServer(h.gh)
	t.Cleanup(h.server.Close)
	h.oidc = newGitHubOIDC(*h.policy.Access.GitHubOIDC, fakeUpstream(h.server), h.clock.Now)
	h.login = h.newLogin(t, h.policy)
	if h.auth, err = NewAuthenticator(h.policy, Credentials{Tokens: map[string]string{"ci": ciToken}}, h.login, h.oidc); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *harness) newLogin(t *testing.T, p policy.Policy) *GitHubLogin {
	t.Helper()
	g, err := newGitHubLogin(p, "client-secret", h.file, fakeUpstream(h.server), h.clock.Now, sequence())
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// claims is a valid requested_commit token for rh.
func (h *harness) claims() jwt.MapClaims {
	now := h.clock.Now().Unix()
	return jwt.MapClaims{"iss": Issuer, "aud": "https://cuenca.example.org", "sub": "repo:example-org/cuenca-ci:ref:refs/heads/main",
		"exp": now + 300, "iat": now, "nbf": now, "jti": "jti-1", "ref_type": "branch", "event_name": "workflow_dispatch",
		"repository": "example-org/cuenca-ci", "repository_id": "100000001", "repository_owner_id": "100000002",
		"run_id": "7001", "run_attempt": "2", "actor_id": "55", "ref": "refs/heads/main", "sha": tauCommit,
		"workflow_ref": "example-org/cuenca-ci/.github/workflows/cuenca.yml@refs/heads/main", "workflow_sha": pinnedSHA,
		"job_workflow_ref": "example-org/cuenca-ci/.github/workflows/cuenca-build.yml@0123456789abcdef0123456789abcdef01234567",
		"job_workflow_sha": "0123456789abcdef0123456789abcdef01234567"}
}

func (h *harness) sign(t *testing.T, c jwt.MapClaims, header map[string]any) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
	tok.Header["kid"] = "k1"
	maps.Copy(tok.Header, header)
	s, err := tok.SignedString(h.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// session issues a session through the store, as a completed login does.
func (h *harness) session(t *testing.T, g *GitHubLogin, user, scope string) string {
	t.Helper()
	r := g.issue(user, "octocat", scope)
	if r["state"] != "complete" {
		t.Fatalf("issue: %v", r)
	}
	return r["token"].(string)
}

func TestAuthenticatorCallers(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	cli := h.session(t, h.login, "583231", ScopeCLI)
	dashboard := h.session(t, h.login, "583231", ScopeDashboard)

	token, err := h.auth.Authenticate(ctx, "Bearer "+ciToken)
	if err != nil || token.Kind != KindToken || token.Owner != "ci" || token.Authority(tauCommit, "") != nil {
		t.Fatalf("static token: %+v %v", token, err)
	}
	user, err := h.auth.Authenticate(ctx, "Bearer "+cli)
	if err != nil || user.Owner != "github:user:583231" || user.Principal != "ci" || !strings.Contains(string(user.Authority(tauCommit, "")), `"revision_mode":"github_user"`) {
		t.Fatalf("CLI session: %+v %v", user, err)
	}
	// All callers share the first fetch of the signing keys, so it does not end
	// with the caller that starts it.
	gone, cancel := context.WithCancel(ctx)
	cancel()
	workflow, err := h.auth.Authenticate(gone, "Bearer "+h.sign(t, h.claims(), nil))
	if err != nil || workflow.Owner != "gh-7e1a5efc6bd1adbe0844b69e47cbcea71ed72867817e097012" || workflow.Commit != "" {
		t.Fatalf("OIDC caller: %+v %v", workflow, err)
	}
	// Dashboard sessions and unknown values never reach build routes.
	for _, authorization := range []string{"Bearer " + dashboard, "Bearer " + ciToken + "x", ciToken, ""} {
		if _, err := h.auth.Authenticate(ctx, authorization); err != ErrUnauthorized {
			t.Fatalf("authenticated %q: %v", authorization, err)
		}
	}

	// Build authority: project grants, the signed caller commit, full SHAs.
	callerSHA := h.claims()
	maps.Copy(callerSHA, map[string]any{"repository": "TauCetiProject/TauCeti", "repository_id": "300", "repository_owner_id": "301",
		"workflow_ref": "TauCetiProject/TauCeti/.github/workflows/build.yml@refs/heads/main", "event_name": "push",
		"job_workflow_ref": "TauCetiProject/TauCeti/.github/workflows/cuenca.yml@" + pinnedSHA, "job_workflow_sha": pinnedSHA})
	signed, err := h.auth.Authenticate(ctx, "Bearer "+h.sign(t, callerSHA, nil))
	if err != nil || signed.Commit != tauCommit {
		t.Fatalf("caller_sha workflow: %+v %v", signed, err)
	}
	for _, c := range []struct {
		caller          Caller
		project, commit string
		ok              bool
	}{
		{token, "rh", pinnedSHA, true},
		{token, "rh", pinnedSHA[:12], false},
		{workflow, "rh", pinnedSHA, true},
		{workflow, "tauceti", pinnedSHA, false},
		{signed, "tauceti", tauCommit, true},
		{signed, "tauceti", pinnedSHA, false},
		{user, "tauceti", pinnedSHA, true},
	} {
		if err := c.caller.Authorize(c.project, c.commit); (err == nil) != c.ok {
			t.Fatalf("%s %s %s: %v", c.caller.Kind, c.project, c.commit, err)
		}
	}
	if !user.MayRead("ci", "github:user:583231", "rh") || user.MayRead("ci", "ci", "rh") || workflow.MayRead("ci", user.Owner, "rh") {
		t.Fatal("request ownership is not enforced")
	}

	// Revocation by policy: a removed project hides and stops the user's requests;
	// a removed user loses every session when the controller restarts.
	revoked := testPolicy(t)
	revoked.Access.GitHubLogin.Users["583231"] = policy.User{Projects: []string{"rh"}, Dashboard: true}
	login := h.newLogin(t, revoked)
	auth, _ := NewAuthenticator(revoked, Credentials{}, login, h.oidc)
	if again, err := auth.Authenticate(ctx, "Bearer "+cli); err != nil || again.MayRead("ci", again.Owner, "tauceti") || auth.StillAllowed("ci", again.Owner, "tauceti", false) {
		t.Fatalf("revoked project still granted: %+v %v", again, err)
	}
	delete(revoked.Access.GitHubLogin.Users, "583231")
	revoked.Access.GitHubLogin.Users["999"] = policy.User{Projects: []string{"rh"}}
	login = h.newLogin(t, revoked)
	if _, err := login.Authenticate(cli, ScopeCLI); err != ErrUnauthorized {
		t.Fatal("a removed user kept a session")
	}
	if data, _ := os.ReadFile(h.file); strings.Contains(string(data), "583231") {
		t.Fatal("the store kept a removed user's sessions")
	}
}

func TestGitHubOIDCRefusals(t *testing.T) {
	h := newHarness(t)
	small, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	set := func(name string, v any) func(c jwt.MapClaims) { return func(c jwt.MapClaims) { c[name] = v } }
	now := h.clock.Now().Unix()
	for name, alter := range map[string]func(c jwt.MapClaims){
		"other audience":      set("aud", "https://other.example.org"),
		"audience list":       set("aud", []string{"https://cuenca.example.org"}),
		"other issuer":        set("iss", "https://issuer.example.org"),
		"long lifetime":       set("exp", now+601),
		"expired":             func(c jwt.MapClaims) { c["iat"], c["nbf"], c["exp"] = now-400, now-400, now-100 },
		"no nbf":              func(c jwt.MapClaims) { delete(c, "nbf") },
		"no jti":              func(c jwt.MapClaims) { delete(c, "jti") },
		"float exp":           set("exp", float64(now)+300.5),
		"pull_request event":  set("event_name", "pull_request"),
		"tag ref":             set("ref_type", "tag"),
		"other branch":        set("ref", "refs/heads/dev"),
		"other caller":        set("workflow_ref", "example-org/cuenca-ci/.github/workflows/other.yml@refs/heads/main"),
		"unpinned reusable":   set("job_workflow_sha", pinnedSHA),
		"other repository ID": set("repository_id", "100000009"),
		"caller_sha dispatch": func(c jwt.MapClaims) {
			// The tauceti workflow exactly, except a dispatch event, which only requested_commit admits.
			maps.Copy(c, map[string]any{"repository": "TauCetiProject/TauCeti", "repository_id": "300", "repository_owner_id": "301",
				"workflow_ref": "TauCetiProject/TauCeti/.github/workflows/build.yml@refs/heads/main", "event_name": "workflow_dispatch",
				"job_workflow_ref": "TauCetiProject/TauCeti/.github/workflows/cuenca.yml@" + pinnedSHA, "job_workflow_sha": pinnedSHA})
		},
		"non-numeric run": set("run_id", "x"),
	} {
		t.Run(name, func(t *testing.T) {
			c := h.claims()
			alter(c)
			if _, err := h.oidc.Verify(t.Context(), h.sign(t, c, nil)); err != ErrUnauthorized {
				t.Fatalf("accepted or misclassified: %v", err)
			}
		})
	}
	for name, token := range map[string]string{
		"jku header":  h.sign(t, h.claims(), map[string]any{"jku": "https://evil.example.org/keys"}),
		"typ header":  h.sign(t, h.claims(), map[string]any{"typ": "at+jwt"}),
		"unknown kid": h.sign(t, h.claims(), map[string]any{"kid": "k2"}),
		"wrong key": func() string {
			tok := jwt.NewWithClaims(jwt.SigningMethodRS256, h.claims())
			tok.Header["kid"] = "k1"
			s, _ := tok.SignedString(other)
			return s
		}(),
		"HS256": func() string {
			tok := jwt.NewWithClaims(jwt.SigningMethodHS256, h.claims())
			tok.Header["kid"] = "k1"
			s, _ := tok.SignedString([]byte("k"))
			return s
		}(),
		"not a JWT": "x.y.z",
	} {
		t.Run(name, func(t *testing.T) {
			// A fresh verifier, so an unknown kid may fetch once.
			o := newGitHubOIDC(*h.policy.Access.GitHubOIDC, fakeUpstream(h.server), h.clock.Now)
			if _, err := o.Verify(t.Context(), token); err != ErrUnauthorized {
				t.Fatalf("accepted or misclassified: %v", err)
			}
		})
	}
	// Key retrieval: an unreachable or weak key set is unavailable, not a
	// refusal, and the cache bounds fetches.
	good := h.sign(t, h.claims(), nil)
	for name, set := range map[string]func(){
		"down":      func() { h.gh.jwksDown = true },
		"small key": func() { h.gh.jwks = jwks(map[string]*rsa.PublicKey{"k1": &small.PublicKey}) },
	} {
		t.Run(name, func(t *testing.T) {
			h.gh.mu.Lock()
			saved, savedDown := h.gh.jwks, h.gh.jwksDown
			set()
			h.gh.mu.Unlock()
			defer func() { h.gh.mu.Lock(); h.gh.jwks, h.gh.jwksDown = saved, savedDown; h.gh.mu.Unlock() }()
			o := newGitHubOIDC(*h.policy.Access.GitHubOIDC, fakeUpstream(h.server), h.clock.Now)
			if _, err := o.Verify(t.Context(), good); err != ErrUnavailable {
				t.Fatalf("got %v", err)
			}
		})
	}
	o := newGitHubOIDC(*h.policy.Access.GitHubOIDC, fakeUpstream(h.server), h.clock.Now)
	h.gh.mu.Lock()
	before := h.gh.calls
	h.gh.mu.Unlock()
	for i := range 3 {
		if _, err := o.Verify(t.Context(), good); err != nil {
			t.Fatal(err)
		}
		o.Verify(t.Context(), h.sign(t, h.claims(), map[string]any{"kid": fmt.Sprint("unknown", i)}))
	}
	if h.gh.calls-before != 1 {
		t.Fatalf("%d key set fetches within the refresh interval", h.gh.calls-before)
	}
}

// do sends one auth route request to the handler.
func do(t *testing.T, handler http.Handler, method, target, authorization string, body any) (int, map[string]any, http.Header) {
	t.Helper()
	var reader *strings.Reader
	switch b := body.(type) {
	case nil:
		reader = strings.NewReader("")
	case string:
		reader = strings.NewReader(b)
	default:
		data, _ := json.Marshal(b)
		reader = strings.NewReader(string(data))
	}
	r := httptest.NewRequest(method, target, reader)
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	var value map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &value); err != nil || value["version"] != float64(1) || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%s %s: reply %q", method, target, w.Body.String())
	}
	return w.Code, value, w.Header()
}

func TestGitHubLoginRoutes(t *testing.T) {
	h := newHarness(t)
	handler := AuthHandler(h.login)
	if _, v, _ := do(t, AuthHandler(nil), "GET", "/v1/auth/config", "", nil); v["enabled"] != false {
		t.Fatalf("disabled config: %v", v)
	}
	if code, v, _ := do(t, handler, "GET", "/v1/auth/config", "", nil); code != 200 || v["browser"] != true || v["client_id"] != "Iv23liEXAMPLE" {
		t.Fatalf("config: %d %v", code, v)
	}

	// Route contract.
	for _, c := range []struct {
		method, target string
		body           any
		status         int
	}{
		{"GET", "/v1/auth/config?x=1", nil, 404},
		{"GET", "/v1/auth/device", nil, 405},
		{"POST", "/v1/auth/device", `{"version":1,"scope":"cli","scope":"cli"}`, 400},
		{"POST", "/v1/auth/device", `{"version":1,"scope":"cli","extra":"x"}`, 400},
		{"POST", "/v1/auth/device", `{"version":2,"scope":"cli"}`, 400},
		{"POST", "/v1/auth/device", map[string]any{"version": 1, "scope": "dashboard"}, 400},
		{"POST", "/v1/auth/device/poll", map[string]any{"version": 1, "login_id": strings.Repeat("a", 43)}, 404},
		{"POST", "/v1/auth/web/start", map[string]any{"version": 1, "redirect_uri": "https://other.example.org/auth/callback"}, 400},
		{"GET", "/v1/auth/session", nil, 401},
	} {
		if code, v, header := do(t, handler, c.method, c.target, "", c.body); code != c.status {
			t.Fatalf("%s %s %v: %d %v", c.method, c.target, c.body, code, v)
		} else if code == 405 && header.Get("Allow") != "POST" {
			t.Fatal("405 without Allow")
		}
	}

	// Device flow: early polls stay local; GitHub's pending, then a token.
	h.gh.polls = []string{"error500", "pending", "token:gho_user583231"}
	code, start, _ := do(t, handler, "POST", "/v1/auth/device", "", map[string]any{"version": 1, "scope": "cli"})
	if code != 200 || start["user_code"] != "WDJB-MJHT" || start["login_id"] == nil {
		t.Fatalf("device start: %d %v", code, start)
	}
	poll := map[string]any{"version": 1, "login_id": start["login_id"]}
	if _, v, _ := do(t, handler, "POST", "/v1/auth/device/poll", "", poll); v["state"] != "pending" || len(h.gh.polls) != 3 {
		t.Fatalf("an early poll reached GitHub: %v", v)
	}
	h.clock.Add(5 * time.Second)
	code, v, _ := do(t, handler, "POST", "/v1/auth/device/poll", "", poll)
	if body, _ := json.Marshal(v); code != 503 || strings.Contains(string(body), "SECRET") {
		t.Fatalf("upstream failure: %d %s", code, body)
	}
	for _, want := range []string{"pending", "complete"} {
		h.clock.Add(5 * time.Second)
		if _, v, _ = do(t, handler, "POST", "/v1/auth/device/poll", "", poll); v["state"] != want {
			t.Fatalf("poll: want %s, got %v", want, v)
		}
	}
	token := v["token"].(string)
	if v["owner"] != "github:user:583231" || v["scope"] != "cli" || !sessionPattern.MatchString(token) {
		t.Fatalf("complete: %v", v)
	}
	if data, _ := os.ReadFile(h.file); strings.Contains(string(data), token) || strings.Contains(string(data), "gho_") {
		t.Fatal("the session store holds a token")
	}
	if code, v, _ := do(t, handler, "GET", "/v1/auth/session", "Bearer "+token, nil); code != 200 || v["dashboard"] != false {
		t.Fatalf("session: %d %v", code, v)
	}
	// A restarted controller keeps the session; logout ends it.
	if _, err := h.newLogin(t, h.policy).Authenticate(token, ScopeCLI); err != nil {
		t.Fatal("session lost across a restart:", err)
	}
	if code, v, _ := do(t, handler, "POST", "/v1/auth/logout", "Bearer "+token, nil); code != 200 || v["state"] != "logged_out" {
		t.Fatalf("logout: %d %v", code, v)
	}
	if code, _, _ := do(t, handler, "GET", "/v1/auth/session", "Bearer "+token, nil); code != 401 {
		t.Fatal("a logged-out session still works")
	}

	// A user outside the allowlist is denied.
	h.gh.polls = []string{"token:gho_other"}
	_, start, _ = do(t, handler, "POST", "/v1/auth/device", "", map[string]any{"version": 1, "scope": "cli"})
	h.clock.Add(5 * time.Second)
	if _, v, _ := do(t, handler, "POST", "/v1/auth/device/poll", "", map[string]any{"version": 1, "login_id": start["login_id"]}); v["state"] != "denied" {
		t.Fatalf("stranger: %v", v)
	}

	// Web starts without an end refuse neither a later web login nor a device
	// login, and they stay within their bound.
	for range maxWebPending + 1 {
		if _, err := h.login.WebStart("https://dashboard.example.org/auth/callback"); err != nil {
			t.Fatal(err)
		}
	}
	if len(h.login.web) != maxWebPending {
		t.Fatalf("%d pending web logins", len(h.login.web))
	}
	if code, v, _ := do(t, handler, "POST", "/v1/auth/device", "", map[string]any{"version": 1, "scope": "cli"}); code != 200 {
		t.Fatalf("a device login after many web starts: %d %v", code, v)
	}

	// Web flow with PKCE: a wrong state keeps the login; the right one completes once.
	_, web, _ := do(t, handler, "POST", "/v1/auth/web/start", "", map[string]any{"version": 1, "redirect_uri": "https://dashboard.example.org/auth/callback"})
	authorization, err := url.Parse(web["authorization_url"].(string))
	if err != nil || authorization.Host != "github.com" || authorization.Query().Get("code_challenge_method") != "S256" {
		t.Fatalf("web start: %v", web)
	}
	h.gh.challenge = authorization.Query().Get("code_challenge")
	complete := map[string]any{"version": 1, "login_id": web["login_id"], "state": strings.Repeat("b", 43), "code": "callback-code"}
	if code, _, _ := do(t, handler, "POST", "/v1/auth/web/complete", "", complete); code != 404 {
		t.Fatal("a wrong state was accepted")
	}
	complete["state"] = authorization.Query().Get("state")
	code, v, _ = do(t, handler, "POST", "/v1/auth/web/complete", "", complete)
	if code != 200 || v["state"] != "complete" || v["scope"] != "dashboard" {
		t.Fatalf("web complete: %d %v", code, v)
	}
	if code, _, _ := do(t, handler, "POST", "/v1/auth/web/complete", "", complete); code != 404 {
		t.Fatal("a web login completed twice")
	}
	if _, err := h.auth.Authenticate(t.Context(), "Bearer "+v["token"].(string)); err != ErrUnauthorized {
		t.Fatal("a dashboard session reached build authentication")
	}
}

func TestSessionStoreBounds(t *testing.T) {
	h := newHarness(t)
	var tokens []string
	for range MaxUserSessions + 2 {
		h.clock.Add(time.Second)
		tokens = append(tokens, h.session(t, h.login, "583231", ScopeCLI))
	}
	for i, token := range tokens {
		_, err := h.login.Authenticate(token, ScopeCLI)
		if (err == nil) != (i >= 2) {
			t.Fatalf("session %d: %v", i, err)
		}
	}
	h.clock.Add(time.Duration(h.policy.Access.GitHubLogin.Seconds()) * time.Second)
	if _, err := h.login.Authenticate(tokens[len(tokens)-1], ScopeCLI); err != ErrUnauthorized {
		t.Fatal("an expired session works")
	}
	if st, err := os.Stat(h.file); err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("store mode: %v %v", st, err)
	}
}

// A static token of a principal with policy Patches builds patches and opens
// build sessions; it owns them, and the principal is the patch authority.
// Another static token, a dashboard session and a workflow do not.
func TestPrincipalPatches(t *testing.T) {
	p := testPolicy(t)
	agent := p.Access.Principals["ci"]
	agent.Patches = true
	p.Access.Principals["agent"] = agent
	login := newHarness(t).newLogin(t, p)
	auth, err := NewAuthenticator(p, Credentials{Tokens: map[string]string{"ci": ciToken, "agent": strings.Repeat("a", 40)}}, login, newGitHubOIDC(*p.Access.GitHubOIDC, nil, time.Now))
	if err != nil {
		t.Fatal(err)
	}
	caller, err := auth.Authenticate(t.Context(), "Bearer "+strings.Repeat("a", 40))
	if err != nil || !caller.Patches || !caller.MayBuildPatches() || caller.Owner != "agent" {
		t.Fatalf("agent token: %+v %v", caller, err)
	}
	project := caller.Projects[0]
	if caller.AuthorizePatch(project, tauCommit) != nil || caller.AuthorizeSession(project) != nil {
		t.Fatal("the agent token may not build patches")
	}
	if a := string(caller.Authority(tauCommit, "p1")); !strings.Contains(a, `"principal":"agent"`) || !strings.Contains(a, `"revision_mode":"principal_patch"`) {
		t.Fatalf("authority %s", a)
	}
	if caller.Authority(tauCommit, "") != nil {
		t.Fatal("a commit build of a static token has an authority")
	}
	// A queued patch or session build of a principal that lost Patches does not start.
	if !auth.StillAllowed("agent", "agent", project, true) || !auth.StillAllowed("ci", "ci", project, false) || auth.StillAllowed("ci", "ci", project, true) {
		t.Fatal("StillAllowed ignores the Patches of the policy")
	}
	ci, _ := auth.Authenticate(t.Context(), "Bearer "+ciToken)
	dashboard := Caller{Kind: KindGitHubSession, Scope: ScopeDashboard, Projects: caller.Projects}
	workflow := Caller{Kind: KindGitHubOIDC, Projects: caller.Projects, Patches: true}
	for _, c := range []Caller{ci, dashboard, workflow} {
		if c.MayBuildPatches() || c.AuthorizePatch(project, tauCommit) == nil || c.AuthorizeSession(project) == nil {
			t.Fatalf("%s %s may build patches", c.Kind, c.Scope)
		}
	}
}
