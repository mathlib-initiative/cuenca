// Package buildrun runs one distributed build on the head machine.
// The workspace manager owns workspace preparation; this package owns
// execution and output capture.
package buildrun

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/buildinfo"
	"github.com/mathlib-initiative/cuenca/go/internal/coord"
	"github.com/mathlib-initiative/cuenca/go/internal/diaglog"
	"github.com/mathlib-initiative/cuenca/go/internal/frontend"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
	"google.golang.org/protobuf/encoding/protojson"
)

// The reasons a build did not succeed (Result.Failure).
const (
	// FailureBuild: Lake ran to its end and reported a failure, and every
	// job that failed ended with an observed compiler outcome (including a
	// process signal). This does not imply a proof error or determinism.
	FailureBuild = "build"
	// FailureInfrastructure: the build gave no outcome that can be
	// trusted. A workspace was not prepared, a participant was lost, a job
	// ended with an executor error, a signal ended Lake, or the head output
	// audit failed. The request can run again.
	FailureInfrastructure = "infrastructure"
	// FailureOutputs: Lake built the targets, and an output that the request
	// asked for (the archive, the retained head) was not
	// captured.
	FailureOutputs = "outputs"
)

// The reasons of an infrastructure failure (Result.Reason). A caller that
// repeats requests reads them: the first three can pass on a second try, the
// others give the same end again.
const (
	// ReasonLost: a worker, a worker host or the coordinator was lost, was
	// not reached, or did not do what the build asked of it.
	ReasonLost = "lost"
	// ReasonExecutor: compiler jobs ended with an executor error.
	ReasonExecutor = "executor"
	// ReasonInterrupted: a signal stopped the build and it was not a
	// cancellation: the machine or its service stopped.
	ReasonInterrupted = "interrupted"
	// ReasonSetup: the build could not run as it was asked, for a cause
	// on the head: an option, the head's workspace, a project that this
	// kind of build does not support.
	ReasonSetup = "setup"
	// ReasonKilled: a signal ended Lake. The kernel's memory limit is the
	// usual cause.
	ReasonKilled = "killed"
	// ReasonDeadline: the build passed its deadline.
	ReasonDeadline = "deadline"
)

var errDeadline = errors.New("the build passed its deadline")

// Result is written to result.json when the state changes and at the end.
// After Run creates the result directory, every end of Run writes it.
//
// State is "preparing", "building", and then one of "succeeded", "failed" and
// "cancelled". "succeeded" means that Lake built the targets and that every
// output the request asked for exists. Cleanup and CleanupError report what
// the build leaves on its machines and do not change State, so a caller
// can release what remains (Handles) without a new build.
type Result struct {
	Frontend        frontend.Name `json:"frontend,omitempty"`
	ToolchainSHA256 string        `json:"toolchain_sha256"`
	AttemptID       string        `json:"attempt_id"`
	State           string        `json:"state"`
	BuildExitCode   *int          `json:"build_exit_code,omitempty"`
	// Failure says why State is "failed": one of the Failure constants.
	Failure string `json:"failure,omitempty"`
	// Reason says more about an infrastructure failure: one of the Reason
	// constants.
	Reason string `json:"reason,omitempty"`
	// Error is the text of that failure.
	Error      string   `json:"error,omitempty"`
	Handles    []string `json:"handles"`
	RemoteJobs int64    `json:"remote_jobs"`
	Artifacts  string   `json:"artifacts,omitempty"`
	// Cleanup reports that every worker of the build stopped and every
	// workspace it prepared is released (or kept on purpose).
	Cleanup bool `json:"cleanup"`
	// CleanupError is what went wrong after the outcome: a worker that did
	// not stop, a log that was not fetched, a workspace that was not released.
	CleanupError string `json:"cleanup_error,omitempty"`
	// LoggingError reports incomplete logs without changing the compiler outcome.
	LoggingError string   `json:"logging_error,omitempty"`
	WorkerHosts  []string `json:"worker_hosts,omitempty"`
	// HeadRetained reports that the head workspace (Handles[0]) is still
	// prepared and holds the build outputs.
	HeadRetained bool `json:"head_retained,omitempty"`
	// HeadRecoveryRequired reports that requested retention failed. The head
	// remains present but is not a retained, publishable workspace. A caller
	// must preserve it for recovery rather than release the attempt.
	HeadRecoveryRequired bool `json:"head_recovery_required,omitempty"`
	// CuencaRevision is the build of the programs that ran this build.
	CuencaRevision string `json:"cuenca_revision"`
	// CachePreparations records worker warmup results independently of compiler work.
	CachePreparations    []buildcontext.CachePreparation `json:"cache_preparations,omitempty"`
	HeadCachePreparation *buildcontext.CachePreparation  `json:"head_cache_preparation,omitempty"`
	// CriticalPathSlots is the LAKE_CRITICAL_PATH_SLOTS value of a build
	// with Config.CriticalPath, and zero for Lake's default scheduler.
	CriticalPathSlots int `json:"critical_path_slots,omitempty"`
	// Preparation gives the durations of the build's preparation stages,
	// for diagnosis only.
	Preparation *PreparationTimes `json:"preparation,omitempty"`
	// Hosts sums the remote jobs of each participant, for observation
	// only. It is set when the build ends.
	Hosts []HostStats `json:"hosts,omitempty"`
	// Template is the ID of the template that the head workspace started
	// from: the attempt that produced it. TemplateMiss is the reason why a
	// head workspace that asked for a template started empty (the
	// workspace.TemplateMiss constants). Both are empty when the build asked
	// for no template. Lake decides what is up to date in every case.
	// TemplateStart says how the workspace started from Template: "live"
	// (the session's kept head) or "snapshot".
	Template      string `json:"template,omitempty"`
	TemplateMiss  string `json:"template_miss,omitempty"`
	TemplateStart string `json:"template_start,omitempty"`
}

// PreparationTimes splits the time from the start of Run to the start of
// the coordinator. Every value is in seconds, rounded to milliseconds.
type PreparationTimes struct {
	// SetupSeconds runs from the start of Run to the start of the head's
	// workspace preparation.
	SetupSeconds float64 `json:"setup_seconds"`
	// HeadWorkspaceSeconds is the head's workspace preparation. The steps
	// split it (see workspace.Local.Prepare and prep.MaterializeRecipe);
	// "materialize" contains the materializer's own steps.
	HeadWorkspaceSeconds float64             `json:"head_workspace_seconds"`
	HeadWorkspaceSteps   []diaglog.PhaseTime `json:"head_workspace_steps,omitempty"`
	// WorkersSeconds is the wait, after the local preparations, for the
	// remote preparations that the build waits for.
	WorkersSeconds float64 `json:"workers_seconds"`
	// HeadDependenciesSeconds is the head's dependency cache preparation.
	HeadDependenciesSeconds float64             `json:"head_dependencies_seconds,omitempty"`
	HeadDependenciesSteps   []diaglog.PhaseTime `json:"head_dependencies_steps,omitempty"`
}

type child struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

// run is the state of one build. Its files have distinct jobs:
//
//	config.go   the options: their checks and defaults
//	run.go      the order of a build, and its result
//	fleet.go    the participants: plan, prepare, admit, lose, stop, release
//	head.go     the head: dependency caches, coordinator, processes, Lake
//	outcome.go  the rules: the state of a build, and the reusable head
//	end.go      the end: settle, decide, clean
//
// Only the build's main goroutine writes the fields, except where a field
// says otherwise.
type run struct {
	cfg    Config
	result Result
	// recorded is set when result.json records every handle. Until then an
	// error is a failure of the build's setup.
	recorded   bool
	runStarted time.Time

	// parent is the caller's context. ctx is the build's: its cause says
	// what ended the build. joinCtx bounds the preparations and admissions
	// beside the build: none may keep warming a worker after Lake has
	// finished.
	parent      context.Context
	ctx         context.Context
	cancel      context.CancelCauseFunc
	joinCtx     context.Context
	stopJoining context.CancelFunc
	deadline    *time.Timer
	// stopping is set at the end: a process that ends then is expected.
	stopping atomic.Bool

	// token is the build capability. It authorizes the runtime calls of
	// this build only: its coordinator, its workers and its stubs. It stays
	// in memory and in the environments of those processes.
	token string
	// tmpDir is TMPDIR of Lake and the stubs, and lakeHome the HOME of a
	// sandboxed Lake.
	tmpDir, lakeHome string
	// producedLog and faults are the logs that the stubs append to.
	producedLog, faults string
	baseEnv             []string

	logDrain       buildcontext.LogDrain
	stdout, stderr io.Writer
	// headLog is the build log; it is set when Lake's environment is made.
	headLog io.Writer
	logs    []*diaglog.Writer

	fleet *fleet
	// children are the worker processes of this machine.
	children []*child

	coordinator        *coord.Server
	coordinatorDone    chan struct{}
	coordinatorAddress string
	// headWorker is the address of the head worker, or empty.
	headWorker string
	// progress writes the best-effort snapshot that the host service observes.
	progress *progressSampler

	head      buildcontext.Description
	lakeEpoch time.Time

	// The facts of Lake's end (lakeResult). lakeEnded holds the result of
	// Lake's build command once it ends; Lake's goroutine writes it.
	// afterBuild is a failure of the steps after it
	// (buildcontext.AfterBuildError).
	lakeEnded  atomic.Pointer[error]
	afterBuild error
	// buildEnded is set when Lake ran to its end, with whatever exit status.
	// buildSucceeded is the build's own outcome. Errors of the cleanup after
	// it (for example a worker host's log capture) do not change it.
	buildEnded, buildSucceeded bool
	// producedLogBroken means that the head output audit failed.
	producedLogBroken bool
	// executorFault is set when Lake failed and a stub recorded that one of
	// its jobs ended with an executor error. Lake's failure is then no
	// outcome about the sources.
	executorFault bool
	// reason is set where the code knows the kind of an infrastructure
	// failure. The end of the build finds the other kinds.
	reason string
	// layout is set when a job wrote an output outside the declared build
	// directories. Such a head is not retained for publication.
	layout error
}

// Run runs one build with its own coordinator. It prepares the workspaces,
// starts the workers as local processes or through the host service of each
// worker host, runs Lake on the head and writes the result. The result
// directory must be new and outside the workspace manager's state. A recovery inspects
// the recorded handles; it does not continue a partial build.
func Run(parent context.Context, cfg Config) (result Result, err error) {
	r := &run{cfg: cfg, parent: parent, runStarted: time.Now(),
		result: Result{ToolchainSHA256: cfg.Spec.ToolchainSHA256, AttemptID: cfg.Spec.AttemptID, State: "preparing", CuencaRevision: buildinfo.Revision()}}
	// Every return gives the result as the run left it.
	defer func() { result = r.result }()
	if err := r.createDirectory(); err != nil {
		return r.result, err
	}
	// The directory exists, so every end from here writes result.json. Until
	// the build records its handles, an error is a failure of its setup.
	defer func() {
		if !r.recorded {
			err = r.failSetup(err)
		}
	}()
	if err := r.cfg.normalize(&r.result); err != nil {
		return r.result, err
	}
	if err := r.open(); err != nil {
		return r.result, err
	}
	defer r.cancel(nil)
	defer r.stopJoining()
	if r.deadline != nil {
		defer r.deadline.Stop()
	}
	if err := r.fleet.plan(); err != nil {
		return r.result, err
	}
	r.recorded = true
	defer func() { err = r.end(err) }()
	return r.result, r.build()
}

// createDirectory makes the result directory of the build.
func (r *run) createDirectory() error {
	cfg := r.cfg
	if cfg.Directory == "" {
		return fmt.Errorf("a new result directory is required")
	}
	if local, ok := cfg.Workspaces.(interface{ StateDirectory() string }); ok {
		parent, e := filepath.EvalSymlinks(filepath.Dir(cfg.Directory))
		if e != nil {
			return e
		}
		absolute := filepath.Join(parent, filepath.Base(cfg.Directory))
		rel, e := filepath.Rel(local.StateDirectory(), absolute)
		if e != nil || filepath.IsLocal(rel) {
			return fmt.Errorf("result directory must be outside the workspace manager's state")
		}
	}
	return os.Mkdir(cfg.Directory, 0700)
}

// failSetup writes the result of a build that failed before it recorded
// its handles: it prepared no workspace.
func (r *run) failSetup(err error) error {
	_ = os.RemoveAll(filepath.Join(r.cfg.Directory, "tmp"))
	r.result.State, r.result.Failure, r.result.Reason, r.result.Cleanup = "failed", FailureInfrastructure, ReasonSetup, true
	if err != nil {
		r.result.Error = err.Error()
	}
	if e := writeResult(r.cfg.Directory, r.result); e != nil {
		err = errors.Join(err, e)
	}
	return err
}

// open makes what every later step of the build uses: the temporary
// directory, the paths that a sandboxed Lake may write, the build
// capability, the contexts and the log writers.
func (r *run) open() error {
	cfg := &r.cfg
	// Lake and the stubs write temporary manifests under TMPDIR. The result
	// directory is on the state filesystem, so a build cannot fill the
	// small /tmp. Every exit path removes the directory.
	r.tmpDir = filepath.Join(cfg.Directory, "tmp")
	if err := os.Mkdir(r.tmpDir, 0700); err != nil {
		return err
	}
	r.producedLog, r.faults = filepath.Join(cfg.Directory, "produced.log"), filepath.Join(cfg.Directory, "faults.log")
	// A sandboxed head Lake writes only its workspace and the paths that
	// buildcontext binds itself, plus these: TMPDIR (with the stubs' digest
	// memo), its HOME, and the logs that the stubs append to. result.json,
	// build.log and the other build files stay out of its reach. The three
	// logs read the same empty as absent, so creating them changes nothing.
	if cfg.LakeCache != nil && cfg.LakeCache.Sandbox != nil {
		r.lakeHome = filepath.Join(r.tmpDir, "home")
		if err := os.Mkdir(r.lakeHome, 0700); err != nil {
			return err
		}
		logs := []string{r.producedLog, r.faults, filepath.Join(cfg.Directory, "stub.log")}
		if err := buildcontext.CreateSandboxFiles(logs...); err != nil {
			return err
		}
		sandboxed := *cfg.LakeCache
		sandboxed.Writable = append([]string{r.tmpDir, r.lakeHome}, logs...)
		cfg.LakeCache = &sandboxed
	}
	r.token = newBuildToken()
	r.ctx, r.cancel = context.WithCancelCause(r.parent)
	r.joinCtx, r.stopJoining = context.WithCancel(r.ctx)
	if cfg.Deadline > 0 {
		r.deadline = time.AfterFunc(cfg.Deadline, func() { r.cancel(errDeadline) })
	}
	r.stdout = r.logDrain.Writer("stdout", cfg.Stdout)
	r.stderr = r.logDrain.Writer("stderr", cfg.Stderr)
	r.fleet = &fleet{run: r, owned: map[string]bool{}, retryRelease: map[string]workspace.Spec{},
		pool: &remotePool{cancel: r.cancel, log: r.stderr}}
	return nil
}

// build is the build itself, from the workspaces to the end of Lake. It
// returns the build's own failure; end decides the state.
func (r *run) build() error {
	r.fleet.prepareInitial()
	if err := r.fleet.checkPrepared(); err != nil {
		return err
	}
	if err := r.prepareDependencies(); err != nil {
		return err
	}
	if err := r.startCoordinator(); err != nil {
		return err
	}
	r.baseEnv = cleanEnvironment(os.Environ())
	if err := r.startLocalWorkers(); err != nil {
		return err
	}
	if err := r.fleet.startPrepared(); err != nil {
		return err
	}
	if err := r.startHeadWorker(); err != nil {
		return err
	}
	if err := r.awaitRegistration(); err != nil {
		return err
	}
	r.result.State = "building"
	if err := writeResult(r.cfg.Directory, r.result); err != nil {
		return err
	}
	env, err := r.lakeEnvironment()
	if err != nil {
		return err
	}
	return r.runLake(env)
}

// newBuildToken returns a new build capability: 32 bytes from the
// system's random source, as lowercase hex. It derives from nothing that a
// caller supplies.
func newBuildToken() string {
	b := make([]byte, 32)
	// crypto/rand.Read does not return an error; it ends the program instead.
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// cancellation reports whether a signal that stopped the build was a
// cancellation (Config.CancelFile).
func cancellation(file string) bool {
	if file == "" {
		return true
	}
	_, err := os.Stat(file)
	return err == nil
}

// waitReady waits until at least need() workers of the build are registered.
func waitReady(ctx context.Context, c *coord.Server, build string, need func() int) error {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		r, err := c.Status(ctx, &pb.StatusReq{})
		if err != nil {
			return err
		}
		n := 0
		for _, w := range r.Workers {
			if w.AttemptId == build {
				n++
			}
		}
		if n >= need() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// writeMetrics writes the coordinator's aggregate job reports, chooser cost
// and the workers' metrics snapshots to metrics.json. The file is for
// observation only; after a failure the file is absent.
func writeMetrics(dir string, coordinator *coord.Server) {
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	metrics, err := coordinator.Metrics(ctx, &pb.MetricsReq{})
	if err != nil {
		return
	}
	b, err := protojson.MarshalOptions{Multiline: true, Indent: "  "}.Marshal(metrics)
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(dir, "metrics.json"), append(b, '\n'), 0600)
}

func writeResult(dir string, result Result) error {
	b, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(dir, "result.json.tmp")
	if err := os.WriteFile(path, append(b, '\n'), 0600); err != nil {
		return err
	}
	return os.Rename(path, filepath.Join(dir, "result.json"))
}

func coordinatorOptions(cfg Config, headWorker string) coord.Options {
	options := coord.Options{AssignTTL: cfg.AssignmentTTL, Prefer: headWorker}
	if cfg.WorkerCache && len(cfg.RemoteWorkers) > 0 {
		// Initial preparation can outlast the ordinary empty-pool timeout.
		// Preparation errors, build cancellation and its deadline bound this wait.
		options.EmptyPoolWait = -1
	}
	return options
}
