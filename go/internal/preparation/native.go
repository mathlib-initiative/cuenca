package preparation

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/execution"
	"github.com/mathlib-initiative/cuenca/go/internal/frontend"
	"github.com/mathlib-initiative/cuenca/go/internal/prep"
)

//go:embed locked.lean
var lockedLoader []byte

// Native selects installed software and the host's own Git object store.
// None of these paths are request inputs.
type Native struct {
	Toolchains       buildcontext.ToolchainTable
	Executor         execution.Profile
	Mirrors, Runtime string
	// Cgroup is the host unit's delegated subtree. Only standalone tests omit it.
	Cgroup string
}

// Run prepares a fresh checkout from a verified (possibly patched) recipe.
// No path selected by a hook is used to construct a mount.
func (n Native) Run(ctx context.Context, staging string, input io.Reader, result Result, mode string, out io.Writer) error {
	tc, ok := n.Toolchains[result.Toolchain]
	if !ok {
		return fmt.Errorf("unsupported toolchain: %s", result.Toolchain)
	}
	if n.Executor.Mode != "offline" {
		return fmt.Errorf("native preparation requires offline execution")
	}
	if err := n.Executor.Validate(); err != nil {
		return err
	}
	if mode != "post_update" && mode != "locked" {
		return fmt.Errorf("invalid preparation mode")
	}
	o, err := prep.OpenRecipe(ctx, input, result.SourceSHA256, tc.Directory, staging)
	if err != nil {
		return err
	}
	defer o.Close()
	dest := filepath.Join(staging, "checkout")
	c, err := o.Materialize(ctx, dest, n.Mirrors)
	if err != nil {
		return fmt.Errorf("restore pinned Git objects: %w", err)
	}
	loader := filepath.Join(staging, "locked.lean")
	if err := os.WriteFile(loader, lockedLoader, 0600); err != nil {
		return err
	}
	var group *os.File
	if n.Cgroup != "" {
		group, err = preparationGroup(n.Cgroup)
		if err != nil {
			return fmt.Errorf("limit offline Lake: %w", err)
		}
		defer os.Remove(group.Name())
		defer group.Close()
	}
	run := func(verify bool) error {
		const repo = "/state/workspace"
		pkg := "/state/" + c.PackageRoot()
		args := []string{"--json-status-fd", "3", "--die-with-parent", "--new-session", "--unshare-user", "--unshare-pid", "--unshare-ipc", "--unshare-uts", "--unshare-net", "--disable-userns", "--assert-userns-disabled", "--cap-drop", "ALL",
			"--ro-bind", n.Executor.RootFS, "/", "--proc", "/proc", "--dev", "/dev",
			"--size", strconv.Itoa(1 << 30), "--tmpfs", "/tmp",
			"--size", strconv.Itoa(16 << 20), "--tmpfs", "/state",
			"--ro-bind", tc.Directory, "/opt/lean", "--ro-bind", filepath.Join(dest, c.Workspace), repo,
			"--size", strconv.Itoa(256 << 20), "--tmpfs", pkg + "/.lake/config", "--clearenv",
			"--setenv", "PATH", "/opt/lean/bin:/usr/bin:/bin", "--setenv", "HOME", "/tmp", "--setenv", "LANG", "C.UTF-8", "--setenv", "LEAN_SYSROOT", "/opt/lean",
			"--setenv", "GIT_CONFIG_NOSYSTEM", "1", "--setenv", "GIT_CONFIG_GLOBAL", "/dev/null", "--setenv", "GIT_OPTIONAL_LOCKS", "0", "--setenv", "GIT_ALLOW_PROTOCOL", "", "--setenv", "GIT_TERMINAL_PROMPT", "0",
			"--setenv", "MATHLIB_NO_CACHE_ON_UPDATE", "1", "--setenv", "LAKE_NO_CACHE", "true", "--setenv", "LAKE_ARTIFACT_CACHE", "false", "--setenv", "LEAN_NUM_THREADS", "4"}
		if verify {
			args = append(args, "--chdir", pkg, "--", "/opt/lean/bin/lake", "--reconfigure", "resolve-deps")
		} else {
			for _, d := range result.Dependencies {
				name := prep.DependencyDirectory(d.Name)
				dir := filepath.Join(dest, c.LakeDir, "packages", name)
				target := pkg + "/.lake/packages/" + name
				args = append(args, "--bind", dir, target, "--ro-bind", dir+"/.git", target+"/.git")
			}
			// Compile the small loader against the selected Lake. Interpreted Lean
			// cannot evaluate all compiled configuration hooks. Reserve 125 for
			// failures before the loader starts.
			args = append(args, "--ro-bind", loader, "/tmp/locked.lean", "--chdir", "/tmp", "--", "/bin/sh", "-ec",
				`lean -c locked.c locked.lean || exit 125
leanc -o locked locked.c -lLake -rdynamic || exit 125
cd "$1" || exit 125
exec /tmp/locked "$2"`, "prepare", pkg, mode)
		}
		cmd := exec.CommandContext(ctx, n.Executor.Bubblewrap, args...)
		if group != nil {
			setPreparationGroup(cmd, group)
		}
		return runLake(ctx, cmd, verify)
	}
	if err := run(false); err != nil {
		return err
	}
	if err := run(true); err != nil {
		return err
	}
	return o.Freeze(ctx, dest, out)
}

var errLake = errors.New("offline Lake failed")

func runLake(ctx context.Context, cmd *exec.Cmd, verify bool) error {
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	cmd.WaitDelay = 5 * time.Second
	var log bytes.Buffer
	cmd.Stdout = &limitedLog{&log}
	cmd.Stderr = cmd.Stdout
	finish, err := execution.TrackSandbox(cmd)
	if err != nil {
		return err
	}
	err = cmd.Run()
	statusErr := finish()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if statusErr != nil {
		return fmt.Errorf("offline Lake launcher: %w (%v): %s", statusErr, err, log.String())
	}
	// Shell setup and exec errors (125-127) and signal deaths are not
	// ordinary Lake failures. Do not classify by the project's log text.
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() > 0 && exit.ExitCode() < 125 {
		return fmt.Errorf("%w (verify=%t): %v: %s", errLake, verify, err, strings.TrimSpace(log.String()))
	}
	if err != nil {
		return fmt.Errorf("offline Lake (verify=%t): %w: %s", verify, err, log.String())
	}
	return nil
}

type limitedLog struct{ b *bytes.Buffer }

func (l *limitedLog) Write(p []byte) (int, error) {
	l.b.Write(p)
	if l.b.Len() > MaxLogBytes {
		l.b.Next(l.b.Len() - MaxLogBytes)
	}
	return len(p), nil
}

func (s *Store) derive(record Record, result Result) Result {
	fail := func(err error) Result {
		return s.derivationFailure(record.Spec.Name, err)
	}
	n := *s.config.Native
	tc, ok := n.Toolchains[result.Toolchain]
	if !ok {
		return Result{State: Failed, Reason: ReasonSource, Message: "unsupported toolchain: " + result.Toolchain, Toolchain: result.Toolchain}
	}
	root, resolveErr := record.Spec.Frontend.Root(tc.Directory)
	if resolveErr != nil {
		return fail(resolveErr)
	}
	tc.Directory = root
	if err := frontend.CheckInstallation(tc.Directory); err != nil {
		return Result{State: Failed, Reason: ReasonSource, Message: fmt.Sprintf("%s: %v", result.Toolchain, err), Toolchain: result.Toolchain}
	}
	// The per-preparation copy keeps simultaneous choices independent.
	n.Toolchains = buildcontext.ToolchainTable{result.Toolchain: tc}
	result.ToolchainSHA256 = tc.SHA256
	name := record.Spec.Name
	ctx, cancel := context.WithDeadline(context.Background(), record.Deadline())
	defer cancel()
	go func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if exists(s.control(name, "cancel")) {
					cancel()
					return
				}
			}
		}
	}()
	dir := filepath.Join(s.dir(name), "derive")
	if err := os.RemoveAll(dir); err != nil {
		return fail(err)
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return fail(err)
	}
	defer os.RemoveAll(dir)
	src, err := openRegular(filepath.Join(s.config.Sources, result.SourceSHA256))
	if err != nil {
		return fail(err)
	}
	defer src.Close()
	f, err := s.stageSource()
	if err != nil {
		return fail(err)
	}
	defer os.Remove(f.Name())
	defer f.Close()
	h := sha256.New()
	err = n.Run(ctx, dir, src, result, record.Prepare, io.MultiWriter(h, f))
	if exists(s.control(name, "cancel")) {
		return Result{State: Cancelled}
	}
	if err != nil {
		return fail(err)
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	size, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return fail(err)
	}
	result.SourceSHA256, result.SourceBytes = hex.EncodeToString(h.Sum(nil)), size
	if err := s.checkDerived(record, dir, result.SourceSHA256); err != nil {
		return fail(err)
	}
	if err := s.installSource(f, result.SourceSHA256); err != nil {
		return storageFailure(err)
	}
	return result
}

func (s *Store) derivationFailure(name string, err error) Result {
	reason := ReasonInfrastructure
	if errors.Is(err, errLake) || errors.Is(err, errDiverged) {
		reason = ReasonSource
		// The controller copies this log before releasing the preparation.
		// Replace the capture log atomically, never append to a sandbox file.
		if e := writeFile(s.out(name, "log"), []byte(err.Error()+"\n")); e != nil {
			return storageFailure(e)
		}
	}
	return Result{State: Failed, Reason: reason, Message: clean(err.Error())}
}
