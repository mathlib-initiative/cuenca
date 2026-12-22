package buildrun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/coord"
	"github.com/mathlib-initiative/cuenca/go/internal/diaglog"
	"github.com/mathlib-initiative/cuenca/go/internal/envutil"
	"github.com/mathlib-initiative/cuenca/go/internal/execution"
	"github.com/mathlib-initiative/cuenca/go/internal/hostslots"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

// The head of a build: its dependency caches, the coordinator, the
// processes that the build starts on the head machine, and Lake.

// prepareDependencies restores the head's dependency caches before
// distributed execution and before lakeEpoch starts the produced-output
// guard. These are preparation writes, not outputs of compiler jobs. The
// head retains its own configured persistent cache. A workspace that started
// from a template already holds the build directories of the same
// dependencies, so the Mathlib cache command does not run for it. Lake
// checks every trace in both cases.
func (r *run) prepareDependencies() error {
	cfg := r.cfg
	if cfg.LakeCache == nil || cfg.LakeCache.MathlibCacheDirectory == "" || r.result.Template != "" {
		return nil
	}
	logDir := filepath.Join(cfg.Directory, "head-cache-preparation")
	if err := os.MkdirAll(logDir, 0700); err != nil {
		return err
	}
	home := filepath.Join(r.tmpDir, "cache-home")
	if err := os.Mkdir(home, 0700); err != nil {
		return err
	}
	log, err := diaglog.Open(filepath.Join(logDir, "lake.log"), diaglog.Default)
	if err != nil {
		return err
	}
	r.logs = append(r.logs, log)
	base := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "TMPDIR=" + r.tmpDir, "LEAN_ABORT_ON_PANIC=1"}
	dependencyLog := r.logDrain.Writer("head dependency log", log)
	times, steps, prepared := r.result.Preparation, &diaglog.PhaseTimes{}, time.Now()
	receipt, err := buildcontext.PrepareDependenciesLocked(diaglog.WithPhaseTimes(r.ctx, steps), r.fleet.records[0].DescriptionFile, cfg.Targets, base,
		cfg.LakeCache, logDir, r.fleet.preparations[0].useLock, io.MultiWriter(r.stdout, dependencyLog), io.MultiWriter(r.stderr, dependencyLog))
	times.HeadDependenciesSeconds = diaglog.RoundSeconds(time.Since(prepared))
	times.HeadDependenciesSteps = steps.List()
	if receipt.LoggingError != "" {
		r.logDrain.Record("head dependency preparation", errors.New(receipt.LoggingError))
	}
	if err != nil {
		return fmt.Errorf("prepare head dependency cache: %w", err)
	}
	fmt.Fprintf(r.stderr, "cuenca: head dependencies prepared dependencies_s=%.3f %s\n", times.HeadDependenciesSeconds, steps)
	r.result.HeadCachePreparation = &receipt
	return writeResult(cfg.Directory, r.result)
}

// startCoordinator starts the build's coordinator in this process. It also
// picks the address of the head worker: the stubs must know it before the
// head worker registers.
func (r *run) startCoordinator() error {
	cfg := &r.cfg
	if cfg.CoordinatorListen == "" {
		cfg.CoordinatorListen = "127.0.0.1:0"
	}
	lis, err := net.Listen("tcp", cfg.CoordinatorListen)
	if err != nil {
		return err
	}
	r.coordinatorAddress = lis.Addr().String()
	if cfg.CoordinatorHost != "" {
		r.coordinatorAddress = net.JoinHostPort(cfg.CoordinatorHost, fmt.Sprint(lis.Addr().(*net.TCPAddr).Port))
	}
	coordinatorLog, err := diaglog.Open(filepath.Join(cfg.Directory, "coordinator.log"), diaglog.Default)
	if err != nil {
		lis.Close()
		return err
	}
	r.logs = append(r.logs, coordinatorLog)
	if cfg.HeadWorkerSlots > 0 {
		host := "127.0.0.1"
		if cfg.CoordinatorHost != "" {
			host = cfg.CoordinatorHost
		}
		probe, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
		if err != nil {
			lis.Close()
			return err
		}
		r.headWorker = probe.Addr().String()
		probe.Close()
		r.fleet.pool.head = true
	}
	options := coordinatorOptions(*cfg, r.headWorker)
	options.BuildToken = r.token
	options.MemoryHistory = r.loadMemoryHistory()
	r.coordinator = coord.NewWithOptions(slog.New(slog.NewTextHandler(r.logDrain.Writer("coordinator.log", coordinatorLog), nil)), options)
	r.progress = newProgressSampler(r.headWorker)
	r.coordinatorDone = make(chan struct{})
	go func() {
		e := r.coordinator.ServeListener(r.ctx, lis)
		close(r.coordinatorDone)
		if e != nil && !r.stopping.Load() {
			r.cancel(fmt.Errorf("coordinator stopped: %w", e))
		}
	}()
	return nil
}

// workerEnvironment is the environment of a worker process on the head
// machine. Local workers receive the capability in their environment, never
// in their arguments; Lake receives it separately for the stubs.
func (r *run) workerEnvironment() []string {
	return append(slices.Clone(r.baseEnv), execution.WorkerTokenVariable+"="+r.token)
}

// startChild starts a worker process of this machine with its log. The end
// of the process ends the build, unless the build is stopping.
func (r *run) startChild(cmd *exec.Cmd, logName, what string) error {
	log, err := diaglog.Open(filepath.Join(r.cfg.Directory, logName), diaglog.Default)
	if err != nil {
		return err
	}
	r.logs = append(r.logs, log)
	workerLog := r.logDrain.Writer(log.Name(), log)
	cmd.Env, cmd.Stdout, cmd.Stderr = r.workerEnvironment(), workerLog, workerLog
	cmd.WaitDelay = time.Second
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	c := &child{cmd: cmd, done: make(chan struct{})}
	r.children = append(r.children, c)
	go func() {
		c.err = cmd.Wait()
		// A killed worker can leave jobs running in the workspace.
		c.err = errors.Join(c.err, execution.RemoveWorkerCgroups(hostslots.JobCgroups(), cmd.Process.Pid))
		close(c.done)
		if !r.stopping.Load() {
			r.cancel(fmt.Errorf("%s stopped unexpectedly: %v", what, c.err))
		}
	}()
	return nil
}

func hostSlotArgs(cfg Config) []string {
	if dir := hostSlotsDir(cfg); dir != "" && cfg.HostSlots > 0 {
		return []string{"--host-slots-dir", dir, "--host-slots", fmt.Sprint(cfg.HostSlots)}
	}
	return nil
}

// startLocalWorkers starts the workers whose workspaces the local workspace
// manager prepared, as processes of this machine.
func (r *run) startLocalWorkers() error {
	cfg := r.cfg
	for i := 1; i < len(r.fleet.records); i++ {
		if r.fleet.remotes[i] != nil {
			continue
		}
		record := r.fleet.records[i]
		cmd := exec.Command(cfg.WorkerBinary, "--workspace-file", record.DescriptionFile, "--grpc-addr", "127.0.0.1:0", "--blob-addr", "127.0.0.1:0", "--coordinator-addr", r.coordinatorAddress, "--slots", fmt.Sprint(cfg.Slots))
		cmd.Args = append(cmd.Args, hostSlotArgs(cfg)...)
		cmd.Args = append(cmd.Args, cfg.Executor.Arguments()...)
		if cfg.CacheOutbox != "" {
			cmd.Args = append(cmd.Args, "--cache-outbox", cfg.CacheOutbox)
		}
		if err := r.startChild(cmd, fmt.Sprintf("worker-%d.log", i), "worker"); err != nil {
			return err
		}
	}
	return nil
}

// startHeadWorker starts the worker on the head's own workspace.
func (r *run) startHeadWorker() error {
	cfg := r.cfg
	if r.headWorker == "" {
		return nil
	}
	host, _, _ := net.SplitHostPort(r.headWorker)
	cmd := exec.Command(cfg.WorkerBinary, "--workspace-file", r.fleet.records[0].DescriptionFile, "--head-workspace", "--grpc-addr", r.headWorker,
		"--blob-addr", net.JoinHostPort(host, "0"), "--advertise-host", host, "--coordinator-addr", r.coordinatorAddress, "--slots", fmt.Sprint(cfg.HeadWorkerSlots))
	cmd.Args = append(cmd.Args, hostSlotArgs(cfg)...)
	cmd.Args = append(cmd.Args, cfg.Executor.Arguments()...)
	if cfg.CacheOutbox != "" {
		cmd.Args = append(cmd.Args, "--cache-outbox", cfg.CacheOutbox)
	}
	return r.startChild(cmd, "worker-head.log", "head worker")
}

// awaitRegistration waits until the participants that the build starts
// with have registered at the coordinator.
func (r *run) awaitRegistration() error {
	participants := r.cfg.Workers
	if r.fleet.beside {
		// Lake can discover its graph and satisfy cache hits before any remote
		// worker is ready. Submitted jobs wait in the coordinator's ready queue.
		participants = 0
	}
	if r.headWorker != "" {
		participants++
	}
	r.fleet.registered = participants
	ready, stop := context.WithTimeout(r.ctx, r.cfg.ReadyTimeout)
	// A lost remote worker never registers or is evicted; it is not awaited.
	err := waitReady(ready, r.coordinator, r.cfg.Spec.AttemptID, func() int { return participants - r.fleet.pool.lostCount() })
	stop()
	if err != nil {
		return errors.Join(err, context.Cause(r.ctx))
	}
	return nil
}

// lakeEnvironment is the environment of Lake and its stubs. It opens the
// build log, which also receives the choice of Lake's scheduler.
func (r *run) lakeEnvironment() ([]string, error) {
	cfg := r.cfg
	headLogFile, err := diaglog.Open(filepath.Join(cfg.Directory, "build.log"), diaglog.Build)
	if err != nil {
		return nil, err
	}
	r.logs = append(r.logs, headLogFile)
	r.headLog = r.logDrain.Writer("build.log", headLogFile)
	r.fleet.pool.setLog(io.MultiWriter(r.stderr, r.headLog))
	env := envutil.Overlay(r.baseEnv, map[string]string{
		"LAKE_DIST_COORDINATOR": r.coordinatorAddress, "LAKE_WRAPPED_EXEC": cfg.StubBinary, "LAKE_DIST_HEAD_WORKER": r.headWorker,
		"LAKE_DIST_DROP_SETUP": map[bool]string{false: "", true: "1"}[cfg.DropSetup],
		// Go writes GODEBUG diagnostics to the stub's stderr before main.
		// Lake would store them in the module trace.
		"GODEBUG": "",
		// The head checks the declared outputs against the build directories.
		"LAKE_DIST_PRODUCED_LOG": r.producedLog,
		"LAKE_DIST_FAULT_LOG":    r.faults,
		"LAKE_DIST_LOG_FILE":     filepath.Join(cfg.Directory, "stub.log"), "TMPDIR": r.tmpDir,
		// The one manifest schema that the stub reads (stub.ManifestSchema).
		"LAKE_DIST_SCHEMA": "2",
		// The stubs are children of this build's Lake; they send the
		// capability with each call.
		execution.StubTokenVariable: r.token,
	})
	if r.lakeHome != "" {
		// The sandbox shows no other home of the host.
		env = envutil.Overlay(env, map[string]string{"HOME": r.lakeHome})
	}
	if cfg.CriticalPath {
		env = criticalPathEnvironment(env, r.result.CriticalPathSlots)
		fmt.Fprintf(r.headLog, "cuenca scheduler: critical-path slots=%d head=%d remote=%d workers=%d late_slots=%d\n", r.result.CriticalPathSlots, cfg.HeadWorkerSlots, len(cfg.RemoteWorkers), cfg.Workers, cfg.MaxLateSlots)
	} else if slots := envutil.Value(env, criticalPathSlotsVariable); slots != "" {
		// A standalone build inherits it from its caller's environment; an
		// attempt never does (cmd/cuenca-build unsets it).
		fmt.Fprintf(r.headLog, "cuenca scheduler: critical-path slots=%s (inherited)\n", slots)
	} else {
		fmt.Fprintln(r.headLog, "cuenca scheduler: lake-default")
	}
	return env, nil
}

// runLake runs Lake on the head and, beside it, admits the workers that
// become ready and samples the progress. Admission is serialized here with
// the updates of the result and of the ownership. Lake runs on its own
// goroutine; the end of Lake cancels an unfinished admission at once.
func (r *run) runLake(env []string) error {
	cfg := r.cfg
	if cfg.WorkerCache {
		r.lakeEpoch = time.Now()
		if err := waitForChangeTime(r.ctx, r.lakeEpoch); err != nil {
			return fmt.Errorf("start produced-output check: %w", err)
		}
	}
	built := make(chan error, 1)
	go func() {
		// Once Lake's build command ends, no worker joins: a worker that
		// fails to join then can no longer end the build.
		exited := func(e error) {
			// A Lake that a cancellation ended has no result of its own.
			if r.ctx.Err() == nil {
				r.lakeEnded.Store(&e)
			}
			r.stopJoining()
		}
		request := buildcontext.BuildRequest{Frontend: cfg.Frontend, Arguments: cfg.Targets}
		outcome := buildcontext.BuildReporting(r.ctx, r.fleet.records[0].DescriptionFile, request, env, cfg.LakeCache, filepath.Join(cfg.Directory, "lake-outputs.jsonl"), io.MultiWriter(r.stdout, r.headLog), io.MultiWriter(r.stderr, r.headLog), exited)
		r.stopJoining()
		built <- outcome
	}()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case err := <-built:
			return r.lakeResult(err)
		case p := <-r.fleet.joinReady:
			r.fleet.joined(p)
		case <-tick.C:
			if status, err := r.coordinator.Status(context.Background(), &pb.StatusReq{}); err == nil {
				r.progress.write(cfg.Directory, status)
			}
			r.fleet.demand(r.coordinator.Waiting())
			r.fleet.admitLate()
		}
	}
}

// lakeResult reads what Lake did from the end of its command and from the
// logs of the stubs. It sets the facts that the end of the build decides
// from, and returns the build's own failure.
func (r *run) lakeResult(e error) error {
	cfg := r.cfg
	if ended := r.lakeEnded.Load(); ended != nil {
		// Lake's own result decides the build, also when the build's
		// context ended after it.
		if after := buildcontext.AfterBuild(e); after != nil {
			r.afterBuild = fmt.Errorf("after the build: %w", after)
		}
		e = *ended
	} else if r.ctx.Err() != nil {
		return context.Cause(r.ctx)
	} else if e != nil {
		// Only Lake's build command gives a compiler outcome. A command
		// before it (a mapping import) failed: the build did not build.
		return fmt.Errorf("before the build: %w", e)
	}
	code := 0
	if e != nil {
		var exit *exec.ExitError
		if !errors.As(e, &exit) {
			return e
		}
		code = exit.ExitCode()
		if code < 0 {
			// A signal ended Lake (the kernel's memory limit, for example).
			r.reason = ReasonKilled
			return fmt.Errorf("Lake did not run to its end: %w", e)
		}
	}
	r.result.BuildExitCode = &code
	r.buildEnded = true
	// A head that is kept for publication must have its outputs in the
	// declared build directories.
	checkLayout := func() {
		outside, verr := outsideBuilds(r.head.BuildDirectories, r.producedLog)
		if verr != nil {
			r.layout = fmt.Errorf("read the produced log: %w", verr)
		} else if len(outside) > 0 {
			r.layout = fmt.Errorf("%d outputs lie outside the declared build directories (first: %s); a project with its own build directory cannot be retained", len(outside), outside[0])
		}
	}
	r.result.State = "succeeded"
	if code != 0 {
		r.result.State = "failed"
		// To Lake, a job that an executor error ended looks like a compile
		// error. The stubs record those jobs.
		if record, readErr := os.ReadFile(r.faults); readErr == nil && len(record) > 0 {
			checkLayout()
			r.executorFault, r.reason = true, ReasonExecutor
			first, _, _ := strings.Cut(string(record), "\n")
			return errors.Join(e, fmt.Errorf("%d compiler jobs ended with an executor error, not with a result of the compiler (first: status and manifest %s); see stub.log", strings.Count(string(record), "\n"), first))
		} else if readErr != nil && !os.IsNotExist(readErr) {
			r.executorFault, r.reason = true, ReasonExecutor
			return errors.Join(e, fmt.Errorf("read the record of executor errors: %w", readErr))
		}
	}
	if cfg.WorkerCache {
		// Reject writes outside the declared outputs, even on failure.
		// The driver can also declare unchanged outputs returned by Lake.
		stray, verr := unrecordedOutputs(r.head.BuildDirectories, r.producedLog, r.lakeEpoch)
		if verr == nil && len(stray) > 0 {
			verr = fmt.Errorf("%d build files changed on the head outside the produced log (first: %s); this build cannot use cached workers", len(stray), stray[0])
		}
		if verr != nil {
			// The same build with cached workers ends the same way.
			r.producedLogBroken, r.reason = true, ReasonSetup
			r.result.State = "failed"
			return errors.Join(e, verr)
		}
	}
	checkLayout()
	r.buildSucceeded = code == 0
	return e
}
