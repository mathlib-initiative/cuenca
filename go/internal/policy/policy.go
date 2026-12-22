// Package policy is the one typed project policy of a Cuenca deployment:
// which repositories build, with which limits, where their
// native caches go, and who may submit, read or observe them.
//
// The file holds no secret. Credentials (token files, the GitHub client
// secret, bucket credentials) and machine inventory stay in each service's
// runtime configuration. The controller loads the whole policy; every other
// service receives a restricted view (views.go) that carries no access data.
//
// Native Lake caching, native worker caches and Lake's critical-path
// scheduler are the supported build path, so the policy has no switch for
// them.
package policy

import (
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/mathlib-initiative/cuenca/go/internal/frontend"
)

// Version is the policy file format.
const Version = 1

// Bounds of a policy.
const (
	MaxPrincipals        = 64
	MaxUsers             = 256
	maxPolicyBytes       = 1 << 20
	MinSessionSeconds    = 600
	MaxSessionSeconds    = 7 * 86400
	DefaultSessionSecond = 12 * 3600
)

// Revision modes of a GitHub Actions workflow policy.
const (
	// CallerSHA builds only the commit that GitHub signed (the token's sha).
	CallerSHA = "caller_sha"
	// RequestedCommit lets the trusted workflow choose a full commit of the
	// project's configured repository. GitHub does not sign that commit.
	RequestedCommit = "requested_commit"
)

// Runtime log selections of a project.
const (
	RuntimeLogsFailures = "failures"
	RuntimeLogsAlways   = "always"
	RuntimeLogsNever    = "never"
)

// Policy is the operator's policy file.
type Policy struct {
	Version  int                `json:"version"`
	Projects map[string]Project `json:"projects"`
	Access   Access             `json:"access"`
}

// Project selects one Lake package in a repository.
type Project struct {
	// Repository is https://github.com/OWNER/REPO, optionally with ".git".
	// Every request of the project builds a commit of this repository.
	// Write OWNER and REPO in GitHub's canonical letter case. GitHub URLs
	// ignore case, so another case still fetches, but the cache scope
	// OWNER/REPO keeps the case as written, and object keys and cache
	// readers compare it exactly: another case selects an empty scope.
	Repository string `json:"repository"`
	PackageDir string `json:"package_dir"`
	Prepare    string `json:"prepare"`
	Cache      Cache  `json:"cache"`
	Build      Build  `json:"build"`
}

// Cache is the project's native cache publication. Its object scope is
// OWNER/REPO of the repository (Project.Scope).
type Cache struct {
	// RevisionMaps publishes one revision map per request commit:
	// revisions/<scope>[/pt/<platform>][/tc/<toolchain>]/<commit>.jsonl.
	RevisionMaps bool `json:"revision_maps"`
	// PlatformIndependent omits the platform component of revision keys. It
	// needs RevisionMaps.
	PlatformIndependent bool `json:"platform_independent"`
}

// Build selects the frontend and bounds the attempts of a project. Requests
// cannot change it.
type Build struct {
	// Frontend selects the build command. Omission selects the default driver.
	Frontend frontend.Name `json:"frontend,omitempty"`
	// DeadlineSeconds is the deadline of one attempt.
	DeadlineSeconds int `json:"deadline_seconds"`
	// RemoteWorkers is the number of worker hosts an attempt asks for.
	RemoteWorkers int `json:"remote_workers"`
	// WorkerSlots caps the compiler slots per worker host; 0 uses each
	// host's capacity.
	WorkerSlots int `json:"worker_slots,omitempty"`
	// RuntimeLogs selects the attempts whose runtime logs are kept:
	// "failures" (default), "always" or "never".
	RuntimeLogs string `json:"runtime_logs,omitempty"`
}

// Access is every authority over requests. Each kind of caller is bounded
// by a principal; the principal's credential lives in the controller's
// runtime configuration, by principal name.
type Access struct {
	Principals  map[string]Principal `json:"principals"`
	GitHubOIDC  *GitHubOIDC          `json:"github_oidc,omitempty"`
	GitHubLogin *GitHubLogin         `json:"github_login,omitempty"`
	Observer    *Observer            `json:"observer,omitempty"`
}

// Principal is one configured caller class.
type Principal struct {
	// Projects lists the projects the principal may build and read.
	Projects []string `json:"projects"`
	// Priority is the placement class of its requests, from 0 to 9; a
	// higher class is placed first.
	Priority int `json:"priority,omitempty"`
	// Patches lets the principal's static token build patches and open
	// build sessions, as a command-line GitHub login does: for an agent or
	// a load generator that has no GitHub login. The principal owns its
	// requests and sessions. A workflow (GitHub OIDC) of the principal does
	// not get it.
	Patches bool `json:"patches,omitempty"`
}

// GitHubOIDC admits GitHub Actions workflow runs by their OIDC token.
type GitHubOIDC struct {
	// Audience is the exact single audience of accepted tokens.
	Audience string `json:"audience"`
	// Projects maps a project to the one workflow identity that builds it.
	Projects map[string]Workflow `json:"projects"`
}

// Workflow is the exact GitHub Actions identity of one project's builds.
type Workflow struct {
	// Principal bounds the run; it must allow the project.
	Principal         string `json:"principal"`
	Repository        string `json:"repository"`
	RepositoryID      string `json:"repository_id"`
	RepositoryOwnerID string `json:"repository_owner_id"`
	// Ref is the branch ref of the caller run, refs/heads/NAME.
	Ref string `json:"ref"`
	// WorkflowRef is OWNER/REPO/.github/workflows/FILE@Ref of the caller.
	WorkflowRef string `json:"workflow_ref"`
	// JobWorkflowRef is the reusable workflow, pinned by a full commit.
	JobWorkflowRef string `json:"job_workflow_ref"`
	// RevisionMode is CallerSHA (default) or RequestedCommit.
	RevisionMode string `json:"revision_mode,omitempty"`
}

// Mode returns the effective revision mode.
func (w Workflow) Mode() string {
	if w.RevisionMode == "" {
		return CallerSHA
	}
	return w.RevisionMode
}

// JobWorkflowSHA is the commit that pins the reusable workflow.
func (w Workflow) JobWorkflowSHA() string {
	_, sha, _ := strings.Cut(w.JobWorkflowRef, "@")
	return sha
}

// GitHubLogin admits allowlisted GitHub users through the device flow
// (command-line sessions) and, with Browser, the web flow (dashboard
// builds). The client secret is a runtime credential, not policy.
type GitHubLogin struct {
	ClientID string `json:"client_id"`
	// Principal bounds every user; a user's projects are a subset of it.
	Principal string `json:"principal"`
	// SessionSeconds is the lifetime of an issued session (default 12 h).
	SessionSeconds int `json:"session_seconds,omitempty"`
	// Users maps a numeric GitHub user ID to its grant.
	Users   map[string]User `json:"users"`
	Browser *Browser        `json:"browser,omitempty"`
}

// Seconds returns the effective session lifetime.
func (g GitHubLogin) Seconds() int {
	if g.SessionSeconds == 0 {
		return DefaultSessionSecond
	}
	return g.SessionSeconds
}

// User is one GitHub user's grant.
type User struct {
	// Projects are the projects a command-line session may build and read.
	Projects []string `json:"projects"`
	// Dashboard allows dashboard sessions, which only observe.
	Dashboard bool `json:"dashboard"`
}

// Browser enables the web login flow for the dashboard.
type Browser struct {
	// CallbackURL is the canonical https://HOST[:PORT]/auth/callback.
	CallbackURL string `json:"callback_url"`
}

// Observer is the read-only observation scope.
type Observer struct {
	Projects []string `json:"projects"`
}

// scopePattern is the OWNER/REPO form of a GitHub repository.
const scopePattern = `[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9][A-Za-z0-9_.-]{0,99}`

var (
	nameRE       = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,53}$`)
	scopeRE      = regexp.MustCompile(`^` + scopePattern + `$`)
	repositoryRE = regexp.MustCompile(`^https://github\.com/(` + scopePattern + `)$`)
	toolchainRE  = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+:[A-Za-z0-9_.-]+$`)
	ghRepoRE     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9_.-]{1,100}$`)
	workflowRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9_.-]{1,100}/\.github/workflows/[A-Za-z0-9_.-]+\.ya?ml$`)
	numberRE     = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
	branchRE     = regexp.MustCompile(`^refs/heads/[A-Za-z0-9][A-Za-z0-9/_-]{0,127}$`)
	shaRE        = regexp.MustCompile(`^[a-f0-9]{40}$`)
	clientIDRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	printableRE  = regexp.MustCompile(`^[\x21-\x7e]{1,512}$`)
)

// ValidName reports whether s is a project or principal name.
func ValidName(s string) bool { return nameRE.MatchString(s) }

// ValidUserID reports whether s is a numeric GitHub user ID.
func ValidUserID(s string) bool { return numberRE.MatchString(s) }

// Load reads and validates a policy file.
func Load(path string) (Policy, error) {
	f, err := os.Open(path)
	if err != nil {
		return Policy{}, err
	}
	defer f.Close()
	data, err := readBounded(f, maxPolicyBytes)
	if err != nil {
		return Policy{}, fmt.Errorf("%s: %w", path, err)
	}
	p, err := Parse(data)
	if err != nil {
		return Policy{}, fmt.Errorf("%s: %w", path, err)
	}
	return p, nil
}

// Parse decodes a policy strictly (no unknown fields, no duplicate keys,
// one value) and validates it.
func Parse(data []byte) (Policy, error) {
	var p Policy
	if err := Decode(data, &p); err != nil {
		return p, err
	}
	return p, p.Validate()
}

// Scope returns the native cache scope OWNER/REPO of the repository, as
// written there; "" for an invalid repository.
func (p Project) Scope() string { return repositoryScope(p.Repository) }

func repositoryScope(repository string) string {
	m := repositoryRE.FindStringSubmatch(repository)
	if m == nil {
		return ""
	}
	if scope := strings.TrimSuffix(m[1], ".git"); validScope(scope) {
		return scope
	}
	return ""
}

// validScope reports whether s is a cache scope OWNER/REPO. A scope never
// ends in ".git": the repository's suffix is not part of it.
func validScope(s string) bool {
	return scopeRE.MatchString(s) && !strings.HasSuffix(s, ".git")
}

// RepositoryURL returns the repository without a ".git" suffix, the form of
// GitHub's own repository URL.
func (p Project) RepositoryURL() string {
	return strings.TrimSuffix(p.Repository, ".git")
}

// RuntimeLogMode returns the effective runtime log selection.
func (b Build) RuntimeLogMode() string {
	if b.RuntimeLogs == "" {
		return RuntimeLogsFailures
	}
	return b.RuntimeLogs
}

// ToolchainKey is Lake's revision-key form of a toolchain
// (leanprover/lean4:v4.1.0 becomes leanprover--lean4---v4.1.0).
func ToolchainKey(toolchain string) string {
	return strings.ReplaceAll(strings.ReplaceAll(toolchain, "/", "--"), ":", "---")
}

// validSource checks what preparation resolves from a project: its
// repository.
func validSource(repository string) error {
	if repositoryScope(repository) == "" {
		return fmt.Errorf("repository must be https://github.com/OWNER/REPO")
	}
	return nil
}

// validCache checks the revision publication flags of a project.
func validCache(c Cache) error {
	if c.PlatformIndependent && !c.RevisionMaps {
		return fmt.Errorf("platform_independent needs revision_maps")
	}
	return nil
}

func validLayout(dir, mode string) bool {
	if mode != "locked" && mode != "post_update" {
		return false
	}
	if dir == "." {
		return true
	}
	if !fs.ValidPath(dir) || strings.ContainsAny(dir, "\\:") || strings.IndexFunc(dir, unicode.IsControl) >= 0 {
		return false
	}
	for s := range strings.SplitSeq(dir, "/") {
		switch s {
		case ".git", ".lake", ".lake-cuenca-attempt":
			return false
		}
	}
	return true
}

func validProject(name string, p Project) error {
	if !validLayout(p.PackageDir, p.Prepare) {
		return fmt.Errorf("project %q needs a clean package_dir and prepare locked or post_update", name)
	}
	if err := validSource(p.Repository); err != nil {
		return fmt.Errorf("project %q: %w", name, err)
	}
	if err := validCache(p.Cache); err != nil {
		return fmt.Errorf("project %q: %w", name, err)
	}
	b := p.Build
	if err := b.Frontend.Validate(); err != nil {
		return fmt.Errorf("project %q: %w", name, err)
	}
	if b.DeadlineSeconds < 60 || b.DeadlineSeconds > 24*3600 || b.RemoteWorkers < 0 || b.RemoteWorkers > 64 || b.WorkerSlots < 0 || b.WorkerSlots > 1024 {
		return fmt.Errorf("project %q: deadline_seconds must be 60-86400, remote_workers 0-64 and worker_slots 0-1024", name)
	}
	switch b.RuntimeLogMode() {
	case RuntimeLogsFailures, RuntimeLogsAlways, RuntimeLogsNever:
	default:
		return fmt.Errorf("project %q: runtime_logs must be failures, always or never", name)
	}
	return nil
}

// projectList checks a list of unique configured project names.
func (p Policy) projectList(what string, list []string, minimum int) error {
	if len(list) < minimum {
		return fmt.Errorf("%s needs at least %d project", what, minimum)
	}
	seen := map[string]bool{}
	for _, name := range list {
		if _, ok := p.Projects[name]; !ok || seen[name] {
			return fmt.Errorf("%s names an unknown or repeated project %q", what, name)
		}
		seen[name] = true
	}
	return nil
}

// Validate checks every field and every cross reference.
func (p Policy) Validate() error {
	if p.Version != Version {
		return fmt.Errorf("policy version must be %d", Version)
	}
	if len(p.Projects) == 0 {
		return fmt.Errorf("policy needs at least one project")
	}
	type packageRoot struct{ scope, dir string }
	roots := map[packageRoot]string{}
	scopes := map[string]string{}
	for name, project := range p.Projects {
		if !ValidName(name) {
			return fmt.Errorf("invalid project name %q", name)
		}
		if err := validProject(name, project); err != nil {
			return err
		}
		scope := project.Scope()
		key := strings.ToLower(scope)
		if other, ok := scopes[key]; ok {
			prior := p.Projects[other]
			if prior.Scope() != scope || prior.Cache != project.Cache {
				return fmt.Errorf("projects %q and %q need identical repository case and cache settings", other, name)
			}
		}
		scopes[key] = name
		root := packageRoot{scope, project.PackageDir}
		if other, ok := roots[root]; ok {
			return fmt.Errorf("projects %q and %q share one package directory in %s", other, name, scope)
		}
		roots[root] = name
	}

	a := p.Access
	if len(a.Principals) < 1 || len(a.Principals) > MaxPrincipals {
		return fmt.Errorf("policy needs 1-%d principals", MaxPrincipals)
	}
	for name, principal := range a.Principals {
		if !ValidName(name) {
			return fmt.Errorf("invalid principal name %q", name)
		}
		if err := p.projectList("principal "+name, principal.Projects, 1); err != nil {
			return err
		}
		if principal.Priority < 0 || principal.Priority > 9 {
			return fmt.Errorf("principal %q: priority must be 0-9", name)
		}
	}
	if a.Observer != nil {
		if err := p.projectList("observer", a.Observer.Projects, 1); err != nil {
			return err
		}
	}
	if a.GitHubOIDC != nil {
		if err := p.validOIDC(*a.GitHubOIDC); err != nil {
			return err
		}
	}
	if a.GitHubLogin != nil {
		if err := p.validLogin(*a.GitHubLogin); err != nil {
			return err
		}
	}
	return nil
}

func (p Policy) validOIDC(o GitHubOIDC) error {
	if !printableRE.MatchString(o.Audience) {
		return fmt.Errorf("github_oidc: audience must be 1-512 printable characters")
	}
	if len(o.Projects) == 0 {
		return fmt.Errorf("github_oidc needs at least one project workflow")
	}
	identities := map[[6]string]bool{}
	for project, w := range o.Projects {
		configured, ok := p.Projects[project]
		if !ok {
			return fmt.Errorf("github_oidc names an unknown project %q", project)
		}
		principal, ok := p.Access.Principals[w.Principal]
		if !ok || !slices.Contains(principal.Projects, project) {
			return fmt.Errorf("github_oidc %s: principal %q must exist and allow the project", project, w.Principal)
		}
		if w.Mode() != CallerSHA && w.Mode() != RequestedCommit {
			return fmt.Errorf("github_oidc %s: revision_mode must be caller_sha or requested_commit", project)
		}
		if !ghRepoRE.MatchString(w.Repository) || !numberRE.MatchString(w.RepositoryID) || !numberRE.MatchString(w.RepositoryOwnerID) || !branchRE.MatchString(w.Ref) {
			return fmt.Errorf("github_oidc %s: invalid repository, IDs or branch ref", project)
		}
		caller, ref, ok := strings.Cut(w.WorkflowRef, "@")
		called, sha, calledOK := strings.Cut(w.JobWorkflowRef, "@")
		if !ok || !workflowRE.MatchString(caller) || !strings.HasPrefix(caller, w.Repository+"/.github/") || ref != w.Ref ||
			!calledOK || !workflowRE.MatchString(called) || !shaRE.MatchString(sha) {
			return fmt.Errorf("github_oidc %s: needs the exact caller workflow and a reusable workflow pinned by commit", project)
		}
		// The signed caller SHA is a commit of the workflow's repository, so
		// it can be built only when that repository is the project's.
		if w.Mode() == CallerSHA && configured.RepositoryURL() != "https://github.com/"+w.Repository {
			return fmt.Errorf("github_oidc %s: caller_sha needs the project repository as workflow repository", project)
		}
		identity := [6]string{w.Repository, w.RepositoryID, w.RepositoryOwnerID, w.Ref, w.WorkflowRef, w.JobWorkflowRef}
		if identities[identity] {
			return fmt.Errorf("github_oidc: one workflow identity matches several projects")
		}
		identities[identity] = true
	}
	return nil
}

func (p Policy) validLogin(g GitHubLogin) error {
	if !clientIDRE.MatchString(g.ClientID) {
		return fmt.Errorf("github_login: invalid client_id")
	}
	principal, ok := p.Access.Principals[g.Principal]
	if !ok {
		return fmt.Errorf("github_login: principal %q is not configured", g.Principal)
	}
	if s := g.Seconds(); s < MinSessionSeconds || s > MaxSessionSeconds {
		return fmt.Errorf("github_login: session_seconds must be %d-%d", MinSessionSeconds, MaxSessionSeconds)
	}
	if len(g.Users) < 1 || len(g.Users) > MaxUsers {
		return fmt.Errorf("github_login needs 1-%d users", MaxUsers)
	}
	for id, user := range g.Users {
		if !ValidUserID(id) {
			return fmt.Errorf("github_login: users are numeric GitHub user IDs")
		}
		if len(user.Projects) == 0 && !user.Dashboard {
			return fmt.Errorf("github_login user %s needs projects or dashboard access", id)
		}
		if err := p.projectList("github_login user "+id, user.Projects, 0); err != nil {
			return err
		}
		for _, project := range user.Projects {
			if !slices.Contains(principal.Projects, project) {
				return fmt.Errorf("github_login user %s: project %q is not a project of principal %q", id, project, g.Principal)
			}
		}
		if user.Dashboard && p.Access.Observer == nil {
			return fmt.Errorf("github_login dashboard access needs the observer configuration")
		}
	}
	if g.Browser != nil {
		if p.Access.Observer == nil {
			return fmt.Errorf("github_login browser login needs the observer configuration")
		}
		if !CallbackURL(g.Browser.CallbackURL) {
			return fmt.Errorf("github_login: callback_url must be https://HOST[:PORT]/auth/callback")
		}
	}
	return nil
}

// CallbackPath is the dashboard's OAuth callback path.
const CallbackPath = "/auth/callback"

// CallbackURL reports whether s is a canonical https://HOST[:PORT]/auth/callback.
func CallbackURL(s string) bool {
	if len(s) > 256 || !printableRE.MatchString(s) {
		return false
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port := u.Port(); port != "" && port != "443" {
		host += ":" + port
	}
	return s == "https://"+host+CallbackPath
}

// Project returns a configured project.
func (p Policy) Project(name string) (Project, bool) {
	project, ok := p.Projects[name]
	return project, ok
}

// Principal returns a configured principal.
func (p Policy) Principal(name string) (Principal, bool) {
	principal, ok := p.Access.Principals[name]
	return principal, ok
}

// Names returns the sorted project names.
func (p Policy) Names() []string {
	names := make([]string, 0, len(p.Projects))
	for name := range p.Projects {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}
