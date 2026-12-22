// Command cuenca-build runs an attempt that the machine's host service
// accepted (--attempt). That is the only deployed build path: requests reach
// it through the request controller.
//
// Without --attempt it runs one standalone build on a local workspace
// manager. The local end-to-end harnesses (local_sim) use that mode; no
// deployment starts it.
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/attemptrun"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
	"github.com/mathlib-initiative/cuenca/go/internal/cacheprofiles"
	"github.com/mathlib-initiative/cuenca/go/internal/execution"
	"github.com/mathlib-initiative/cuenca/go/internal/frontend"
	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	"github.com/mathlib-initiative/cuenca/go/internal/hoststate"
	"github.com/mathlib-initiative/cuenca/go/internal/prep"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

func main() {
	var executor execution.Profile
	executor.Flags(flag.CommandLine)
	root := flag.String("state", "", "state directory of the standalone workspace manager")
	dir := flag.String("result", "", "new directory for logs, result and head artifacts")
	bundle := flag.String("bundle", "", "frozen source archive")
	digest := flag.String("digest", "", "bundle SHA-256")
	id := flag.String("attempt-id", "", "new attempt ID")
	tc := flag.String("toolchain-root", "", "directory containing installed driver sysroots")
	driver := flag.String("frontend", string(frontend.Default), "installed build driver ID")
	tableFile := flag.String("toolchains", "", "installed toolchain table for attempts")
	toolchainSHA := flag.String("toolchain-sha256", "", "toolchain archive SHA-256")
	cacheKey := flag.String("cache-key", "", "stable toolchain and architecture cache namespace")
	exe, err := os.Executable()
	if err != nil {
		die(err)
	}
	bin := flag.String("bin-dir", filepath.Dir(exe), "directory containing worker and stub")
	workers := flag.Int("workers", 2, "separate worker processes on this host; with --hosts, one worker on each host instead")
	slots := flag.Int("slots", 1, "job slots per worker")
	ready := flag.Duration("ready-timeout", 30*time.Second, "worker registration deadline")
	assignmentTTL := flag.Duration("assign-ttl", 30*time.Minute, "time after which the coordinator takes back an assignment that the stub did not renew; the stub renews every third of it during a job; 0 means 30m; negative disables expiry")
	outputTimeout := flag.Duration("output-timeout", 2*time.Minute, "deadline for each output archive capture")
	hosts := flag.String("hosts", "", "file with a JSON array of remote worker endpoints: the url and the certificate (PEM) of each host service; needs --identity-key and --identity-certificate")
	coordListen := flag.String("coordinator-listen", "", "coordinator listen address; default 127.0.0.1:0")
	coordHost := flag.String("coordinator-host", "", "coordinator host reachable from remote workers")
	sourceFormat := flag.String("source-format", prep.RecipeFormat, "source format; only git-recipe-v2 is supported")
	output := flag.String("output", "archive", "what the build leaves besides the log and the outcome: archive (artifacts.tar), none, or head (keep the head workspace)")
	hostSlots := flag.Int("host-slots", 0, "compilers that may run at once on this machine across all builds with a head worker; 0 for no bound")
	keepFailedHead := flag.Bool("keep-failed-head", false, "with --output head: keep the head workspace also when Lake ran to its end with failed jobs")
	workerCache := flag.Bool("worker-cache", false, "restore native cache inputs into fresh worker workspaces without compiling")
	dropSetup := flag.Bool("drop-setup", false, "delete each job's setup files on the head once the job succeeded")
	cacheProfile := flag.String("lake-cache-profile", "", "operator-owned native Lake cache configuration; never contains upload credentials")
	cacheProfiles := flag.String("lake-cache-profiles", "", "with --attempt: directory of the installed per-project native Lake cache profiles, DIR/<cache key>/<project>/profile.json; the attempt's project selects one, and the head's Lake runs in the offline executor's sandbox")
	cacheOutbox := flag.String("cache-outbox", "", "persistent pending native cache archives for local workers")
	releaseTimeout := flag.Duration("release-timeout", 2*time.Minute, "deadline for the release of one workspace at the end")
	deadline := flag.Duration("deadline", 0, "longest time of the build; a build that passes it stops and fails with the reason \"deadline\"; 0 for none")
	cancelFile := flag.String("cancel-file", "", "a signal is a cancellation only when this file exists; otherwise the build fails with the reason \"interrupted\"")
	headWorkerSlots := flag.Int("head-worker-slots", 0, "job slots of the head worker, a worker on the head's own files; it takes jobs first and needs no transfers")
	attemptName := flag.String("attempt", "", "run the attempt of this name that the machine's host service accepted; the attempt gives the build its name, source, arguments, output, worker hosts and deadline")
	hostState := flag.String("host-state", "", "with --attempt: the state directory of the machine's host service")
	peersFile := flag.String("peers", "", "with --attempt: JSON object from machine name to the endpoint (url and certificate) of its host service; needs --identity-key and --identity-certificate")
	identityKey := flag.String("identity-key", "", "key (PEM) with which the build calls the host services of its workers: on a head, the key of the head's host service; required with --attempt")
	identityCertificate := flag.String("identity-certificate", "", "certificate (PEM) of --identity-key")
	flag.Parse()
	required := []*string{root, dir, bundle, tc, bin}
	if *attemptName != "" {
		// The attempt decides these.
		flag.Visit(func(f *flag.Flag) {
			switch f.Name {
			// An attempt's native cache comes only from
			// --lake-cache-profiles, which needs the offline executor.
			case "frontend", "toolchain-root", "state", "result", "bundle", "digest", "attempt-id", "hosts", "worker-cache", "output", "keep-failed-head", "deadline", "cancel-file", "lake-cache-profile":
				die(fmt.Errorf("--%s does not combine with --attempt", f.Name))
			}
		})
		if flag.NArg() != 0 {
			die(fmt.Errorf("Lake arguments do not combine with --attempt"))
		}
		required = []*string{hostState, bin, tableFile}

	} else if *hostState != "" || *peersFile != "" || *cacheProfiles != "" {
		die(fmt.Errorf("--host-state, --peers and --lake-cache-profiles need --attempt"))
	}
	if *cacheProfiles != "" && *cacheProfile != "" {
		die(fmt.Errorf("--lake-cache-profile does not combine with --lake-cache-profiles"))
	}
	for _, field := range required {
		if *field == "" {
			die(fmt.Errorf("--state, --result, --bundle and --toolchain-root are required; an attempt needs --host-state, --bin-dir and --toolchains"))
		}
		*field, err = filepath.Abs(*field)
		if err != nil {
			die(err)
		}
	}
	mirrors := filepath.Join(*root, "git-mirrors")
	layout := hoststate.Layout(*hostState)
	if *attemptName != "" {
		// The build uses the workspace manager of the machine's host service: one
		// set of workspaces and mirrors for both roles of the machine, and the
		// same limit on Git origins.
		*root, mirrors = layout.Workspaces(), layout.Mirrors()
	}
	materialize, err := workspace.SelectMaterializer(*sourceFormat, mirrors, *attemptName != "")
	if err != nil {
		die(err)
	}
	var endpoints []hostservice.Endpoint
	if *hosts != "" {
		f, e := os.Open(*hosts)
		if e != nil {
			die(e)
		}
		e = buildcontext.Decode(f, &endpoints)
		f.Close()
		if e != nil {
			die(e)
		}
		if len(endpoints) == 0 {
			die(fmt.Errorf("hosts array must not be empty"))
		}
	}
	// Remote workers and an attempt need the identity (buildrun.Config, attemptrun.Run).
	var identity tls.Certificate
	if *identityKey != "" || *identityCertificate != "" {
		if identity, err = servicetls.LoadIdentity(servicetls.ServiceHost, *identityKey, *identityCertificate); err != nil {
			die(err)
		}
	}
	p, err := workspace.NewLocal(*root, materialize)
	if err != nil {
		die(err)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	name := frontend.Name(*driver)
	if *attemptName == "" {
		if *driver == "" {
			die(fmt.Errorf("invalid frontend %q", *driver))
		}
		*tc, err = name.Root(*tc)
		if err != nil {
			die(err)
		}
	}
	config := buildrun.Config{
		Frontend: name, CriticalPath: true,
		Workspaces: p, Directory: *dir, WorkerBinary: filepath.Join(*bin, "worker"), StubBinary: filepath.Join(*bin, "stub"), Workers: *workers, Slots: *slots, ReadyTimeout: *ready,
		AssignmentTTL: *assignmentTTL, OutputTimeout: *outputTimeout,
		Spec:          workspace.Spec{Version: workspace.Version, AttemptID: *id, ParticipantID: "head", Source: workspace.Source{Format: prep.RecipeFormat, Location: *bundle, SHA256: *digest}, ToolchainRoot: *tc, CacheKey: *cacheKey, ToolchainSHA256: *toolchainSHA},
		RemoteWorkers: endpoints, Identity: identity, CoordinatorListen: *coordListen, CoordinatorHost: *coordHost, Output: buildrun.Output(*output), KeepFailedHead: *keepFailedHead, HeadWorkerSlots: *headWorkerSlots, HostSlots: *hostSlots, WorkerCache: *workerCache, DropSetup: *dropSetup, ReleaseTimeout: *releaseTimeout, Deadline: *deadline, CancelFile: *cancelFile,
		Targets: flag.Args(), Stdout: os.Stdout, Stderr: os.Stderr,
	}
	if *tableFile != "" {
		config.Toolchains, err = buildcontext.LoadToolchains(*tableFile)
		if err != nil {
			die(err)
		}
	}
	config.CacheOutbox = *cacheOutbox
	config.Executor = executor
	if *cacheProfile != "" {
		config.LakeCache, err = buildcontext.LoadCacheProfile(*cacheProfile)
		if err != nil {
			die(err)
		}
	}
	if *cacheProfiles != "" {
		// The attempt's project selects the profile (attemptrun.Configure).
		if err := cacheprofiles.ValidDirectory(*cacheProfiles); err != nil {
			die(err)
		}
		config.LakeCacheProfiles = *cacheProfiles
	}
	var result buildrun.Result
	if *attemptName != "" {
		// A file that cannot be read stops the process before it takes the
		// attempt. The build reads the file again for late workers.
		if _, e := attemptrun.LoadPeers(*peersFile); e != nil {
			die(e)
		}
		// The attempt's record alone decides the scheduler (buildrun.Config.CriticalPath).
		os.Unsetenv("LAKE_CRITICAL_PATH_SLOTS")
		os.Unsetenv("LAKE_CRITICAL_PATH_PROFILE")
		result, err = attemptrun.Run(ctx, layout, *attemptName, *peersFile, config, func(build buildrun.Config) {
			if os.Getenv("LEAN_NUM_THREADS") == "" {
				os.Setenv("LEAN_NUM_THREADS", fmt.Sprint(attemptrun.LakeThreads(build)))
			}
			// The time limit of the attempt's unit. systemd cannot set it
			// for one instance of the unit template, so the process ends
			// itself. systemd then stops what is left of the unit
			// (KillMode=control-group), and the attempt store reads the
			// attempt as ended.
			time.AfterFunc(build.Deadline+attemptrun.ExitMargin, func() {
				die(fmt.Errorf("the attempt did not end within %s after its deadline", attemptrun.ExitMargin))
			})
		})
		if errors.Is(err, attempt.ErrOver) {
			// Nothing ran, and the machine reports the attempt as ended.
			die(err)
		}
	} else {
		result, err = buildrun.Run(ctx, config)
	}
	_ = json.NewEncoder(os.Stderr).Encode(result)
	// The exit status is the build's outcome: 0 for a build that succeeded
	// with its outputs, Lake's own status for a build that failed, 1
	// otherwise. What the build could not release is in the result
	// (cleanup, cleanup_error) and does not change the status.
	if result.CleanupError != "" {
		fmt.Fprintln(os.Stderr, "cuenca-build: cleanup is not complete:", result.CleanupError)
	}
	if err != nil {
		if result.Failure == buildrun.FailureBuild && *result.BuildExitCode > 0 {
			os.Exit(*result.BuildExitCode)
		}
		die(err)
	}
}

func die(err error) { fmt.Fprintln(os.Stderr, "cuenca-build:", err); os.Exit(1) }
