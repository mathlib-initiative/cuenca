package identity

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/policy"
)

// GitHub login: a device-flow broker for command-line sessions, a web-flow
// broker with PKCE for dashboard sessions (only with the browser policy),
// and hash-only sessions. The GitHub device code, the client secret, the
// PKCE verifier and the GitHub user token never leave the server; the user
// token is dropped after one /user call. Pending logins live in memory.
const (
	maxPending     = 32
	maxWebPending  = 4096
	startLimit     = 20
	exchangeLimit  = 60
	limitWindow    = 60 * time.Second
	minInterval    = 5
	maxInterval    = 60
	maxDeviceSecs  = 1800
	slowDownStep   = 5
	retrySeconds   = 10
	webSeconds     = 600
	maxUpstream    = 64 << 10
	devicePath     = "/login/device/code"
	tokenPath      = "/login/oauth/access_token"
	userPath       = "/user"
	authorizeURL   = "https://github.com/login/oauth/authorize?"
	deviceGrant    = "urn:ietf:params:oauth:grant-type:device_code"
	upstreamWindow = 10 * time.Second
)

var (
	loginIDPattern  = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	sessionPattern  = regexp.MustCompile(`^` + SessionPrefix + `[A-Za-z0-9_-]{43}$`)
	userCodePattern = regexp.MustCompile(`^[A-Z0-9][A-Z0-9-]{3,15}$`)
	devicePattern   = regexp.MustCompile(`^[\x21-\x7e]{1,256}$`)
	codePattern     = regexp.MustCompile(`^[A-Za-z0-9._~-]{1,256}$`)
	githubLogin     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
)

// Broker outcomes that the handler maps to statuses.
var (
	errUnknownLogin = errors.New("unknown login")
	errNotOffered   = errors.New("not offered")
	errInvalid      = errors.New("invalid request")
	errLoginFailed  = errors.New("login failed")
)

// rateLimited asks the client to wait Interval seconds.
type rateLimited struct{ Interval int }

func (r rateLimited) Error() string { return "too many login requests" }

// LoginResult is the JSON reply of a login step.
type LoginResult map[string]any

type pending struct {
	deviceCode string
	scope      string
	expires    time.Time
	interval   int
	nextPoll   time.Time
	polling    bool
}

type webLogin struct {
	state    [32]byte
	verifier string
	expires  time.Time
}

// GitHubLogin is the login broker and the session authority.
type GitHubLogin struct {
	config    policy.GitHubLogin
	dashboard bool
	secret    string
	up        *upstream
	now       func() time.Time
	random    func() string
	store     *sessions

	mu       sync.Mutex
	pending  map[[32]byte]*pending
	web      map[[32]byte]webLogin
	inflight int
	// starts and exchanges count the device starts and the web code
	// exchanges of all callers: each one makes a call to GitHub.
	starts, exchanges recent
}

// NewGitHubLogin returns the broker of a validated policy's github_login.
// clientSecret is required exactly when the policy enables the browser
// flow. sessionFile is the private session store in the controller state.
func NewGitHubLogin(p policy.Policy, clientSecret, sessionFile string) (*GitHubLogin, error) {
	return newGitHubLogin(p, clientSecret, sessionFile, newUpstream(upstreamWindow, maxUpstream), time.Now, randomToken)
}

func newGitHubLogin(p policy.Policy, secret, file string, up *upstream, now func() time.Time, random func() string) (*GitHubLogin, error) {
	c := p.Access.GitHubLogin
	if c == nil {
		return nil, fmt.Errorf("the policy has no github_login")
	}
	if (c.Browser != nil) != (secret != "") {
		return nil, fmt.Errorf("the GitHub browser login and its client secret go together")
	}
	g := &GitHubLogin{config: *c, dashboard: p.Access.Observer != nil, secret: secret, up: up, now: now, random: random,
		pending: map[[32]byte]*pending{}, web: map[[32]byte]webLogin{}}
	// Revocation by policy also clears the stored sessions of removed users.
	store, err := openSessions(file, func(user string) bool { _, ok := c.Users[user]; return ok }, now().Unix())
	if err != nil {
		return nil, err
	}
	g.store = store
	return g, nil
}

func randomToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func (g *GitHubLogin) scopes() []string {
	if g.dashboard {
		return []string{ScopeCLI, ScopeDashboard}
	}
	return []string{ScopeCLI}
}

// PublicConfig is the reply of GET /v1/auth/config.
func (g *GitHubLogin) PublicConfig() LoginResult {
	return LoginResult{"version": 1, "provider": "github", "enabled": true, "client_id": g.config.ClientID, "scopes": g.scopes(), "browser": g.config.Browser != nil}
}

func (g *GitHubLogin) allowed(user, scope string) bool {
	grant, ok := g.config.Users[user]
	if !ok || !slices.Contains(g.scopes(), scope) {
		return false
	}
	if scope == ScopeCLI {
		return len(grant.Projects) > 0
	}
	return grant.Dashboard
}

// Allows reports whether a GitHub user may still build project.
func (g *GitHubLogin) Allows(user, project string) bool {
	grant, ok := g.config.Users[user]
	return ok && slices.Contains(grant.Projects, project)
}

// recent holds the times of the calls of the last limitWindow.
type recent []time.Time

// admit reports whether fewer than limit calls are in the window. The caller
// appends the time of a call that it makes.
func (r *recent) admit(now time.Time, limit int) error {
	*r = slices.DeleteFunc(*r, func(t time.Time) bool { return now.Sub(t) >= limitWindow })
	if len(*r) >= limit {
		return rateLimited{int(math.Ceil((limitWindow - now.Sub((*r)[0])).Seconds()))}
	}
	return nil
}

func (g *GitHubLogin) expire(now time.Time) {
	for k, p := range g.pending {
		if !p.polling && !now.Before(p.expires) {
			delete(g.pending, k)
		}
	}
}

// Start begins a device-flow login.
func (g *GitHubLogin) Start(ctx context.Context, scope string) (LoginResult, error) {
	// With the browser flow, only the web flow issues dashboard sessions.
	if !slices.Contains(g.scopes(), scope) || (scope == ScopeDashboard && g.config.Browser != nil) {
		return nil, errInvalid
	}
	g.mu.Lock()
	now := g.now()
	g.expire(now)
	if err := g.starts.admit(now, startLimit); err != nil {
		g.mu.Unlock()
		return nil, err
	}
	if len(g.pending)+g.inflight >= maxPending {
		g.mu.Unlock()
		return nil, rateLimited{retrySeconds}
	}
	g.starts = append(g.starts, now)
	g.inflight++
	g.mu.Unlock()

	var entry *pending
	var loginID string
	defer func() {
		g.mu.Lock()
		g.inflight--
		if entry != nil {
			g.pending[digest(loginID)] = entry
		}
		g.mu.Unlock()
	}()
	device, err := g.deviceCode(ctx)
	if err != nil {
		return nil, err
	}
	loginID = g.random()
	if !loginIDPattern.MatchString(loginID) {
		return nil, ErrUnavailable
	}
	now = g.now()
	entry = &pending{deviceCode: device.code, scope: scope, expires: now.Add(time.Duration(device.expires) * time.Second),
		interval: device.interval, nextPoll: now.Add(time.Duration(device.interval) * time.Second)}
	return LoginResult{"version": 1, "state": "pending", "login_id": loginID, "user_code": device.userCode,
		"verification_uri": device.uri, "expires_in": device.expires, "interval": device.interval}, nil
}

func (g *GitHubLogin) waiting(p *pending, now time.Time) LoginResult {
	wait := max(p.nextPoll.Sub(now).Seconds(), float64(p.interval))
	return LoginResult{"version": 1, "state": "pending", "interval": max(1, int(math.Ceil(wait))),
		"expires_in": max(0, int(math.Ceil(p.expires.Sub(now).Seconds())))}
}

// Poll advances a device-flow login. At most one poll talks to GitHub for a
// login at a time, never faster than its interval.
func (g *GitHubLogin) Poll(ctx context.Context, loginID string) (LoginResult, error) {
	if !loginIDPattern.MatchString(loginID) {
		return nil, errUnknownLogin
	}
	key := digest(loginID)
	g.mu.Lock()
	now := g.now()
	p := g.pending[key]
	switch {
	case p == nil:
		g.mu.Unlock()
		return nil, errUnknownLogin
	case p.polling:
		defer g.mu.Unlock()
		return g.waiting(p, now), nil
	case !now.Before(p.expires):
		delete(g.pending, key)
		g.mu.Unlock()
		return LoginResult{"version": 1, "state": "expired"}, nil
	case now.Before(p.nextPoll):
		defer g.mu.Unlock()
		return g.waiting(p, now), nil
	}
	g.expire(now)
	p.polling = true
	g.mu.Unlock()

	settle := func() { g.mu.Lock(); delete(g.pending, key); g.mu.Unlock() }
	outcome, value, err := g.pollUpstream(ctx, p.deviceCode)
	if err != nil {
		g.mu.Lock()
		p.polling = false
		p.nextPoll = g.now().Add(time.Duration(p.interval) * time.Second)
		g.mu.Unlock()
		return nil, err
	}
	switch outcome {
	case "pending", "slow_down":
		g.mu.Lock()
		defer g.mu.Unlock()
		if outcome == "slow_down" {
			p.interval = min(maxInterval, max(p.interval+slowDownStep, value.(int)))
		}
		p.polling = false
		now := g.now()
		p.nextPoll = now.Add(time.Duration(p.interval) * time.Second)
		return g.waiting(p, now), nil
	case "token":
	default:
		settle()
		return LoginResult{"version": 1, "state": outcome}, nil
	}
	// GitHub consumed the device code; this login ends whatever happens next.
	defer settle()
	user, login, err := g.user(ctx, value.(string))
	if err != nil {
		return LoginResult{"version": 1, "state": "failed"}, nil
	}
	if !g.allowed(user, p.scope) {
		return LoginResult{"version": 1, "state": "denied"}, nil
	}
	return g.issue(user, login, p.scope), nil
}

// WebStart returns a GitHub authorization URL for one dashboard login. It
// makes no call to GitHub, so it refuses no caller: when maxWebPending logins
// are pending, the new one replaces the oldest.
func (g *GitHubLogin) WebStart(redirectURI string) (LoginResult, error) {
	if g.config.Browser == nil {
		return nil, errNotOffered
	}
	if redirectURI != g.config.Browser.CallbackURL {
		return nil, errInvalid
	}
	loginID, state, verifier := g.random(), g.random(), g.random()
	if !loginIDPattern.MatchString(loginID) || !loginIDPattern.MatchString(state) || !loginIDPattern.MatchString(verifier) ||
		loginID == state || state == verifier || loginID == verifier {
		return nil, ErrUnavailable
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	var oldest [32]byte
	for k, w := range g.web {
		if !now.Before(w.expires) {
			delete(g.web, k)
		} else if first, ok := g.web[oldest]; !ok || w.expires.Before(first.expires) {
			oldest = k
		}
	}
	if len(g.web) >= maxWebPending {
		delete(g.web, oldest)
	}
	g.web[digest(loginID)] = webLogin{state: digest(state), verifier: verifier, expires: now.Add(webSeconds * time.Second)}
	challenge := sha256.Sum256([]byte(verifier))
	query := url.Values{"client_id": {g.config.ClientID}, "redirect_uri": {redirectURI}, "state": {state},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])}, "code_challenge_method": {"S256"}}
	return LoginResult{"version": 1, "state": "pending", "login_id": loginID, "expires_in": webSeconds, "authorization_url": authorizeURL + query.Encode()}, nil
}

// WebComplete exchanges one callback code. The login ends with this call,
// whatever its result, unless the state is wrong or the limit refuses it.
func (g *GitHubLogin) WebComplete(ctx context.Context, loginID, state, code string) (LoginResult, error) {
	if g.config.Browser == nil {
		return nil, errNotOffered
	}
	if !codePattern.MatchString(code) {
		return nil, errInvalid
	}
	if !loginIDPattern.MatchString(loginID) || !loginIDPattern.MatchString(state) {
		return nil, errUnknownLogin
	}
	key := digest(loginID)
	g.mu.Lock()
	w, ok := g.web[key]
	if ok && !g.now().Before(w.expires) {
		delete(g.web, key)
		ok = false
	}
	// A wrong state does not end the login: only the cookie holder knows the ID.
	if wantState := digest(state); !ok || !hmac.Equal(w.state[:], wantState[:]) {
		g.mu.Unlock()
		return nil, errUnknownLogin
	}
	// A refused exchange keeps the login, so the browser can try again.
	now := g.now()
	if err := g.exchanges.admit(now, exchangeLimit); err != nil {
		g.mu.Unlock()
		return nil, err
	}
	g.exchanges = append(g.exchanges, now)
	delete(g.web, key)
	g.mu.Unlock()
	token, err := g.exchange(ctx, code, w.verifier)
	if errors.Is(err, errLoginFailed) {
		return LoginResult{"version": 1, "state": "failed"}, nil
	}
	if err != nil {
		return nil, err
	}
	user, login, err := g.user(ctx, token)
	if errors.Is(err, errLoginFailed) {
		return LoginResult{"version": 1, "state": "failed"}, nil
	}
	if err != nil {
		return nil, err
	}
	if !g.allowed(user, ScopeDashboard) {
		return LoginResult{"version": 1, "state": "denied"}, nil
	}
	return g.issue(user, login, ScopeDashboard), nil
}

func (g *GitHubLogin) issue(user, login, scope string) LoginResult {
	token := SessionPrefix + g.random()
	if !sessionPattern.MatchString(token) {
		return LoginResult{"version": 1, "state": "failed"}
	}
	now := g.now().Unix()
	expires := now + int64(g.config.Seconds())
	if err := g.store.create(token, session{UserID: user, Login: login, Scope: scope, Created: now, Expires: expires}, now); err != nil {
		// GitHub consumed the code, so this login cannot be retried.
		return LoginResult{"version": 1, "state": "failed"}
	}
	return LoginResult{"version": 1, "state": "complete", "token_type": "Bearer", "token": token, "scope": scope,
		"expires_at": expires, "owner": OwnerPrefix + user, "user": GitHubUser{ID: user, Login: login}}
}

// Authenticate returns the caller of a session token whose scope is one of
// scopes, checked against the loaded policy.
func (g *GitHubLogin) Authenticate(token string, scopes ...string) (Caller, error) {
	if !sessionPattern.MatchString(token) {
		return Caller{}, ErrUnauthorized
	}
	s, ok := g.store.lookup(token, g.now().Unix())
	if !ok || !slices.Contains(scopes, s.Scope) || !g.allowed(s.UserID, s.Scope) {
		return Caller{}, ErrUnauthorized
	}
	projects := []string{}
	if s.Scope == ScopeCLI {
		projects = slices.Clone(g.config.Users[s.UserID].Projects)
		slices.Sort(projects)
	}
	return Caller{Kind: KindGitHubSession, Principal: g.config.Principal, Owner: OwnerPrefix + s.UserID, Projects: projects,
		Scope: s.Scope, User: &GitHubUser{ID: s.UserID, Login: s.Login}, ExpiresAt: time.Unix(s.Expires, 0)}, nil
}

// Introspect is the reply of GET /v1/auth/session for a session of either scope.
func (g *GitHubLogin) Introspect(token string) (LoginResult, error) {
	c, err := g.Authenticate(token, ScopeCLI, ScopeDashboard)
	if err != nil {
		return nil, err
	}
	return LoginResult{"version": 1, "provider": "github", "scope": c.Scope, "owner": c.Owner, "user": c.User,
		"projects": c.Projects, "dashboard": c.Scope == ScopeDashboard, "expires_at": c.ExpiresAt.Unix()}, nil
}

// Logout deletes a session.
func (g *GitHubLogin) Logout(token string) (LoginResult, error) {
	if !sessionPattern.MatchString(token) {
		return nil, ErrUnauthorized
	}
	if err := g.store.remove(token); err != nil {
		return nil, ErrUnavailable
	}
	return LoginResult{"version": 1, "state": "logged_out"}, nil
}

// GitHub exchanges. Replies are checked field by field; no reply text
// reaches an error or a client.

type deviceCode struct {
	code, userCode, uri string
	expires, interval   int
}

func (g *GitHubLogin) deviceCode(ctx context.Context) (deviceCode, error) {
	var d deviceCode
	status, data, err := g.up.call(ctx, loginHost, "POST", devicePath, url.Values{"client_id": {g.config.ClientID}}, nil)
	v := object(data)
	if err != nil || status != 200 || v == nil {
		return d, ErrUnavailable
	}
	d.code, _ = v["device_code"].(string)
	d.userCode, _ = v["user_code"].(string)
	d.uri, _ = v["verification_uri"].(string)
	expires, ok1 := integer(v["expires_in"])
	interval, ok2 := int64(minInterval), true
	if raw, present := v["interval"]; present {
		interval, ok2 = integer(raw)
	}
	if !devicePattern.MatchString(d.code) || !userCodePattern.MatchString(d.userCode) || !verificationURI(d.uri) ||
		!ok1 || expires < 1 || expires > maxDeviceSecs || !ok2 || interval < 0 || interval > maxInterval {
		return d, ErrUnavailable
	}
	d.expires, d.interval = int(expires), max(minInterval, int(interval))
	return d, nil
}

func verificationURI(s string) bool {
	u, err := url.Parse(s)
	return err == nil && len(s) <= 256 && devicePattern.MatchString(s) && u.Scheme == "https" && u.Host == loginHost &&
		u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
}

// pollUpstream returns pending, slow_down (with an interval), denied,
// expired, failed, or token (with the user token).
func (g *GitHubLogin) pollUpstream(ctx context.Context, code string) (string, any, error) {
	status, data, err := g.up.call(ctx, loginHost, "POST", tokenPath, url.Values{"client_id": {g.config.ClientID}, "device_code": {code}, "grant_type": {deviceGrant}}, nil)
	if err != nil || status == 429 || status >= 500 {
		return "", nil, ErrUnavailable
	}
	v := object(data)
	if status != 200 || v == nil {
		return "failed", nil, nil
	}
	switch v["error"] {
	case nil:
	case "authorization_pending":
		return "pending", nil, nil
	case "slow_down":
		interval, ok := integer(v["interval"])
		if !ok || interval < 1 || interval > maxInterval {
			interval = 0
		}
		return "slow_down", int(interval), nil
	case "expired_token":
		return "expired", nil, nil
	case "access_denied":
		return "denied", nil, nil
	default:
		return "failed", nil, nil
	}
	token, ok := bearerToken(v)
	if !ok {
		return "failed", nil, nil
	}
	return "token", token, nil
}

func bearerToken(v map[string]any) (string, bool) {
	token, _ := v["access_token"].(string)
	kind := "bearer"
	if raw, present := v["token_type"]; present {
		s, _ := raw.(string)
		kind = strings.ToLower(s)
	}
	return token, len(token) >= 1 && len(token) <= 2048 && printableClaim(token) && kind == "bearer"
}

func (g *GitHubLogin) exchange(ctx context.Context, code, verifier string) (string, error) {
	status, data, err := g.up.call(ctx, loginHost, "POST", tokenPath, url.Values{"client_id": {g.config.ClientID}, "client_secret": {g.secret},
		"code": {code}, "redirect_uri": {g.config.Browser.CallbackURL}, "code_verifier": {verifier}}, nil)
	if err != nil || status == 429 || status >= 500 {
		return "", ErrUnavailable
	}
	v := object(data)
	if status != 200 || v == nil || v["error"] != nil {
		return "", errLoginFailed
	}
	token, ok := bearerToken(v)
	if !ok {
		return "", errLoginFailed
	}
	return token, nil
}

// user returns the numeric ID and login of a GitHub user token.
func (g *GitHubLogin) user(ctx context.Context, token string) (string, string, error) {
	status, data, err := g.up.call(ctx, apiHost, "GET", userPath, nil, map[string]string{
		"Accept": "application/vnd.github+json", "Authorization": "Bearer " + token, "X-GitHub-Api-Version": "2022-11-28"})
	if err != nil {
		return "", "", ErrUnavailable
	}
	v := object(data)
	if status != 200 || v == nil {
		return "", "", errLoginFailed
	}
	id, ok := integer(v["id"])
	login, _ := v["login"].(string)
	user := fmt.Sprint(id)
	if !ok || !policy.ValidUserID(user) || !githubLogin.MatchString(login) {
		return "", "", errLoginFailed
	}
	return user, login, nil
}
