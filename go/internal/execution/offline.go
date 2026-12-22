package execution

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/envutil"
)

// A declared output is accessed through its pinned build root on the host.
// The compiler may create symlinks, so lexical checks alone are insufficient.
type rootedOutput struct {
	root     *os.Root
	relative string
}

func (c *Context) openOutputs(paths []string) ([]rootedOutput, error) {
	if c.offline == nil {
		return nil, nil
	}
	result := make([]rootedOutput, 0, len(paths))
	for _, path := range paths {
		var found string
		for _, root := range c.offline.builds {
			if path != root && within(root, path) {
				found = root
				break
			}
		}
		if found == "" {
			closeOutputs(result)
			return nil, fmt.Errorf("output lies outside the declared build roots: %s", path)
		}
		r, err := os.OpenRoot(found)
		if err != nil {
			closeOutputs(result)
			return nil, err
		}
		rel, _ := filepath.Rel(found, path)
		result = append(result, rootedOutput{r, rel})
	}
	return result, nil
}

func closeOutputs(outputs []rootedOutput) {
	for _, output := range outputs {
		output.root.Close()
	}
}

func removeOutput(path string, rooted []rootedOutput, i int) error {
	if rooted != nil {
		return rooted[i].root.Remove(rooted[i].relative)
	}
	return os.Remove(path)
}

func prepareOutput(path string, rooted []rootedOutput, i int) error {
	if rooted != nil {
		return rooted[i].root.MkdirAll(filepath.Dir(rooted[i].relative), 0755)
	}
	return os.MkdirAll(filepath.Dir(path), 0755)
}

func outputInfo(path string, rooted []rootedOutput, i int) (os.FileInfo, error) {
	if rooted == nil {
		return os.Stat(path)
	}
	// Opening a FIFO must not block before the regular-file check.
	f, err := rooted[i].root.OpenFile(rooted[i].relative, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Stat()
}

type sandboxStatus struct {
	ExitCode *int `json:"exit-code"`
}

// offlineCommand does not forward workspace ownership descriptors. Bubblewrap
// closes its status descriptor before exec; only its outside monitor writes it.
// The worker retains its locks and waits for the complete bwrap process group.
func (c *Context) offlineCommand(cmd *exec.Cmd, command Command, directory string) (func() error, error) {
	if c.offline == nil {
		return func() error { return nil }, nil
	}
	if !within(c.directory, directory) {
		return nil, fmt.Errorf("offline working directory lies outside the workspace")
	}
	p := c.offline.profile
	childEnv, err := offlineEnvironment(c.environment, command.Env, directory)
	if err != nil {
		return nil, err
	}
	args := []string{"--die-with-parent", "--unshare-user", "--unshare-pid", "--unshare-net", "--unshare-ipc", "--unshare-uts", "--disable-userns", "--assert-userns-disabled", "--cap-drop", "ALL", "--ro-bind", p.RootFS, "/", "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp", "--tmpfs", "/state", "--ro-bind", c.directory, c.directory, "--ro-bind", c.offline.toolchain, SandboxToolchainRoot}
	for _, root := range c.offline.builds {
		args = append(args, "--bind", root, root)
	}
	args = append(args, "--clearenv")
	for _, entry := range childEnv {
		key, value, _ := strings.Cut(entry, "=")
		args = append(args, "--setenv", key, value)
	}
	args = append(args, "--chdir", directory, "--json-status-fd", "3", "--", command.Path)
	args = append(args, command.Args...)
	cmd.Path, cmd.Args = p.Bubblewrap, append([]string{p.Bubblewrap}, args...)
	// Never expose candidate LD_* variables to the trusted launcher's dynamic
	// loader. Child variables are supplied through bwrap's environment options.
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C.UTF-8"}
	return TrackSandbox(cmd)
}

// TrackSandbox connects Bubblewrap's --json-status-fd 3 to a private pipe.
// Call the returned function once after Run, even on launch failure. Only a
// matching child status lets the caller attribute an exit to the project.
func TrackSandbox(cmd *exec.Cmd) (func() error, error) {
	read, write, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.ExtraFiles = []*os.File{write}
	type statusResult struct {
		data []byte
		err  error
	}
	done := make(chan statusResult, 1)
	go func() {
		defer read.Close()
		b, err := io.ReadAll(io.LimitReader(read, 4097))
		done <- statusResult{b, err}
	}()
	return func() error {
		write.Close()
		_ = read.SetReadDeadline(time.Now().Add(30 * time.Second))
		status := <-done
		if status.err != nil {
			return status.err
		}
		if len(status.data) > 4096 {
			return fmt.Errorf("sandbox status exceeds limit")
		}
		decoder := json.NewDecoder(bytes.NewReader(status.data))
		var exit *int
		for {
			var status sandboxStatus
			if err := decoder.Decode(&status); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				return fmt.Errorf("invalid sandbox status")
			}
			if status.ExitCode != nil {
				if exit != nil {
					return fmt.Errorf("duplicate sandbox exit status")
				}
				exit = status.ExitCode
			}
		}
		if exit == nil || cmd.ProcessState == nil || *exit != cmd.ProcessState.ExitCode() {
			return fmt.Errorf("sandbox did not report a completed child process")
		}
		return nil
	}, nil
}

func offlineEnvironment(env []string, overrides map[string]string, directory string) ([]string, error) {
	allowed := map[string]bool{"PATH": true, "LANG": true, "LC_ALL": true, "LEAN_PATH": true, "LEAN_SRC_PATH": true, "LEAN_SYSROOT": true, "LEAN_ABORT_ON_PANIC": true, "LEAN_NUM_THREADS": true, "LD_LIBRARY_PATH": true}
	result := []string{}
	for _, entry := range env {
		key, _, ok := strings.Cut(entry, "=")
		if ok && allowed[key] {
			result = append(result, entry)
		}
	}
	// Lake's manifest contains explicit SpawnArgs.env overrides, not a copy
	// of the head's environment (toolchains/*/lake.patch). Preserve them in
	// the child, including custom build variables, but not host scratch paths.
	for key, value := range overrides {
		if key == "" || strings.ContainsAny(key, "=\x00") || strings.ContainsRune(value, '\x00') {
			return nil, fmt.Errorf("invalid compiler environment override")
		}
	}
	result = envutil.Overlay(result, withoutSecretOverrides(overrides))
	result = envutil.Overlay(result, map[string]string{"HOME": "/tmp", "TMPDIR": "/tmp", "PWD": directory})
	sort.Strings(result)
	return result, nil
}
