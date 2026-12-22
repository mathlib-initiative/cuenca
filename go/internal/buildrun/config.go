package buildrun

import (
	"crypto/tls"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/execution"
	"github.com/mathlib-initiative/cuenca/go/internal/frontend"
	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	"github.com/mathlib-initiative/cuenca/go/internal/prep"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

type Config struct {
	Toolchains    buildcontext.ToolchainTable
	Workspaces    workspace.Manager
	Spec          workspace.Spec
	Directory     string
	WorkerBinary  string
	StubBinary    string
	Workers       int
	Slots         int
	ReadyTimeout  time.Duration
	AssignmentTTL time.Duration
	OutputTimeout time.Duration
	// Deadline, when positive, is the longest time of the build from its
	// start. A build that passes it stops and fails with ReasonDeadline.
	Deadline time.Duration
	// KeepFailedHead, with OutputHead, keeps the head workspace also when
	// Lake ran to its end and some of its jobs failed (headReusable says why
	// such a head can be trusted). Native cache publication then uploads the
	// modules that passed.
	KeepFailedHead bool
	// CancelFile tells a cancellation from another stop. When CancelFile is
	// set, a signal that stops the build is a cancellation only if the
	// file exists (the caller makes it before it sends the signal). If the
	// file is absent, the signal is a stop of the machine or of its service,
	// and the build fails with ReasonInterrupted. When CancelFile is
	// empty, every signal is a cancellation.
	CancelFile string
	// ReleaseTimeout bounds the release of one workspace at the end of the
	// build. A release that deletes files one by one needs time in
	// proportion to their count. Zero selects two minutes.
	ReleaseTimeout time.Duration
	Frontend       frontend.Name
	Targets        []string
	Stdout, Stderr io.Writer
	RemoteWorkers  []hostservice.Endpoint
	// Identity is the key and certificate with which the build calls the
	// host services of RemoteWorkers and of the late workers: on a head,
	// the identity of the head's host service.
	Identity tls.Certificate
	// RemoteWorkerSlots specifies the slots of each initial remote worker in
	// RemoteWorkers order. An empty list uses Slots for every worker.
	RemoteWorkerSlots []int
	// Admission, when set, lists the late workers of the build: hosts
	// that join while Lake runs. The list only grows. The build reads it
	// every two seconds and stops when Lake ends. MaxLateWorkers and
	// MaxLateSlots bound the list; they are fixed before Lake starts, and
	// CriticalPathSlots and Lake's job pool count MaxLateSlots.
	Admission         func() ([]LateWorker, error)
	MaxLateWorkers    int
	MaxLateSlots      int
	CoordinatorListen string
	CoordinatorHost   string
	// HeadWorkerSlots, when positive, starts the head worker: one more
	// worker on the head's own workspace with this many job slots. Its jobs
	// read and write the head's files in place, so they need no transfer.
	// The coordinator gives it every job while it has a free slot. Workers
	// can then be zero.
	HeadWorkerSlots int
	// WorkersOnDemand starts with the head worker alone. The remote
	// workers, initial and late, prepare only when jobs wait for a slot
	// (fleet.demand), so a small build never prepares one. The frozen
	// ceilings still size Lake. It needs HeadWorkerSlots.
	WorkersOnDemand bool
	// HostSlots, when positive, bounds the compilers of all builds that
	// run local or head workers from the same workspace manager state on this
	// machine.
	HostSlots int
	// MemoryHistoryDir keeps the measured memory of compiler jobs by
	// project, toolchain, platform and cache key, outside Lake's sandbox. Empty
	// uses the host slots directory of the workspace manager's state, and
	// without one the build keeps the history in memory only. Only a trusted
	// build writes it (trustsMemoryHistory). The history only places jobs.
	MemoryHistoryDir string
	// Clean builds use no templates but can still measure compiler jobs.
	MemoryProject string
	RecordMemory  bool
	// Output selects what the build leaves for its caller (see Output).
	Output Output
	// WorkerCache prepares fresh workers with the head's frozen native Lake
	// mappings. Local artifact availability may differ across hosts.
	WorkerCache bool
	// CleanProject uses fresh Git workspaces without native cache mappings.
	CleanProject bool
	// CriticalPath sets LAKE_CRITICAL_PATH_SLOTS for the build to
	// CriticalPathSlots and removes LAKE_CRITICAL_PATH_PROFILE. Lake then
	// ranks the current import graph; the order never changes validity.
	// When false, the build does not change these variables.
	CriticalPath bool
	// DropSetup deletes each job's setup files on the head after the job
	// succeeds. The stock adapter retains setups needed by deferred IR.
	DropSetup bool
	// LakeCache enables native Lake artifact reuse from operator-pinned maps.
	// The compiler processes receive no upload credentials.
	LakeCache   *buildcontext.CacheProfile
	CacheOutbox string
	Executor    execution.Profile
	// LakeCacheProfiles is the directory of the per-project native cache
	// profiles (cacheprofiles.Load). Only an attempt names a project, so
	// attemptrun.Configure resolves it into LakeCache; Run refuses a
	// configuration that still has it. A LakeCache with a Sandbox makes Run
	// prepare the exact result paths that the sandboxed Lake may write.
	LakeCacheProfiles string
}

// Output is what a build leaves for its caller besides the log and the
// outcome. The modes exclude each other.
type Output string

const (
	// OutputArchive writes artifacts.tar with the head's Lake outputs. It is
	// the default.
	OutputArchive Output = "archive"
	// OutputNone writes no archive: the caller needs only the log and the
	// outcome.
	OutputNone Output = "none"
	// OutputHead keeps the head workspace with its build outputs in place,
	// for native cache publication or for the next build of a session, and
	// writes no archive. A build that
	// succeeded keeps its head. A build whose Lake ran to its end with
	// failed jobs keeps its head only with Config.KeepFailedHead. A build
	// whose Lake was killed or cancelled never does (headReusable).
	OutputHead Output = "head"
)

// The variables of Lake's critical-path scheduler.
const (
	criticalPathSlotsVariable   = "LAKE_CRITICAL_PATH_SLOTS"
	criticalPathProfileVariable = "LAKE_CRITICAL_PATH_PROFILE"
)

// CriticalPathSlots is the slot budget of Lake's critical-path scheduler:
// every compiler slot that the build may use. It counts the head worker,
// the local workers, each initial remote worker and the frozen ceiling of the
// late workers (MaxLateSlots), from the build's configuration only. Lake
// reads the limit once, and a limit below the capacity leaves workers idle.
func CriticalPathSlots(cfg Config) int {
	slots := max(cfg.HeadWorkerSlots, 0) + max(cfg.MaxLateSlots, 0)
	switch {
	case len(cfg.RemoteWorkerSlots) > 0:
		for _, s := range cfg.RemoteWorkerSlots {
			slots += s
		}
	case len(cfg.RemoteWorkers) > 0:
		slots += len(cfg.RemoteWorkers) * cfg.Slots
	default:
		slots += cfg.Workers * cfg.Slots
	}
	return slots
}

// criticalPathEnvironment sets the scheduler variables for Lake. It removes
// both variables before it sets the slots, so that no value is inherited.
func criticalPathEnvironment(env []string, slots int) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		key, _, _ := strings.Cut(kv, "=")
		if key != criticalPathSlotsVariable && key != criticalPathProfileVariable {
			out = append(out, kv)
		}
	}
	return append(out, criticalPathSlotsVariable+"="+strconv.Itoa(slots))
}

// remoteSlots is the slot count of the initial remote worker i (from 0).
func (cfg Config) remoteSlots(i int) int {
	if len(cfg.RemoteWorkerSlots) > 0 {
		return cfg.RemoteWorkerSlots[i]
	}
	return cfg.Slots
}

// normalize checks the options of a build and fills their defaults. It
// reads no state of a machine and starts nothing. result receives the
// effective frontend and critical-path slot budget.
func (cfg *Config) normalize(result *Result) error {
	if err := cfg.Frontend.Validate(); err != nil {
		return err
	}
	cfg.Frontend = cfg.Frontend.Effective()
	result.Frontend = cfg.Frontend
	cfg.Spec.Frontend = cfg.Frontend
	if len(cfg.RemoteWorkers) != 0 {
		cfg.Workers = len(cfg.RemoteWorkers)
		if cfg.CoordinatorHost == "" {
			return fmt.Errorf("remote workers require a reachable coordinator host")
		}
	}
	if cfg.Admission != nil && (cfg.CoordinatorHost == "" || cfg.MaxLateWorkers < 1 || cfg.MaxLateSlots < 1) {
		return fmt.Errorf("late workers need a reachable coordinator host and positive ceilings")
	}
	if (len(cfg.RemoteWorkers) != 0 || cfg.Admission != nil) && len(cfg.Identity.Certificate) == 0 {
		return fmt.Errorf("remote and late workers need the identity of the build")
	}
	if cfg.Admission == nil && cfg.MaxLateSlots != 0 {
		return fmt.Errorf("late worker ceilings need an admission list")
	}
	if cfg.HeadWorkerSlots < 0 || (cfg.Workers == 0 && cfg.HeadWorkerSlots == 0) {
		return fmt.Errorf("a build needs a worker or head worker slots")
	}
	if cfg.WorkersOnDemand && cfg.HeadWorkerSlots < 1 {
		return fmt.Errorf("workers on demand need head worker slots")
	}
	if len(cfg.RemoteWorkerSlots) > 0 {
		if len(cfg.RemoteWorkerSlots) != len(cfg.RemoteWorkers) {
			return fmt.Errorf("remote worker slot counts must match the list of remote workers")
		}
		for _, slots := range cfg.RemoteWorkerSlots {
			if slots < 1 || slots > 1024 {
				return fmt.Errorf("remote worker slot counts must be between 1 and 1024")
			}
		}
	}
	if cfg.Workspaces == nil || cfg.Workers < 0 || cfg.Workers > workspace.MaxWorkers || (cfg.Workers > 0 && cfg.Slots < 1 && len(cfg.RemoteWorkerSlots) == 0) || !filepath.IsAbs(cfg.WorkerBinary) || !filepath.IsAbs(cfg.StubBinary) {
		return fmt.Errorf("workspace manager, absolute binaries, at most 64 workers and positive slots are required")
	}
	if cfg.CriticalPath {
		if result.CriticalPathSlots = CriticalPathSlots(*cfg); result.CriticalPathSlots < 1 {
			return fmt.Errorf("critical-path scheduling needs positive slots")
		}
	}
	if err := cfg.Spec.Validate(); err != nil {
		return err
	}
	if cfg.Deadline < 0 {
		return fmt.Errorf("the deadline must be positive")
	}
	if cfg.ReadyTimeout <= 0 {
		cfg.ReadyTimeout = 30 * time.Second
	}
	if cfg.OutputTimeout < 0 {
		return fmt.Errorf("output capture timeout must be positive")
	}
	if cfg.OutputTimeout == 0 {
		cfg.OutputTimeout = 2 * time.Minute
	}
	if cfg.ReleaseTimeout <= 0 {
		cfg.ReleaseTimeout = 2 * time.Minute
	}
	if cfg.Output == "" {
		cfg.Output = OutputArchive
	}
	if cfg.KeepFailedHead && cfg.Output != OutputHead {
		return fmt.Errorf("the head of a failed build is kept only with the output \"head\"")
	}
	if cfg.Output != OutputArchive && cfg.Output != OutputNone && cfg.Output != OutputHead {
		return fmt.Errorf("output must be archive, none or head")
	}
	if err := cfg.LakeCache.Validate(); err != nil {
		return err
	}
	if cfg.LakeCacheProfiles != "" {
		return fmt.Errorf("per-project native cache profiles are selected by an attempt's project")
	}
	// The head starts only from a template of its profile's catalog
	// generation, and its evidence names the same generation.
	cfg.Spec.CatalogGeneration = ""
	if cfg.LakeCache != nil {
		cfg.Spec.CatalogGeneration = cfg.LakeCache.CatalogGeneration
	}
	if cfg.CleanProject {
		if cfg.LakeCache == nil || !cfg.WorkerCache || cfg.Spec.Source.Format != prep.RecipeFormat {
			return fmt.Errorf("clean_project requires native worker cache mode and fresh captured Git workspaces")
		}
		// A clean build starts from an empty workspace, so it takes no
		// template, also in a session. The host gives none for it
		// (hostservice sealScope).
		cfg.Spec.TemplateProject, cfg.Spec.TemplateScopes = "", nil
		effective := *cfg.LakeCache
		effective.Mappings = nil
		effective.IsolateMappings = true
		cfg.LakeCache = &effective
	}
	if err := cfg.Executor.Validate(); err != nil {
		return err
	}
	if cfg.CacheOutbox != "" && (!filepath.IsAbs(cfg.CacheOutbox) || filepath.Clean(cfg.CacheOutbox) != cfg.CacheOutbox) {
		return fmt.Errorf("cache outbox must be an absolute clean path")
	}
	if cfg.WorkerCache && (cfg.LakeCache == nil || cfg.Spec.CachePreparation != nil) {
		return fmt.Errorf("native worker cache needs a cache profile, produced tracking, and seedless participants")
	}
	if cfg.LakeCache != nil && cfg.LakeCache.MathlibCacheDirectory != "" && !cfg.WorkerCache {
		return fmt.Errorf("Mathlib cache preparation requires seedless worker cache mode")
	}
	if cfg.Stdout == nil {
		cfg.Stdout = io.Discard
	}
	if cfg.Stderr == nil {
		cfg.Stderr = io.Discard
	}
	return nil
}
