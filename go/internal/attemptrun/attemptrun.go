// Package attemptrun runs the build of one attempt that the host service
// of this machine accepted. The process is not a child of the host service:
// the host starts it as a systemd unit of its own (cuenca-attempt@NAME), so
// that an attempt has its own limits and outlives an update of the host
// service.
package attemptrun

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
	"github.com/mathlib-initiative/cuenca/go/internal/cacheprofiles"
	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	"github.com/mathlib-initiative/cuenca/go/internal/hoststate"
	"github.com/mathlib-initiative/cuenca/go/internal/retrymap"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

// ExitMargin is the time that the process of an attempt has after the
// attempt's deadline: the build stops itself at the deadline, then cleans up.
// A process that is still running at the deadline plus this margin ends
// itself (cuenca-build). It equals ATTEMPT_MARGIN_SECONDS of
// deploy/host/configure.py.
const ExitMargin = 10 * time.Minute

// Peers maps the name of a machine to the endpoint of its host service.
type Peers map[string]hostservice.Endpoint

// LoadPeers reads a peers file: a JSON object from machine name to
// hostservice.Endpoint. A deployed head also gets peer_since and
// tracks_topology for peer discovery alongside the URL and
// certificate (PEM). The client of a machine reads the certificate
// (hostservice.NewClient).
func LoadPeers(path string) (Peers, error) {
	peers := Peers{}
	if path == "" {
		return peers, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err := buildcontext.Decode(f, &peers); err != nil {
		return nil, fmt.Errorf("peers file: %w", err)
	}
	for name := range peers {
		if !attempt.ValidName(name) {
			return nil, fmt.Errorf("peers file: invalid machine name %q", name)
		}
	}
	return peers, nil
}

// Configure completes the machine's build settings with what the attempt
// says. machine holds what the deployment decides for every attempt of this
// machine (the workspace manager, the toolchain, the slots, the limits); the record
// gives the build its name, source, arguments, output, worker
// hosts and deadline.
func Configure(machine buildrun.Config, layout hoststate.Layout, store *attempt.Store, record attempt.Record, peers Peers, remaining time.Duration) (buildrun.Config, error) {
	spec, cfg := record.Spec, machine
	entry, installed := cfg.Toolchains.ForCacheKey(spec.CacheKey)
	if !installed || entry.SHA256 != spec.ToolchainSHA256 || spec.SourceFormat != cfg.Spec.Source.Format {
		return cfg, fmt.Errorf("the attempt is for another build environment or source format than this machine's")
	}
	root, err := spec.Frontend.Root(entry.Directory)
	if err != nil {
		return cfg, err
	}
	cfg.Spec.CacheKey, cfg.Spec.ToolchainSHA256, cfg.Spec.ToolchainRoot = spec.CacheKey, entry.SHA256, root
	if cfg.CacheOutbox != "" {
		cfg.CacheOutbox = filepath.Join(cfg.CacheOutbox, spec.CacheKey)
	}
	if remaining <= 0 {
		return cfg, fmt.Errorf("the attempt's deadline has passed")
	}
	if cfg.LakeCacheProfiles != "" {
		// The machine keeps native caches by project: the attempt's project
		// selects the installed profile, and the head's Lake runs in its
		// sandbox. Nothing is prepared for an attempt that fails here.
		profile, err := cacheprofiles.Load(filepath.Join(cfg.LakeCacheProfiles, spec.CacheKey), spec.Project)
		if err != nil {
			return cfg, err
		}
		if cfg.Executor.Mode != "offline" {
			return cfg, fmt.Errorf("per-project native caches need the offline executor: the head's Lake runs in its sandbox")
		}
		// The sandboxed Lake needs isolated mappings, which only the frozen
		// worker-cache preparation gives it.
		if !spec.WorkerCache {
			return cfg, fmt.Errorf("per-project native caches need worker_cache")
		}
		profile.Project, profile.Publishes = spec.Project, spec.Publish
		profile.Sandbox = &buildcontext.LakeSandbox{Bubblewrap: cfg.Executor.Bubblewrap, RootFS: cfg.Executor.RootFS}
		cfg.LakeCache, cfg.LakeCacheProfiles = profile, ""
	}
	cfg.Spec.AttemptID = spec.Name
	// An infrastructure retry of a publishing request imports the pinned
	// retry map, a source object, into its isolated view (buildcontext
	// cache_retry.go). The controller names attempts <request>-a<n>.
	if i := strings.LastIndex(spec.Name, "-a"); spec.RetryMapSHA256 != "" && cfg.LakeCache != nil && i > 0 {
		profile := *cfg.LakeCache
		profile.RetryMap = &buildcontext.RetryMap{Path: layout.Source(spec.RetryMapSHA256), SHA256: spec.RetryMapSHA256,
			Expect: retrymap.Binding{RequestID: spec.Name[:i], Project: spec.Project, CacheKey: spec.CacheKey,
				ToolchainSHA256: spec.ToolchainSHA256, SourceSHA256: spec.SourceSHA256}}
		cfg.LakeCache = &profile
	}
	// The head workspace of an attempt with a project can start from a
	// template of that project, and can become one.
	cfg.Spec.TemplateProject = spec.Project
	cfg.MemoryProject, cfg.RecordMemory = spec.Project, spec.Publish && spec.Session == ""
	cfg.Spec.Source.Location, cfg.Spec.Source.SHA256 = layout.Source(spec.SourceSHA256), spec.SourceSHA256
	cfg.Directory = store.ResultDirectory(spec.Name)
	cfg.CancelFile = store.CancelFile(spec.Name)
	cfg.Deadline = remaining
	cfg.Frontend = spec.Frontend.Effective()
	cfg.Targets = spec.LakeArguments
	cfg.CleanProject = spec.CleanProject
	// A publishing attempt keeps its head for the publication, also after
	// a build failure. A session attempt keeps it as the session's next
	// state, and starts from the session's last state before a trusted
	// template. Another attempt leaves only its log and its outcome.
	cfg.Output, cfg.KeepFailedHead = buildrun.OutputNone, false
	cfg.Spec.TemplateScopes = nil
	if spec.Publish || spec.Session != "" {
		cfg.Output, cfg.KeepFailedHead = buildrun.OutputHead, true
	}
	if spec.Session != "" {
		cfg.Spec.TemplateScopes = []string{spec.Session, workspace.TrustedScope}
	}
	cfg.WorkerCache = spec.WorkerCache
	cfg.CriticalPath = spec.CriticalPath
	// A build that publishes or starts clean is wide as a rule: its workers
	// prepare at its start. Every other build (a session or a patch build)
	// starts with the head worker and gets its workers when jobs wait.
	cfg.WorkersOnDemand = !spec.Publish && !spec.CleanProject && cfg.HeadWorkerSlots > 0
	cfg.RemoteWorkers = nil
	cfg.RemoteWorkerSlots = nil
	// Run reads the late workers (Admission); the frozen ceilings size Lake.
	cfg.Admission, cfg.MaxLateWorkers, cfg.MaxLateSlots = nil, spec.MaxLateWorkers, spec.MaxLateSlots
	if spec.WorkerSlots > 0 {
		// The caller reserved this many slots on each worker host.
		cfg.Slots = spec.WorkerSlots
	}
	for _, name := range spec.Workers {
		endpoint, ok := peers[name]
		if !ok {
			return cfg, fmt.Errorf("this machine does not know the worker host %s", name)
		}
		cfg.RemoteWorkers = append(cfg.RemoteWorkers, endpoint)
		if len(spec.WorkerSlotsByHost) > 0 {
			cfg.RemoteWorkerSlots = append(cfg.RemoteWorkerSlots, spec.WorkerSlotsByHost[name])
		}
	}
	return cfg, nil
}

// LakeThreads sizes the job pool of the head's Lake to every slot that the
// build can use. Lake runs at most LEAN_NUM_THREADS jobs at once. A
// compiler on a worker host does not inherit the value. The pool includes the
// ceiling of the late workers, which join after Lake has started.
func LakeThreads(cfg buildrun.Config) int {
	if len(cfg.RemoteWorkers) == 0 && cfg.MaxLateSlots == 0 {
		return max(cfg.HeadWorkerSlots, cfg.Workers*cfg.Slots, 1)
	}
	remoteSlots := cfg.Slots * len(cfg.RemoteWorkers)
	if len(cfg.RemoteWorkerSlots) > 0 {
		remoteSlots = 0
		for _, slots := range cfg.RemoteWorkerSlots {
			remoteSlots += slots
		}
	}
	return max(remoteSlots+cfg.HeadWorkerSlots+cfg.MaxLateSlots, runtime.NumCPU())
}

// Run takes the attempt for this process, runs its build, and records its
// end. It returns attempt.ErrOver, and runs nothing, when the attempt has
// run before, was cancelled before its start, or comes too late. A
// cancellation that arrives during the build stops it as a cancellation.
//
// configure receives the build settings of the attempt and can adjust the
// process before the build starts. peersFile names the machine's peers
// (LoadPeers); the build reads it again for each late worker.
func Run(ctx context.Context, layout hoststate.Layout, name string, peersFile string, machine buildrun.Config, configure func(buildrun.Config)) (buildrun.Result, error) {
	// An attempt can get workers: without the identity, take no attempt.
	if len(machine.Identity.Certificate) == 0 {
		return buildrun.Result{}, errors.New("an attempt needs the identity of the build")
	}
	store, err := attempt.Open(layout.Attempts())
	if err != nil {
		return buildrun.Result{}, err
	}
	run, err := store.Begin(name)
	if err != nil {
		return buildrun.Result{}, err
	}
	peers, err := LoadPeers(peersFile)
	if err != nil {
		return buildrun.Result{}, errors.Join(err, run.End())
	}
	cfg, err := Configure(machine, layout, store, run.Record, peers, run.Remaining())
	if err == nil && run.Record.Spec.MaxLateWorkers > 0 {
		cfg.Admission = Admission(store, run.Record.Spec, peersFile)
	}
	if err != nil {
		// Without a build there is no result: the caller of the attempt
		// reads an attempt that ended with nothing, and can place it again.
		return buildrun.Result{}, errors.Join(err, run.End())
	}
	if configure != nil {
		configure(cfg)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		// The host service makes the file; the build reads the same file
		// to tell this stop from a stop of the machine.
		tick := time.NewTicker(500 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if _, err := os.Lstat(cfg.CancelFile); err == nil {
					cancel()
					return
				}
			}
		}
	}()
	result, err := buildrun.Run(ctx, cfg)
	return result, errors.Join(err, run.End())
}
