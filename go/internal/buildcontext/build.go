package buildcontext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attemptid"
	"github.com/mathlib-initiative/cuenca/go/internal/envutil"
	"github.com/mathlib-initiative/cuenca/go/internal/frontend"
)

// Build runs local Lake for cuenca-prep, without distributed execution.
// It holds the head roots and the use lock through Lake's exit.
func Build(ctx context.Context, filename string, args, base []string, stdout, stderr io.Writer) error {
	return BuildReporting(ctx, filename, BuildRequest{Arguments: args, local: true}, base, nil, "", stdout, stderr, nil)
}

// PackLogName is the file beside the output map that lists finished
// native packs for early uploads.
const PackLogName = "cache-packs.jsonl"

// AfterBuildError is a failure of a step after Lake's build command ended: the
// adoption of the output map or the ingest of the new artifacts. It does not
// change what Lake built.
type AfterBuildError struct{ Err error }

func (e *AfterBuildError) Error() string { return e.Err.Error() }
func (e *AfterBuildError) Unwrap() error { return e.Err }

// AfterBuild joins the failures after the build in err, or is nil.
func AfterBuild(err error) error {
	var found []error
	var walk func(error)
	walk = func(err error) {
		if after, ok := err.(*AfterBuildError); ok {
			found = append(found, after.Err)
			return
		}
		switch e := err.(type) {
		case interface{ Unwrap() []error }:
			for _, inner := range e.Unwrap() {
				walk(inner)
			}
		case interface{ Unwrap() error }:
			walk(e.Unwrap())
		}
	}
	walk(err)
	return errors.Join(found...)
}

// BuildRequest pairs the selected frontend with the original build arguments.
type BuildRequest struct {
	Frontend  frontend.Name
	Arguments []string
	local     bool // only the local cuenca-prep baseline
}

// BuildReporting runs the selected frontend on a prepared head workspace. With a
// cache it uses standard Lake mapping import and artifact restoration.
// The driver declares the outputs for the head audit.
//
// With cache.Sandbox, every Lake command runs in Bubblewrap (lake_sandbox.go)
// and sees the shared artifacts through an overlay. After the last command,
// with the store lock still held, the verified new artifacts move into the
// store (cache_ingest.go).
//
// A non-nil exited is called with the result of Lake's build command as soon
// as that command ends, before the steps after it. The error that
// BuildReporting returns then joins that result and the failures of those
// steps, as AfterBuildError.
func BuildReporting(ctx context.Context, filename string, request BuildRequest, base []string, cache *CacheProfile, outputs string, stdout, stderr io.Writer, exited func(error)) (err error) {
	err = request.Frontend.Validate()
	if err != nil {
		return err
	}
	if err := cache.Validate(); err != nil {
		return err
	}
	var sandbox *LakeSandbox
	if cache != nil && cache.Sandbox != nil {
		// Shared outputs/ would need write access to the store.
		if !cache.IsolateMappings {
			return fmt.Errorf("a sandboxed Lake build requires isolated cache mappings")
		}
		if err := cache.Sandbox.Validate(); err != nil {
			return err
		}
		sandbox = cache.Sandbox
	}
	c, useLock, err := Acquire(filename)
	if err != nil {
		return err
	}
	if useLock != nil {
		defer useLock.Close()
	}
	if !request.local {
		if err := frontend.CheckInstallation(c.ToolchainRoot); err != nil {
			return err
		}
	}
	ownership, err := attemptid.ClaimRoots(c.AttemptID, c.Workspace, c.LakeDir)
	if err != nil {
		return err
	}
	defer ownership.Close()
	env := envutil.Overlay(c.Environment(base), map[string]string{
		"LAKE_DIST_ATTEMPT": c.AttemptID, "LAKE_DIST_HEAD_WORKSPACE": c.Workspace, "LAKE_DIST_HEAD_LAKE_DIR": c.LakeDir,
	})
	inherit := ownership.Files()
	if useLock != nil {
		inherit = append(inherit, useLock)
	}
	// The record of the maps that an earlier build of this workspace imported
	// (cache_template.go). A successful full build replaces it.
	recorded := filepath.Join(filepath.Dir(filename), TemplateMaps)
	if cache == nil {
		if err := os.RemoveAll(recorded); err != nil {
			return err
		}
	}
	recordMaps := func() error { return nil }
	var cacheLock *os.File
	var overlay *buildOverlay
	// lakeMap is where Lake writes the output map: outputs, or a private
	// directory with a sandbox.
	var lakeMap string
	if cache != nil {
		lakeMap = outputs
		if cache.IsolateMappings {
			env = envutil.Overlay(withoutCacheOverrides(env), map[string]string{"LAKE_NO_CACHE": "true"})
		}
		if cache.CacheKey != c.CacheKey {
			return fmt.Errorf("Lake cache environment differs from the build")
		}
		if !filepath.IsAbs(outputs) || envutil.Value(env, "LAKE_DIST_PRODUCED_LOG") == "" {
			return fmt.Errorf("Lake cache requires an absolute output map and the produced log")
		}
		if err := os.MkdirAll(cache.Directory, 0700); err != nil {
			return err
		}
		cacheLock, err = LockCache(ctx, cache.Directory, StoreLockWait)
		if err != nil {
			return fmt.Errorf("native Lake cache already in use: %w", err)
		}
		defer cacheLock.Close()
		inherit = append(inherit, cacheLock)
		// Remote packs leave best-effort upload hints beside the output map
		// (stub/packlog.go). The deployment publisher reads them from there.
		packLog := filepath.Join(filepath.Dir(outputs), PackLogName)
		env = envutil.Overlay(env, map[string]string{
			"LAKE_ARTIFACT_CACHE": "true", "LAKE_RESTORE_ARTIFACTS": "true", "LAKE_CACHE_DIR": cache.Directory,
			"LAKE_CONFIG": cache.Config, "LAKE_CACHE_KEY": "",
			"LAKE_DIST_CACHE_PACK":         "1",
			"LAKE_DIST_CACHE_CHANGED_ONLY": "1",
			"LAKE_DIST_PACK_LOG":           packLog,
		})
		if sandbox != nil {
			// Lake writes the output map into a private bound directory. The
			// map moves to outputs only after a settled build, so a build
			// that dies never leaves an empty or partial map as evidence.
			mapDir, err := os.MkdirTemp(filepath.Dir(outputs), "lake-map-")
			if err != nil {
				return err
			}
			defer os.RemoveAll(mapDir)
			lakeMap = filepath.Join(mapDir, filepath.Base(outputs))
			// The pack log is a live hint for early uploads, so it is bound
			// at its path. Left empty, it is removed again.
			created, err := createSandboxFile(packLog)
			if err != nil {
				return err
			}
			if created {
				defer removeIfEmpty(packLog)
			}
			overlay, err = openBuildOverlay(cache, c.AttemptID, stderr)
			if err != nil {
				return err
			}
		}
	}
	runner := newHeadRunner(c, sandbox, inherit)
	if overlay != nil {
		runner.mounts.writable = append(append(runner.mounts.writable, cache.Writable...), filepath.Dir(lakeMap),
			filepath.Join(filepath.Dir(outputs), PackLogName))
		runner.sync = cacheLock
		runner.mounts.store = cache.Directory
		runner.mounts.lowers = overlay.lowers
		runner.mounts.upper, runner.mounts.work = overlay.upper, overlay.work
		// Ingest runs after Lake's last command and before the store lock is
		// released, whatever Lake's result.
		defer func() {
			result := err
			if e := overlay.finish(nil, !runner.unsettled, stderr); e != nil {
				err = errors.Join(result, &AfterBuildError{e})
			}
		}()
	}
	run := func(arguments []string) error {
		return runner.run(ctx, env, arguments, stdout, stderr)
	}
	if cache != nil {
		dir, err := os.MkdirTemp(filepath.Dir(outputs), "lake-cache-inputs-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		config, err := freezeCacheConfig(cache, dir)
		if err != nil {
			return err
		}
		env = envutil.Overlay(env, map[string]string{"LAKE_CONFIG": config})
		maps, err := freezeCacheMappings(cache, dir)
		if err != nil {
			return err
		}
		profile, err := json.MarshalIndent(cache, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(filepath.Dir(outputs), "lake-cache-profile.json"), profile, 0600); err != nil {
			return err
		}
		if cache.IsolateMappings && FullBuild(request.Arguments) {
			recordMaps = func() error { return recordWorkspaceMaps(recorded, c, cache, maps) }
		}
		// The frozen inputs (config, maps, an imported delta) are read-only
		// in the sandbox. A private view inside dir is bound writable after
		// them.
		runner.mounts.readOnly = append(runner.mounts.readOnly, dir)
		useView := func(view string) {
			env = envutil.Overlay(env, map[string]string{"LAKE_CACHE_DIR": view})
			runner.mounts.view = view
		}
		imported, cleanup, err := importMappings(c, cache, config, maps, dir, recorded, sandbox != nil, useView, run, stderr)
		defer cleanup()
		if err != nil {
			return err
		}
		if len(maps) > 0 {
			imported.log(stderr, len(maps))
		}
		// An infrastructure retry adds its retry map to the isolated view
		// only, after every reusable import is sealed (cache_retry.go).
		if cache.RetryMap != nil {
			used, err := importRetryMap(c, cache, dir, run, stderr)
			if err != nil {
				return err
			}
			// A restored pack may have no published row. Have this Lake
			// record the outputs it uses, including those it restores.
			if used {
				env = envutil.Overlay(env, map[string]string{"LAKE_DIST_CACHE_CHANGED_ONLY": "0"})
			}
		}
	}
	var command frontend.Command
	if request.local {
		command = frontend.Lake(c.PackagesFile, append([]string{"build"}, request.Arguments...))
	} else {
		command = frontend.Build(c.PackagesFile, request.Arguments, lakeMap)
	}
	err = runner.execute(ctx, env, command, stdout, stderr)
	if exited != nil {
		exited(err)
	}
	if err == nil && !runner.unsettled {
		// The record only saves imports for a later build; its loss costs time.
		if e := recordMaps(); e != nil {
			cacheIndexLog(stderr, "record the workspace maps: %v", e)
		}
	}
	if cache != nil && lakeMap != outputs && !runner.unsettled {
		// Lake writes the map also when the build fails; keep that evidence.
		if e := adoptOutputMap(lakeMap, outputs); e != nil {
			return errors.Join(err, &AfterBuildError{e})
		}
	}
	if cache != nil && err == nil && !runner.unsettled {
		if info, e := os.Lstat(outputs); e != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return &AfterBuildError{fmt.Errorf("build driver succeeded without an output map")}
		}
	}
	return err
}

// adoptOutputMap moves the map that a sandboxed Lake wrote to its final path.
// It runs after the sandbox has ended. A missing map stays missing; anything
// but a regular file is refused, so a link never becomes evidence.
func adoptOutputMap(lakeMap, outputs string) error {
	info, err := os.Lstat(lakeMap)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("Lake output map is not a regular file")
	}
	return os.Rename(lakeMap, outputs)
}

// emptyGroup kills the processes that are left in a process group. On a
// system where a fork does not start again for a signal to its group (macOS),
// the one signal of a cancellation does not reach a child whose parent was
// inside fork at that moment, and Lake forks a stub for every job. Such a
// child keeps the use lock open, so the release of the workspace would
// fail. Linux starts the fork again, and the loop ends at its first signal.
// The bound covers a group whose dead members nobody reaps: a signal to them
// succeeds for as long as they exist.
func emptyGroup(pgid int) {
	for deadline := time.Now().Add(200 * time.Millisecond); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if syscall.Kill(-pgid, syscall.SIGKILL) != nil {
			return
		}
	}
}
