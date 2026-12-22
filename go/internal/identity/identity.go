// Package identity authenticates the callers of the public request API and
// serves the GitHub login routes.
//
// A Caller is one of three kinds, each bounded by a principal of the project
// policy (go/internal/policy):
//
//   - a static bearer token of a configured principal;
//   - a GitHub user session ("cuenca_gh_..."), issued by the device flow for
//     the command line or by the web flow for the dashboard;
//   - a GitHub Actions OIDC token of a configured workflow.
//
// Authority always comes from the loaded policy: removing a user or a
// project revokes existing sessions and hides older requests. Errors carry
// fixed text and never an upstream reply, a token or a claim value.
package identity

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/policy"
)

// Sentinel errors. Callers map them to HTTP statuses: 401, 503 and 403.
var (
	ErrUnauthorized = errors.New("unauthorized")
	ErrUnavailable  = errors.New("authentication temporarily unavailable")
	ErrForbidden    = errors.New("source is not authorized for this caller")
)

// Kind names how a caller authenticated.
type Kind string

const (
	KindToken         Kind = "token"
	KindGitHubOIDC    Kind = "github_oidc"
	KindGitHubSession Kind = "github_session"
)

// Session scopes.
const (
	ScopeCLI       = "cli"
	ScopeDashboard = "dashboard"
)

// SessionPrefix starts every GitHub session token.
const SessionPrefix = "cuenca_gh_"

// OwnerPrefix starts the request owner of a GitHub user.
const OwnerPrefix = "github:user:"

// GitHubUser is the GitHub account of a session.
type GitHubUser struct {
	ID    string `json:"id"`
	Login string `json:"login"`
}

// Caller is the authenticated identity of one API request. It never holds a
// token.
type Caller struct {
	Kind Kind
	// Principal is the policy principal that bounds the caller.
	Principal string
	// Owner owns the requests the caller creates and is the only caller,
	// with the same principal, that may read them: the principal name, a
	// "gh-<50 hex>" workflow run or "github:user:<id>".
	Owner string
	// Projects are the effective projects, sorted.
	Projects []string
	// Commit, when set, is the only commit the caller may build (the signed
	// caller SHA of a caller_sha workflow).
	Commit string
	// RevisionMode is the workflow's mode (OIDC callers only).
	RevisionMode string
	// Scope is "cli" or "dashboard" (sessions only).
	Scope string
	// User is the GitHub account (sessions only).
	User *GitHubUser
	// Actions is the signed workflow run evidence (OIDC callers only).
	Actions map[string]string
	// ExpiresAt is the session expiry (sessions only).
	ExpiresAt time.Time
	// Patches: a static token of a principal with policy Patches (tokens
	// only).
	Patches bool
}

// MayBuildPatches reports whether the caller is of a kind that builds
// patches and opens build sessions: a command-line GitHub login, or the
// static token of a principal with policy Patches.
func (c Caller) MayBuildPatches() bool {
	return c.Kind == KindGitHubSession && c.Scope == ScopeCLI || c.Kind == KindToken && c.Patches
}

// Authorize checks that the caller may build commit of project. The commit
// must be a full lowercase SHA-1.
func (c Caller) Authorize(project, commit string) error {
	if !commitPattern(commit) || !slices.Contains(c.Projects, project) {
		return ErrForbidden
	}
	if c.Kind == KindGitHubSession && c.Scope != ScopeCLI {
		return ErrForbidden
	}
	if c.Commit != "" && commit != c.Commit {
		return ErrForbidden
	}
	return nil
}

// AuthorizePatch checks that the caller may build a patch of commit of
// project (Request.Patch). Only an onboarded GitHub user with a command-line
// session, or the token of a principal with policy Patches, may
// (MayBuildPatches). Another static token and a workflow build only the
// commits that they name.
func (c Caller) AuthorizePatch(project, commit string) error {
	if !c.MayBuildPatches() {
		return ErrForbidden
	}
	return c.Authorize(project, commit)
}

// AuthorizeSession checks that the caller may open a build session of
// project. A session builds patches, so the rule of AuthorizePatch applies.
func (c Caller) AuthorizeSession(project string) error {
	if !c.MayBuildPatches() || !slices.Contains(c.Projects, project) {
		return ErrForbidden
	}
	return nil
}

// MayRead reports whether the caller may read, cancel or export a request
// that principal and owner created for project. A project that the policy
// no longer grants hides the request.
func (c Caller) MayRead(principal, owner, project string) bool {
	if c.Kind == KindGitHubSession && c.Scope != ScopeCLI {
		return false
	}
	return principal == c.Principal && owner == c.Owner && slices.Contains(c.Projects, project)
}

// Authority is the evidence that the controller stores with a request that
// this caller created for commit and patch (empty without a patch). A
// session names the user; a workflow names its signed run, and the source
// authority names the server policy that chose the commit when GitHub did
// not sign it. A static token has none, except for a patch: then the
// principal is the authority.
func (c Caller) Authority(commit, patch string) json.RawMessage {
	value := map[string]any{}
	switch c.Kind {
	case KindGitHubSession:
		value["github_user"] = c.User
		source := map[string]string{"revision_mode": "github_user", "commit": commit}
		if patch != "" {
			source["revision_mode"], source["patch"] = "github_user_patch", patch
		}
		value["source_authority"] = source
	case KindGitHubOIDC:
		value["github_actions"] = c.Actions
		if c.RevisionMode != policy.CallerSHA {
			value["source_authority"] = map[string]string{"revision_mode": c.RevisionMode, "commit": commit}
		}
	case KindToken:
		if patch == "" {
			return nil
		}
		value["principal"] = c.Principal
		value["source_authority"] = map[string]string{"revision_mode": "principal_patch", "commit": commit, "patch": patch}
	default:
		return nil
	}
	data, _ := json.Marshal(value)
	return data
}

func commitPattern(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func digest(s string) [sha256.Size]byte { return sha256.Sum256([]byte(s)) }

// Credentials are the runtime secrets of static callers, by principal name.
// They come from the controller's credential files, never from the policy.
type Credentials struct {
	// Tokens maps a policy principal to its bearer token.
	Tokens map[string]string
}

// Authenticator authenticates the public request routes.
type Authenticator struct {
	policy policy.Policy
	tokens map[[sha256.Size]byte]string
	login  *GitHubLogin
	oidc   *GitHubOIDC
}

// NewAuthenticator checks the credentials against the policy. login and
// oidc may be nil; each must have been built from the same policy.
func NewAuthenticator(p policy.Policy, c Credentials, login *GitHubLogin, oidc *GitHubOIDC) (*Authenticator, error) {
	a := &Authenticator{policy: p, tokens: map[[sha256.Size]byte]string{}, login: login, oidc: oidc}
	for principal, token := range c.Tokens {
		if _, ok := p.Principal(principal); !ok {
			return nil, fmt.Errorf("credential for unknown principal %q", principal)
		}
		if !validToken(token) || strings.HasPrefix(token, SessionPrefix) {
			return nil, fmt.Errorf("principal %q needs a token of at least 32 printable characters", principal)
		}
		key := digest("Bearer " + token)
		if _, taken := a.tokens[key]; taken {
			return nil, fmt.Errorf("two principals share one token")
		}
		a.tokens[key] = principal
	}
	if (p.Access.GitHubLogin != nil) != (login != nil) || (p.Access.GitHubOIDC != nil) != (oidc != nil) {
		return nil, fmt.Errorf("GitHub login and OIDC authenticators must match the policy")
	}
	return a, nil
}

func validToken(token string) bool {
	if len(token) < 32 || len(token) > 4096 {
		return false
	}
	for i := 0; i < len(token); i++ {
		if token[i] < 33 || token[i] > 126 {
			return false
		}
	}
	return true
}

// Login returns the GitHub login broker, or nil.
func (a *Authenticator) Login() *GitHubLogin { return a.login }

// Authenticate resolves an Authorization header value in a fixed order:
// static token, command-line GitHub session, GitHub Actions OIDC. Dashboard
// sessions are refused.
func (a *Authenticator) Authenticate(ctx context.Context, authorization string) (Caller, error) {
	key := digest(authorization)
	if principal, ok := a.tokens[key]; ok {
		p, _ := a.policy.Principal(principal)
		projects := slices.Clone(p.Projects)
		slices.Sort(projects)
		return Caller{Kind: KindToken, Principal: principal, Owner: principal, Projects: projects, Patches: p.Patches}, nil
	}
	token, ok := strings.CutPrefix(authorization, "Bearer ")
	if !ok {
		return Caller{}, ErrUnauthorized
	}
	if strings.HasPrefix(token, SessionPrefix) {
		if a.login == nil {
			return Caller{}, ErrUnauthorized
		}
		return a.login.Authenticate(token, ScopeCLI)
	}
	if a.oidc == nil {
		return Caller{}, ErrUnauthorized
	}
	return a.oidc.Verify(ctx, token)
}

// StillAllowed reports whether the policy still lets the owner of a request
// build its project; patches is true for a patch build or a session build.
// The controller checks it before preparation and before placement; GitHub
// users can be revoked between submission and start, and a principal can
// lose its Patches.
func (a *Authenticator) StillAllowed(principal, owner, project string, patches bool) bool {
	p, ok := a.policy.Principal(principal)
	if !ok || !slices.Contains(p.Projects, project) {
		return false
	}
	if user, ok := strings.CutPrefix(owner, OwnerPrefix); ok {
		return a.login != nil && a.login.Allows(user, project)
	}
	return !patches || p.Patches
}
