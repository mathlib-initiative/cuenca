package buildcontext

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/envutil"
	"github.com/mathlib-initiative/cuenca/go/internal/execution"
	"github.com/mathlib-initiative/cuenca/go/internal/frontend"
	"golang.org/x/sys/unix"
)

// LakeSandbox runs a head Lake command in Bubblewrap. Repository code runs in
// Lake (package configurations, custom targets, the Mathlib cache helper), so
// the sandbox shows it only the head workspace, its own cache view, the
// toolchain and the files that the caller names. Host credentials, other
// workspaces, other projects' indices and the shared artifact store are
// absent; the store is visible only as the read-only lower layer of an
// overlay whose writes land in this phase's private upper directory.
//
// The sandbox keeps the host network namespace: Lake's stubs reach the
// coordinator and the workers, Lake reaches the cache service, and the
// Mathlib helper reaches its download host. It is therefore a boundary for
// admitted, operator-reviewed repositories, not for arbitrary forks.
type LakeSandbox struct {
	// Bubblewrap is the operator-installed, non-setuid bwrap. Overlay mounts
	// need bwrap 0.10 or later.
	Bubblewrap string
	// RootFS is the pinned runtime root filesystem. It needs the mount points
	// /proc, /dev, /tmp and /state, and one for every bound path outside /tmp
	// and /state, such as the toolchain.
	RootFS string
}

// Validate checks the host side of the sandbox. A failure stops the build:
// there is no unsandboxed fallback for a configured sandbox.
func (s *LakeSandbox) Validate() error {
	if s == nil {
		return fmt.Errorf("no Lake sandbox is configured")
	}
	if err := (execution.Profile{Mode: "offline", RootFS: s.RootFS, Bubblewrap: s.Bubblewrap}).Validate(); err != nil {
		return fmt.Errorf("Lake sandbox: %w", err)
	}
	for _, dir := range []string{"proc", "dev", "tmp", "state"} {
		info, err := os.Lstat(filepath.Join(s.RootFS, dir))
		if err != nil || !info.IsDir() {
			return fmt.Errorf("Lake sandbox root filesystem lacks the mount point /%s", dir)
		}
	}
	return nil
}

func cleanAbsolute(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && path != "/" && !strings.ContainsAny(path, "\x00\r\n")
}

// within reports whether path is root or lies below it.
func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// CreateSandboxFiles makes each missing path an empty regular file with mode
// 0600, so that the sandbox can bind exactly that file. An existing regular
// file stays as it is; a symbolic link or another file type is an error.
func CreateSandboxFiles(paths ...string) error {
	for _, path := range paths {
		if !cleanAbsolute(path) {
			return fmt.Errorf("sandbox file path must be absolute and clean: %q", path)
		}
		if _, err := createSandboxFile(path); err != nil {
			return err
		}
	}
	return nil
}

// createSandboxFile reports whether it created the file.
func createSandboxFile(path string) (bool, error) {
	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0600)
	if err == nil {
		return true, unix.Close(fd)
	}
	if !errors.Is(err, unix.EEXIST) {
		return false, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("sandbox file is not a regular file: %s", path)
	}
	return false, nil
}

// removeIfEmpty removes a file that createSandboxFile made and that the
// sandboxed command left empty, so that "absent" keeps meaning "not written".
func removeIfEmpty(path string) {
	if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && info.Size() == 0 {
		_ = os.Remove(path)
	}
}

// lakeMounts lists the host paths that a sandboxed Lake sees, each at its
// own path. Every other host path is absent.
type lakeMounts struct {
	toolchain          string
	readOnly, writable []string
	// view is the writable Lake cache directory (LAKE_CACHE_DIR). Its
	// artifacts directory is the overlay of lowers, the store's artifact
	// directories (a later one covers an earlier one), and upper, this
	// phase's private writes. work is the overlay's scratch directory, beside
	// upper.
	view, upper, work string
	lowers            []string
	// store is never bound; only its artifacts appear, through the overlay.
	store string
}

type sandboxBind struct {
	path     string
	target   string
	writable bool
}

// binds returns the bind mounts in mount order. A path comes after every
// path that contains it, so the innermost mount decides the access.
func (m lakeMounts) binds() ([]sandboxBind, error) {
	var binds []sandboxBind
	seen := map[string]bool{}
	add := func(path string, writable bool) error {
		if !cleanAbsolute(path) {
			return fmt.Errorf("Lake sandbox paths must be absolute and clean: %q", path)
		}
		if within("/proc", path) || within("/dev", path) || path == "/tmp" || path == "/state" {
			return fmt.Errorf("Lake sandbox cannot bind %s", path)
		}
		if mode, ok := seen[path]; ok {
			if mode != writable {
				return fmt.Errorf("Lake sandbox binds %s both read-only and writable", path)
			}
			return nil
		}
		seen[path] = writable
		target := path
		if path == m.toolchain {
			target = "/opt/lean"
		}
		binds = append(binds, sandboxBind{path: path, target: target, writable: writable})
		return nil
	}
	for _, path := range m.readOnly {
		if err := add(path, false); err != nil {
			return nil, err
		}
	}
	for _, path := range m.writable {
		if err := add(path, true); err != nil {
			return nil, err
		}
	}
	if !cleanAbsolute(m.store) {
		return nil, fmt.Errorf("Lake sandbox requires the store path")
	}
	for _, b := range binds {
		if within(m.store, b.path) || within(b.path, m.store) {
			return nil, fmt.Errorf("Lake sandbox cannot bind the shared store or a path in it: %s", b.path)
		}
	}
	// The view alone may lie in the store, in the project's index directory.
	if !cleanAbsolute(m.view) || within(m.view, m.store) || within(filepath.Join(m.store, UnpublishedDirectoryName), m.view) ||
		slices.ContainsFunc(m.lowers, func(lower string) bool { return within(lower, m.view) }) ||
		within(filepath.Join(m.store, BuildsDirectoryName), m.view) {
		return nil, fmt.Errorf("invalid Lake sandbox cache view: %q", m.view)
	}
	if err := add(m.view, true); err != nil {
		return nil, err
	}
	slices.SortStableFunc(binds, func(a, b sandboxBind) int {
		return strings.Count(a.target, "/") - strings.Count(b.target, "/")
	})
	return binds, nil
}

// check runs on the host before bwrap. Bubblewrap creates mount points only
// below its tmpfs mounts (/tmp and /state); every other bound path needs one
// in the read-only root. A source with a symbolic link is refused, so the
// sandbox sees each path exactly where the host has it.
func (m lakeMounts) check(rootfs string) error {
	binds, err := m.binds()
	if err != nil {
		return err
	}
	for _, path := range append([]string{m.upper, m.work}, m.lowers...) {
		if info, err := os.Lstat(path); err != nil || !info.IsDir() {
			return fmt.Errorf("Lake sandbox overlay directory is missing: %s", path)
		}
	}
	for _, b := range binds {
		if resolved, err := filepath.EvalSymlinks(b.path); err != nil || resolved != b.path {
			return fmt.Errorf("Lake sandbox path is missing or contains a symbolic link: %s", b.path)
		}
		if within("/tmp", b.path) || within("/state", b.path) {
			continue
		}
		info, err := os.Lstat(filepath.Join(rootfs, b.target))
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("Lake sandbox root filesystem lacks a mount point for %s", b.path)
		}
	}
	return nil
}

// The launcher's descriptors. Bubblewrap reads its options from the args
// pipe and closes it, closes the status descriptor before it executes Lake,
// and keeps the sync descriptor only in its own namespace init, which closes
// it before it executes Lake. So Lake inherits none of them.
const (
	sandboxStatusFD = 3
	sandboxArgsFD   = 4
	sandboxSyncFD   = 5
)

// sandboxCommandLine is the launcher's whole argument list. Every option,
// including the environment with the build capability LAKE_DIST_TOKEN,
// travels through the args pipe instead: /proc/<pid>/cmdline of the launcher
// is readable by every local user. Lake's own arguments are not secret.
func sandboxCommandLine(argv []string) []string {
	return append([]string{"--args", strconv.Itoa(sandboxArgsFD), "--"}, argv...)
}

// encodeOptions joins bwrap options for --args: each one ends with a NUL.
func encodeOptions(options []string) ([]byte, error) {
	var b bytes.Buffer
	for _, option := range options {
		if strings.IndexByte(option, 0) >= 0 {
			return nil, fmt.Errorf("Lake sandbox option contains a NUL byte")
		}
		b.WriteString(option)
		b.WriteByte(0)
	}
	return b.Bytes(), nil
}

// options returns bwrap's options that run a command in dir with env. They
// differ from the offline compiler profile (execution/offline.go) only where
// Lake needs it: the network stays shared, and the cache view and the overlay
// replace the build-directory binds. With sync, Bubblewrap's namespace init
// holds the sandboxSyncFD descriptor (the store lock) until that init exits.
func (s *LakeSandbox) options(m lakeMounts, env []string, dir string, sync bool) ([]string, error) {
	binds, err := m.binds()
	if err != nil {
		return nil, err
	}
	if len(m.lowers) == 0 {
		return nil, fmt.Errorf("Lake sandbox requires the shared artifacts")
	}
	for _, path := range append([]string{m.upper, m.work}, m.lowers...) {
		if !cleanAbsolute(path) {
			return nil, fmt.Errorf("Lake sandbox overlay paths must be absolute and clean")
		}
	}
	for _, lower := range m.lowers {
		if within(lower, m.upper) || within(m.upper, lower) || within(lower, m.work) || within(m.work, lower) {
			return nil, fmt.Errorf("Lake sandbox overlay upper or work overlaps the shared artifacts")
		}
	}
	args := []string{"--die-with-parent", "--unshare-user", "--unshare-pid", "--unshare-ipc", "--unshare-uts", "--disable-userns", "--assert-userns-disabled", "--cap-drop", "ALL",
		"--ro-bind", s.RootFS, "/", "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp", "--tmpfs", "/state"}
	// Name resolution uses the host's files where the root has a file to cover.
	for _, name := range []string{"/etc/resolv.conf", "/etc/hosts"} {
		if info, err := os.Lstat(filepath.Join(s.RootFS, name)); err == nil && info.Mode().IsRegular() {
			args = append(args, "--ro-bind-try", name, name)
		}
	}
	for _, b := range binds {
		option := "--ro-bind"
		if b.writable {
			option = "--bind"
		}
		args = append(args, option, b.path, b.target)
	}
	// A hard link between the workspace and the cache crosses mounts and
	// fails with EXDEV, so Lake copies (Lake/Build/Common.lean): a workspace
	// file never shares an inode with a shared artifact.
	for _, lower := range m.lowers {
		args = append(args, "--overlay-src", lower)
	}
	args = append(args, "--overlay", m.upper, m.work, filepath.Join(m.view, "artifacts"), "--clearenv")
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		args = append(args, "--setenv", key, value)
	}
	args = append(args, "--chdir", dir, "--json-status-fd", strconv.Itoa(sandboxStatusFD))
	if sync {
		args = append(args, "--sync-fd", strconv.Itoa(sandboxSyncFD))
	}
	return args, nil
}

// sandboxVariable reports whether Lake, its stubs, curl or the Mathlib
// helper may read the host variable. Other host variables stay outside.
func sandboxVariable(key string) bool {
	switch key {
	case "PATH", "HOME", "TMPDIR", "LANG", "LC_ALL", "LC_CTYPE", "TZ", "LD_LIBRARY_PATH",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "CURL_CA_BUNDLE", "RUST_MIN_STACK",
		"http_proxy", "https_proxy", "no_proxy", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY":
		return true
	}
	return strings.HasPrefix(key, "LAKE_") || strings.HasPrefix(key, "LEAN_") || strings.HasPrefix(key, "MATHLIB_CACHE_")
}

// sandboxEnvironment keeps the allowed variables and the workspace
// description's own variables (keep). Each keeps its last value, as in an
// ordinary process environment. The result is sorted.
func sandboxEnvironment(env []string, keep map[string]string, dir string) []string {
	values := map[string]string{}
	for _, entry := range env {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			continue
		}
		if _, declared := keep[key]; declared || sandboxVariable(key) {
			values[key] = value
		}
	}
	values["PWD"] = dir
	values["GIT_ALLOW_PROTOCOL"] = ""
	values["GIT_CONFIG_NOSYSTEM"] = "1"
	values["GIT_CONFIG_GLOBAL"] = "/dev/null"
	values["GIT_TERMINAL_PROMPT"] = "0"
	values["GIT_OPTIONAL_LOCKS"] = "0"
	out := make([]string, 0, len(values))
	for key, value := range values {
		out = append(out, key+"="+value)
	}
	sort.Strings(out)
	return out
}

type lakeSandboxStatus struct {
	ExitCode *int `json:"exit-code"`
}

// sandboxExit returns the exit code that bwrap reported for its child. Nil
// means that bwrap reported none: Lake did not run to completion, and the
// launcher's exit status is not Lake's.
func sandboxExit(data []byte) (*int, error) {
	if len(data) > 4096 {
		return nil, fmt.Errorf("sandbox status exceeds limit")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	var exit *int
	for {
		var status lakeSandboxStatus
		if err := decoder.Decode(&status); errors.Is(err, io.EOF) {
			return exit, nil
		} else if err != nil {
			return nil, fmt.Errorf("invalid sandbox status")
		}
		if status.ExitCode != nil {
			if exit != nil {
				return nil, fmt.Errorf("duplicate sandbox exit status")
			}
			exit = status.ExitCode
		}
	}
}

// headRunner starts the head's Lake commands for one phase.
//
// Without a sandbox Lake inherits the ownership and lock descriptors, so a surviving command still holds them.
//
// With a sandbox Lake inherits no descriptor. The store lock stays owned for
// the whole sandbox life by trusted processes only: the build holds it, and
// bwrap's --sync-fd keeps the same open lock in its namespace init. That init
// closes it when it exits: after Lake, or when it is killed (a cancellation
// kills the launcher's group; --die-with-parent follows a dead build), and the
// kernel then kills what remains of the namespace. A build that dies or cancels
// therefore leaves the store locked until bwrap's namespace init has exited. A
// member that the kernel has not yet killed cannot change stored bytes, because
// ingest hashes and stores only its own private copy (see reclaimBuilds). A
// normal exit of the launcher follows the reaping of the namespace init, which
// the kernel allows only after every process of the namespace has gone, so such
// a phase ingests at once. The launcher has a parent-death signal, and bwrap's
// --die-with-parent ends the namespace when the launcher dies.
type headRunner struct {
	// toolchain is the root visible to the command.
	toolchain, packages string
	// workspace is the head workspace and Lake's working directory.
	workspace string
	// inherit lists the descriptors that an unsandboxed Lake inherits.
	inherit []*os.File
	// sandbox is nil for an unsandboxed Lake.
	sandbox *LakeSandbox
	// mounts is the phase's mount set; a command can add writable paths.
	mounts lakeMounts
	// keep names the workspace description's variables.
	keep map[string]string
	// sync is the held store lock, passed to bwrap as --sync-fd.
	sync *os.File
	// unsettled records a sandbox launcher that ended by a signal or by a
	// cancellation. Members of its namespace may outlive it, so the phase
	// leaves its upper directory to a later lock holder.
	unsettled bool
}

// newHeadRunner starts the sandbox mounts with the toolchain, the packages
// file, the workspace and Lake's directory. The caller adds the cache view,
// its frozen inputs and its output files.
func newHeadRunner(c Description, sandbox *LakeSandbox, inherit []*os.File) *headRunner {
	r := &headRunner{toolchain: c.ToolchainRoot, packages: c.PackagesFile, workspace: c.PackageRoot(), inherit: inherit, sandbox: sandbox, keep: c.EnvironmentVars}
	r.mounts.readOnly = []string{c.ToolchainRoot}
	if c.PackagesFile != "" {
		r.mounts.readOnly = append(r.mounts.readOnly, c.PackagesFile)
	}
	if sandbox != nil {
		r.mounts.toolchain = c.ToolchainRoot
		r.toolchain = execution.SandboxToolchainRoot
	}
	// Lake writes .hash files beside custom targets in package sources.
	// The workspace is private to this attempt. The compiler sandbox still
	// restricts worker writes to the declared build directories.
	r.mounts.writable = []string{c.Workspace}
	if !within(c.Workspace, c.LakeDir) {
		r.mounts.writable = append(r.mounts.writable, c.LakeDir)
	}
	return r
}

// run runs Lake with arguments. writable adds paths that only this command
// may write, such as the Mathlib archive directory of the dependency phase.
func (r *headRunner) run(ctx context.Context, env, arguments []string, stdout, stderr io.Writer, writable ...string) error {
	return r.execute(ctx, env, frontend.Lake(r.packages, arguments), stdout, stderr, writable...)
}

func (r *headRunner) execute(ctx context.Context, env []string, command frontend.Command, stdout, stderr io.Writer, writable ...string) error {
	executable, argv := command.Path(r.toolchain), command.Args
	if r.sandbox == nil {
		cmd := exec.CommandContext(ctx, executable, argv...)
		cmd.Dir, cmd.Env = r.workspace, env
		cmd.ExtraFiles = r.inherit
		cmd.Stdout, cmd.Stderr = stdout, stderr
		return runGroup(ctx, cmd, (*exec.Cmd).Run)
	}
	env = envutil.Overlay(env, map[string]string{
		"LEAN_SYSROOT": execution.SandboxToolchainRoot,
		"PATH":         filepath.Join(execution.SandboxToolchainRoot, "bin") + ":" + strings.TrimPrefix(envutil.Value(env, "PATH"), filepath.Join(r.mounts.toolchain, "bin")+":"),
	})
	mounts := r.mounts
	mounts.writable = append(slices.Clone(r.mounts.writable), writable...)
	if stub := envutil.Value(env, "LAKE_WRAPPED_EXEC"); stub != "" {
		if rel, err := filepath.Rel(r.sandbox.RootFS, stub); err == nil && within(r.sandbox.RootFS, stub) {
			// The stub of the runtime is in the sandbox root, at its path below the runtime.
			env = envutil.Overlay(env, map[string]string{"LAKE_WRAPPED_EXEC": "/" + rel})
		} else {
			mounts.readOnly = append(slices.Clone(r.mounts.readOnly), stub)
		}
	}
	if err := mounts.check(r.sandbox.RootFS); err != nil {
		return err
	}
	options, err := r.sandbox.options(mounts, sandboxEnvironment(env, r.keep, r.workspace), r.workspace, r.sync != nil)
	if err != nil {
		return err
	}
	encoded, err := encodeOptions(options)
	if err != nil {
		return err
	}
	read, write, err := os.Pipe()
	if err != nil {
		return err
	}
	defer read.Close()
	argsRead, argsWrite, err := os.Pipe()
	if err != nil {
		write.Close()
		return err
	}
	// A pipe, not a file: once bwrap has read the options, no descriptor
	// holds them. The writer ends with EPIPE if bwrap never reads.
	go func() {
		_, _ = argsWrite.Write(encoded)
		argsWrite.Close()
	}()
	status := make(chan []byte, 1)
	go func() {
		data, _ := io.ReadAll(io.LimitReader(read, 4097))
		status <- data
	}()
	cmd := exec.CommandContext(ctx, r.sandbox.Bubblewrap, sandboxCommandLine(append([]string{executable}, argv...))...)
	cmd.Dir = "/"
	// The trusted launcher's loader never sees Lake's variables; bwrap sets
	// them for the child from the args pipe.
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C.UTF-8"}
	cmd.ExtraFiles = []*os.File{write, argsRead}
	if r.sync != nil {
		cmd.ExtraFiles = append(cmd.ExtraFiles, r.sync)
	}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err = runGroup(ctx, cmd, runSandboxed)
	write.Close()
	argsRead.Close()
	if ctx.Err() != nil || (cmd.ProcessState != nil && !cmd.ProcessState.Exited()) {
		r.unsettled = true
	}
	if ctx.Err() != nil {
		return err
	}
	_ = read.SetReadDeadline(time.Now().Add(outputDrain))
	exit, statusErr := sandboxExit(<-status)
	switch {
	case statusErr != nil:
		return fmt.Errorf("Lake sandbox: %v (launcher: %v)", statusErr, err)
	case exit == nil:
		// Not wrapped: bwrap's own failure must not read as a Lake exit code.
		return fmt.Errorf("Lake sandbox did not run Lake to completion: %v", err)
	case cmd.ProcessState == nil || *exit != cmd.ProcessState.ExitCode():
		return fmt.Errorf("Lake sandbox reported exit code %d, but the launcher ended with %v", *exit, err)
	}
	return err
}

// outputDrain bounds how long Lake's output can still flow after Lake exits.
// The copy can lag behind a slow log sink, for example journald under load.
const outputDrain = 30 * time.Second

// runGroup runs cmd in its own process group. A cancellation kills the
// group and waits briefly until the group is empty. The exit status of the
// command decides its result: output that is still in flight outputDrain
// after a successful exit is cut, with a note, and the run still succeeds.
func runGroup(ctx context.Context, cmd *exec.Cmd, start func(*exec.Cmd) error) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		if err == nil {
			// A child forking during the first signal can inherit an
			// output pipe. Signal the group again before Wait drains those pipes,
			// or cancellation can stall until outputDrain expires.
			emptyGroup(cmd.Process.Pid)
		}
		return err
	}
	cmd.WaitDelay = outputDrain
	err := start(cmd)
	if ctx.Err() != nil {
		if cmd.Process != nil {
			emptyGroup(cmd.Process.Pid)
		}
		return ctx.Err()
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		// Wait reports ErrWaitDelay only after a successful exit.
		if cmd.Stderr != nil {
			fmt.Fprintf(cmd.Stderr, "cuenca: Lake exited, but its output did not end within %s; the end of this log can be missing\n", outputDrain)
		}
		return nil
	}
	return err
}
