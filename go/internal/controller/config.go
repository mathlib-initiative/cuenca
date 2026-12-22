package controller

import (
	"fmt"
	"slices"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/frontend"
	"github.com/mathlib-initiative/cuenca/go/internal/policy"
	"github.com/mathlib-initiative/cuenca/go/internal/prep"
)

// Project is the controller's configuration of one project, derived from
// the typed project policy (ProjectsFromPolicy). The caller of a request
// names the project; everything that decides where and how it runs is here.
type Project struct {
	Frontend frontend.Name
	// Repository is the project's GitHub repository
	// (policy.Project.RepositoryURL). The observation views name it.
	Repository string
	PackageDir string
	// NativeCache retains eligible attempts until a trusted publisher acknowledges native artifacts.
	NativeCache  bool
	SourceFormat string
	// WorkerCache enables native restoration on workers.
	WorkerCache bool
	// DeadlineSeconds is the deadline of every attempt of the project.
	DeadlineSeconds int
	// MaxRemoteWorkers is the number of worker hosts that an attempt asks
	// for (the policy's build.remote_workers); a request cannot change it.
	// A running attempt grows to this number as worker hosts become free
	// or join the fleet.
	MaxRemoteWorkers int
	// WorkerSlots caps the compiler slots an attempt takes on each worker
	// host. Zero uses each host's capacity, up to the limit per worker.
	// Each late worker takes at most WorkerSlots slots
	// (defaultLateWorkerSlots without them).
	WorkerSlots int
	// RuntimeLogs selects the attempts whose runtime logs the controller
	// copies. It copies the result and the build log for every attempt that
	// ends with a result. The values are RuntimeLogsFailures (the default)
	// for every attempt that did not succeed, RuntimeLogsAlways, and
	// RuntimeLogsNever. The machine deletes its copy of the logs when the
	// attempt is released.
	RuntimeLogs string
}

// The values of Project.RuntimeLogs.
const (
	RuntimeLogsFailures = "failures"
	RuntimeLogsAlways   = "always"
	RuntimeLogsNever    = "never"
)

// Principal is one internal caller of the private API, known by the role of its
// certificate: the cache publisher or the observer. Public callers are
// identity.Caller.
type Principal struct {
	// CachePublisher grants only the additional cache evidence/ack operations.
	CachePublisher bool
	// Observer reaches only the read-only /v1/observation/ routes, within
	// Projects. It has no other route and no execution authority.
	Observer bool
	Name     string
	// Projects lists the projects whose observation the observer may read.
	Projects []string
}

func (p Principal) allows(list []string, value string) bool {
	return slices.Contains(list, value)
}

// Config is the controller's configuration.
type Config struct {
	Toolchains buildcontext.ToolchainTable `json:"toolchains"`
	// MaxUnpublishedAttempts bounds native-cache attempts that can still retain
	// unpublished outputs or await release. Active attempts reserve capacity too.
	MaxUnpublishedAttempts int `json:"max_unpublished_attempts,omitempty"`
	// Projects and Priorities come from the policy (ProjectsFromPolicy);
	// Priorities is the placement class of each policy principal.
	Projects   map[string]Project `json:"-"`
	Priorities map[string]int     `json:"-"`
	// CachePublicationWaitSeconds bounds how long evidence preparation/publication
	// delays the compiler result. Unacknowledged evidence remains retained.
	CachePublicationWaitSeconds int `json:"cache_publication_wait_seconds,omitempty"`
	// ReserveBytes is the free space of the store's filesystem below which
	// Submit refuses a new request (ErrBusy) and the controller does not
	// copy runtime logs. No other write of the controller checks it. It is
	// below the free-space target of the filesystem (diskspace.Target),
	// below which the controller removes runtime logs (space.go); the
	// control installer checks this. It is required.
	ReserveBytes uint64 `json:"reserve_bytes"`
	// MaxAttempts is how many attempts a request can have (2). The second
	// and later ones follow an attempt that was lost or that failed for a
	// reason that can pass on another try. Only tests change it.
	MaxAttempts int `json:"-"`
	// MaxPreparationTries is how many source preparations a request can
	// have (3): the second and later ones follow a preparation that failed
	// for a reason that can pass on another try, or a lost source. Only
	// tests change it.
	MaxPreparationTries int `json:"-"`
	// MaxQueued bounds the requests that have not ended, damaged ones
	// included (1000). When that many exist, Submit refuses a new request
	// with ErrBusy. It bounds the cost of a step, which loads every such
	// request. Only tests change it.
	MaxQueued int `json:"-"`
	// RequestRetentionSeconds is how long the controller keeps a request
	// after its end: its record and the result files of its attempts. After
	// that the controller knows of the request only that its name was
	// used, and takes no request under that name. The default is seven
	// days and the least value one hour.
	RequestRetentionSeconds int `json:"request_retention_seconds,omitempty"`
}

// Validate checks the configuration and fills the defaults.
func (c *Config) Validate() error {
	if err := c.Toolchains.Validate(false); err != nil {
		return err
	}
	if c.MaxUnpublishedAttempts == 0 {
		c.MaxUnpublishedAttempts = 4
	}
	if c.MaxUnpublishedAttempts < 1 || c.MaxUnpublishedAttempts > 1024 {
		return fmt.Errorf("max_unpublished_attempts must be between 1 and 1024")
	}
	if c.CachePublicationWaitSeconds == 0 {
		c.CachePublicationWaitSeconds = 15 * 60
	}
	if c.CachePublicationWaitSeconds < 1 || c.CachePublicationWaitSeconds > 24*3600 {
		return fmt.Errorf("cache_publication_wait_seconds must be between 1 and 86400")
	}
	if c.ReserveBytes == 0 {
		return fmt.Errorf("reserve_bytes is required")
	}
	if c.MaxAttempts == 0 {
		c.MaxAttempts = 2
	}
	if c.MaxPreparationTries == 0 {
		c.MaxPreparationTries = 3
	}
	if c.MaxQueued == 0 {
		c.MaxQueued = 1000
	}
	if c.RequestRetentionSeconds == 0 {
		c.RequestRetentionSeconds = 7 * 24 * 3600
	}
	if c.RequestRetentionSeconds < 3600 {
		return fmt.Errorf("request_retention_seconds must be at least 3600")
	}
	for name, p := range c.Projects {
		if !projectName.MatchString(name) {
			return fmt.Errorf("project %q needs a valid name", name)
		}
		if err := p.Frontend.Validate(); err != nil {
			return fmt.Errorf("project %q: %w", name, err)
		}
		p.Frontend = p.Frontend.Effective()
		if p.SourceFormat == "" {
			p.SourceFormat = prep.RecipeFormat
		}
		if p.SourceFormat != prep.RecipeFormat {
			return fmt.Errorf("project %q: source_format must be %s", name, prep.RecipeFormat)
		}
		if p.DeadlineSeconds < 1 || p.DeadlineSeconds > 24*3600 || p.MaxRemoteWorkers < 0 || p.MaxRemoteWorkers > 64 || p.WorkerSlots < 0 || p.WorkerSlots > 1024 {
			return fmt.Errorf("project %q has invalid deadline or worker limits", name)
		}
		if p.RuntimeLogs == "" {
			p.RuntimeLogs = RuntimeLogsFailures
		}
		c.Projects[name] = p
		if p.RuntimeLogs != RuntimeLogsFailures && p.RuntimeLogs != RuntimeLogsAlways && p.RuntimeLogs != RuntimeLogsNever {
			return fmt.Errorf("project %q: runtime_logs must be failures, always or never", name)
		}
		if p.WorkerCache && !p.NativeCache {
			return fmt.Errorf("project %q: worker_cache requires native_cache", name)
		}
	}
	return nil
}

// ProjectsFromPolicy derives the controller's projects from the typed
// policy. The installed toolchain set is independent of project policy.
// Native caches, native worker caches, the critical path and late admission
// are the one supported build path. It also returns the priority of every principal.
func ProjectsFromPolicy(p policy.Policy) (map[string]Project, map[string]int, error) {
	projects := map[string]Project{}
	for _, name := range p.Names() {
		project := p.Projects[name]
		b := project.Build
		projects[name] = Project{Repository: project.RepositoryURL(), PackageDir: project.PackageDir, NativeCache: true, SourceFormat: prep.RecipeFormat,
			WorkerCache:     true,
			Frontend:        b.Frontend.Effective(),
			DeadlineSeconds: b.DeadlineSeconds, MaxRemoteWorkers: b.RemoteWorkers,
			WorkerSlots: b.WorkerSlots, RuntimeLogs: b.RuntimeLogMode()}
	}
	priorities := map[string]int{}
	for name, principal := range p.Access.Principals {
		priorities[name] = principal.Priority
	}
	return projects, priorities, nil
}
