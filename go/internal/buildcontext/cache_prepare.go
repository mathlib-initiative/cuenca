package buildcontext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attemptid"
	"github.com/mathlib-initiative/cuenca/go/internal/diaglog"
	"github.com/mathlib-initiative/cuenca/go/internal/envutil"
	"github.com/mathlib-initiative/cuenca/go/internal/frontend"
)

// CachePreparation records dependency preparation and a cache-only target run.
// CacheMiss means Lake needs compilation for at least one target; it is not a
// failed compiler result.
type CachePreparation struct {
	// LoggingError reports incomplete diagnostics, separately from cache restore.
	LoggingError        string   `json:"logging_error,omitempty"`
	DependenciesOnly    bool     `json:"dependencies_only,omitempty"`
	MathlibCacheGet     bool     `json:"mathlib_cache_get,omitempty"`
	MathlibCacheSeconds float64  `json:"mathlib_cache_seconds,omitempty"`
	Version             int      `json:"version"`
	AttemptID           string   `json:"attempt_id"`
	ParticipantID       string   `json:"participant_id"`
	SourceSHA256        string   `json:"source_sha256"`
	CacheKey            string   `json:"cache_key"`
	ConfigSHA256        string   `json:"config_sha256"`
	MappingSHA256       []string `json:"mapping_sha256"`
	ExitCode            int      `json:"exit_code"`
	CacheMiss           bool     `json:"cache_miss"`
}

// privateCacheView shares only Lake's artifact files. Its input/output
// mappings stay private, so a later request cannot inherit a previous map merely
// because both requests use the same persistent artifact directory.
// Lake 4.37 uses <cache>/artifacts and <cache>/outputs (Lake.Config.Cache).
// Unsandboxed, artifacts is a link to the shared directory and, like stock
// Lake, trusts the host's local artifact store. Sandboxed (mountPoint), it is
// an empty mount point for the overlay.
func privateCacheView(directory, shared string, mountPoint bool) (string, error) {
	if err := os.MkdirAll(filepath.Join(shared, "artifacts"), 0700); err != nil {
		return "", err
	}
	view := filepath.Join(directory, "cache")
	if err := os.Mkdir(view, 0700); err != nil {
		return "", err
	}
	if err := os.Mkdir(filepath.Join(view, "outputs"), 0700); err != nil {
		return "", err
	}
	if err := cacheViewArtifacts(view, shared, mountPoint); err != nil {
		return "", err
	}
	return view, nil
}

// cacheViewArtifacts makes <view>/artifacts: the overlay mount point of a
// sandboxed phase, or else a link to the shared artifact directory.
func cacheViewArtifacts(view, shared string, mountPoint bool) error {
	if mountPoint {
		return os.Mkdir(filepath.Join(view, "artifacts"), 0700)
	}
	return os.Symlink(filepath.Join(shared, "artifacts"), filepath.Join(view, "artifacts"))
}

// PrepareCache restores ordinary Lake artifacts into a prepared source
// workspace without compiling requested targets or submitting jobs. The optional
// Mathlib cache executable may compile its own helper locally. The input mappings
// are frozen before Lake starts. Cached artifact files persist between
// builds; output mappings and restore diagnostics belong to this invocation.
// The caller must run this before starting the workspace's compiler worker.
func PrepareCache(ctx context.Context, filename string, targets, base []string, cache *CacheProfile, logDir string, stdout, stderr io.Writer) (CachePreparation, error) {
	return prepareCache(ctx, filename, targets, base, cache, logDir, nil, stdout, stderr, cacheProject)
}

// PrepareCacheLocked is for a workspace manager that already holds the use lock
// exclusively. It inherits that lock into Lake but does not close the caller's
// descriptor. The descriptor must name this workspace's canonical use lock.
func PrepareCacheLocked(ctx context.Context, filename string, targets, base []string, cache *CacheProfile, logDir string, ownedUseLock *os.File, stdout, stderr io.Writer) (CachePreparation, error) {
	if ownedUseLock == nil {
		return CachePreparation{}, fmt.Errorf("cache preparation needs the held workspace use lock")
	}
	return prepareCache(ctx, filename, targets, base, cache, logDir, ownedUseLock, stdout, stderr, cacheProject)
}

// PrepareWorkerInputsLocked verifies the frozen cache inputs without running
// Lake or restoring artifacts. Workers fetch job inputs on demand.
func PrepareWorkerInputsLocked(ctx context.Context, filename string, targets, base []string, cache *CacheProfile, logDir string, ownedUseLock *os.File, stdout, stderr io.Writer) (CachePreparation, error) {
	if ownedUseLock == nil {
		return CachePreparation{}, fmt.Errorf("worker preparation requires a held use lock")
	}
	return prepareCache(ctx, filename, targets, base, cache, logDir, ownedUseLock, stdout, stderr, cacheWorkerInputs)
}

// PrepareDependenciesLocked runs only the optional standard dependency cache
// executable. The head's ordinary build imports native maps and checks targets
// later, so preparation does not walk the project graph twice. It adds the
// steps cache_overlay (sandboxed only), cache_inputs and mathlib to the
// context's diaglog.PhaseTimes.
func PrepareDependenciesLocked(ctx context.Context, filename string, targets, base []string, cache *CacheProfile, logDir string, ownedUseLock *os.File, stdout, stderr io.Writer) (CachePreparation, error) {
	if ownedUseLock == nil || cache == nil || cache.MathlibCacheDirectory == "" {
		return CachePreparation{}, fmt.Errorf("dependency preparation requires a held use lock and Mathlib cache directory")
	}
	return prepareCache(ctx, filename, targets, base, cache, logDir, ownedUseLock, stdout, stderr, cacheDependencies)
}

type cachePreparationMode uint8

const (
	cacheProject cachePreparationMode = iota
	cacheDependencies
	cacheWorkerInputs
)

func prepareCache(ctx context.Context, filename string, targets, base []string, cache *CacheProfile, logDir string, ownedUseLock *os.File, stdout, stderr io.Writer, mode cachePreparationMode) (receipt CachePreparation, err error) {
	dependenciesOnly := mode != cacheProject
	var logDrain LogDrain
	defer func() {
		if e := logDrain.Err(); e != nil {
			receipt.LoggingError = e.Error()
		}
	}()
	stdout, stderr = logDrain.Writer("stdout", stdout), logDrain.Writer("stderr", stderr)
	if cache == nil {
		return receipt, fmt.Errorf("cache preparation requires a pinned profile")
	}
	if err = cache.Validate(); err != nil {
		return receipt, err
	}
	// Worker input preparation runs no Lake command, so it needs no sandbox.
	var sandbox *LakeSandbox
	if cache.Sandbox != nil && mode != cacheWorkerInputs {
		if err = cache.Sandbox.Validate(); err != nil {
			return receipt, err
		}
		sandbox = cache.Sandbox
	}
	if !filepath.IsAbs(logDir) || filepath.Clean(logDir) != logDir {
		return receipt, fmt.Errorf("cache preparation log directory must be absolute and clean")
	}
	if len(targets) > 256 {
		return receipt, fmt.Errorf("too many cache preparation targets")
	}
	options := map[string]bool{"--wfail": true, "--iofail": true, "--no-build": true, "-v": true, "--verbose": true, "-q": true, "--quiet": true}
	for _, target := range targets {
		if target == "" || len(target) > 1024 || strings.ContainsAny(target, "\x00\n") || strings.HasPrefix(target, "-") && !options[target] {
			return receipt, fmt.Errorf("invalid cache preparation target or option")
		}
	}
	var c Description
	var useLock *os.File
	if ownedUseLock == nil {
		c, useLock, err = Acquire(filename)
		if useLock != nil {
			defer useLock.Close()
		}
	} else {
		c, err = Load(filename)
		if err == nil {
			var held, named os.FileInfo
			held, err = ownedUseLock.Stat()
			if err == nil {
				named, err = os.Lstat(c.UseLock)
			}
			if err == nil && (!named.Mode().IsRegular() || !os.SameFile(held, named)) {
				err = fmt.Errorf("held use lock differs from the workspace lock")
			}
		}
		useLock = ownedUseLock
	}
	if err != nil {
		return receipt, err
	}
	if cache.CacheKey != c.CacheKey {
		return receipt, fmt.Errorf("Lake cache environment differs from the workspace")
	}
	// Dependency-only preparation does not run the project build, emit
	// an output map or consume a restore journal.
	if !dependenciesOnly {
		if e := frontend.CheckInstallation(c.ToolchainRoot); e != nil {
			return receipt, e
		}
	}
	ownership, err := attemptid.ClaimRoots(c.AttemptID, c.Workspace, c.LakeDir)
	if err != nil {
		return receipt, err
	}
	defer ownership.Close()
	if err = os.MkdirAll(logDir, 0700); err != nil {
		return receipt, err
	}
	if err = os.MkdirAll(cache.Directory, 0700); err != nil {
		return receipt, err
	}
	cacheLock, err := LockCache(ctx, cache.Directory, StoreLockWait)
	if err != nil {
		return receipt, fmt.Errorf("native Lake cache already in use: %w", err)
	}
	defer cacheLock.Close()
	inherit := ownership.Files()
	if useLock != nil {
		inherit = append(inherit, useLock)
	}
	runner := newHeadRunner(c, sandbox, append(inherit, cacheLock))
	if sandbox != nil {
		started := time.Now()
		overlay, e := openBuildOverlay(cache, c.AttemptID, stderr)
		if e != nil {
			return receipt, e
		}
		diaglog.AddPhase(ctx, "cache_overlay", started)
		runner.sync = cacheLock
		runner.mounts.store = cache.Directory
		runner.mounts.lowers = overlay.lowers
		runner.mounts.upper, runner.mounts.work = overlay.upper, overlay.work
		// Ingest runs after the last Lake command, before the store lock is
		// released, whatever the result.
		defer func() { err = overlay.finish(err, !runner.unsettled, stderr) }()
	}
	frozen := time.Now()
	private, err := os.MkdirTemp(logDir, "lake-cache-prepare-")
	if err != nil {
		return receipt, err
	}
	defer os.RemoveAll(private)
	config, err := freezeCacheConfig(cache, private)
	if err != nil {
		return receipt, err
	}
	mappings, err := freezeCacheMappings(cache, private)
	if err != nil {
		return receipt, err
	}
	diaglog.AddPhase(ctx, "cache_inputs", frozen)
	view, err := privateCacheView(private, cache.Directory, sandbox != nil)
	if err != nil {
		return receipt, err
	}
	restored := filepath.Join(logDir, "cache-restored.log")
	if sandbox != nil {
		// The sandbox binds this exact journal. Left empty, it is removed
		// again, so absence still means that nothing was restored.
		created, e := createSandboxFile(restored)
		if e != nil {
			return receipt, e
		}
		if created {
			defer removeIfEmpty(restored)
		}
	}
	// The frozen inputs are read-only; the view inside them is writable.
	runner.mounts.readOnly = append(runner.mounts.readOnly, private)
	runner.mounts.writable = append(append(runner.mounts.writable, cache.Writable...), restored)
	runner.mounts.view = view
	// Execution routing from the head must not reach preparation. Native
	// restoration uses no-build; the Mathlib helper can compile locally first.
	env := c.Environment(base)
	clean := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(key, "LAKE_") && !strings.HasPrefix(key, "MATHLIB_CACHE_") && !strings.HasPrefix(key, "AWS_") && !strings.HasPrefix(key, "AZURE_") && !strings.HasPrefix(key, "RCLONE_") {
			clean = append(clean, entry)
		}
	}
	env = envutil.Overlay(clean, map[string]string{
		"LAKE_DIST_ATTEMPT": c.AttemptID, "LAKE_DIST_HEAD_WORKSPACE": c.Workspace, "LAKE_DIST_HEAD_LAKE_DIR": c.LakeDir,
		// Package-release downloads stay disabled; native module artifacts are
		// controlled separately by LAKE_ARTIFACT_CACHE in the pinned Lake.
		"LAKE_NO_CACHE": "true", "LAKE_ARTIFACT_CACHE": "true", "LAKE_RESTORE_ARTIFACTS": "true", "LAKE_CACHE_DIR": view,
		"LAKE_CONFIG": config, "LAKE_DIST_CACHE_CHANGED_ONLY": "1",
		"LAKE_DIST_PRODUCED_LOG": restored,
	})
	// writable adds paths for one command only.
	run := func(args []string, out, errOut io.Writer, writable ...string) error {
		return runner.run(ctx, env, args, out, errOut, writable...)
	}
	if mode != cacheWorkerInputs && cache.MathlibCacheDirectory != "" {
		mathlibStarted := time.Now()
		mathlibDir := cache.mathlibDirectory()
		if err = os.MkdirAll(mathlibDir, 0700); err != nil {
			return receipt, err
		}
		// The free-space loop of the host holds the lock for a window or a
		// removal; the preparation waits for it as for the native store.
		mathlibLock, err := LockCache(ctx, cache.MathlibCacheDirectory, StoreLockWait)
		if err != nil {
			return receipt, fmt.Errorf("Mathlib cache already in use: %w", err)
		}
		defer mathlibLock.Close()
		runner.inherit = append(runner.inherit, mathlibLock)
		env = envutil.Overlay(env, map[string]string{"MATHLIB_CACHE_DIR": mathlibDir, "MATHLIB_CACHE_GET_URL": "https://cache.mathlib.org/mathlib4"})
		log, e := diaglog.Open(filepath.Join(logDir, "mathlib-cache-get.log"), diaglog.Default)
		if e != nil {
			return receipt, e
		}
		started := time.Now()
		mathlibLog := logDrain.Writer("mathlib-cache-get.log", log)
		// Only the helper sees the build's Mathlib archive directory.
		e = run([]string{"exe", "mathlib/cache", "get"}, io.MultiWriter(stdout, mathlibLog), io.MultiWriter(stderr, mathlibLog), mathlibDir)
		receipt.MathlibCacheSeconds = time.Since(started).Seconds()
		logDrain.Record("close mathlib-cache-get.log", log.Close())
		diaglog.AddPhase(ctx, "mathlib", mathlibStarted)
		if e != nil {
			var exit *exec.ExitError
			if ctx.Err() != nil || !errors.As(e, &exit) || exit.ExitCode() <= 0 {
				return receipt, fmt.Errorf("Mathlib cache get: %w", e)
			}
			fmt.Fprintln(stderr, "cuenca: build continues without the Mathlib cache")
		} else {
			receipt.MathlibCacheGet = true
		}
	}

	if !dependenciesOnly {
		for i, mapping := range mappings {
			if err = run(cache.Mappings[i].addArguments(mapping, cache), stdout, stderr); err != nil {
				return receipt, fmt.Errorf("import Lake cache mapping: %w", err)
			}
		}
	}
	receipt = CachePreparation{DependenciesOnly: dependenciesOnly, MathlibCacheGet: receipt.MathlibCacheGet, MathlibCacheSeconds: receipt.MathlibCacheSeconds, Version: 1, AttemptID: c.AttemptID, ParticipantID: c.ParticipantID, SourceSHA256: c.SourceSHA256, CacheKey: c.CacheKey, ConfigSHA256: cache.ConfigSHA256, MappingSHA256: make([]string, 0, len(cache.Mappings))}
	for _, mapping := range cache.Mappings {
		receipt.MappingSHA256 = append(receipt.MappingSHA256, mapping.SHA256)
	}
	if !dependenciesOnly {
		// Diagnostic policy belongs to the head build. Replayed warnings must
		// not turn an otherwise usable worker cache into a preparation failure.
		arguments := []string{"build", "--no-build"}
		for _, target := range targets {
			if target != "--wfail" && target != "--iofail" {
				arguments = append(arguments, target)
			}
		}
		err = run(arguments, stdout, stderr)
		if err != nil {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 3 {
				return receipt, fmt.Errorf("restore Lake cache: %w", err)
			}
			receipt.ExitCode, receipt.CacheMiss = 3, true
		}
	}
	if e := logDrain.Err(); e != nil {
		receipt.LoggingError = e.Error()
	}
	data, err := json.MarshalIndent(receipt, "", "  ")
	if err != nil {
		return receipt, err
	}
	if err = os.WriteFile(filepath.Join(logDir, "lake-cache-prepare.json"), append(data, '\n'), 0600); err != nil {
		return receipt, err
	}
	return receipt, nil
}
