// Package execution runs commands in a fixed, host-local execution context.
// It has no dependency on Lake, the preparation format, or network protocols.
package execution

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mathlib-initiative/cuenca/go/internal/envutil"
)

// Context fixes the default directory and base environment for a process.
// Its fields stay private so callers cannot mutate a running build.
type Context struct {
	directory   string
	environment []string
	files       []*os.File
	offline     *offlineContext
	// jobCgroups is the delegated parent of each try's cgroup (SetJobCgroups).
	jobCgroups string
}

// NewContext captures the current environment only when environment is nil.
// An empty, non-nil slice requests an empty base environment.
func NewContext(directory string, environment []string, inheritedFiles ...*os.File) (*Context, error) {
	if directory == "" {
		return nil, fmt.Errorf("execution workspace is required")
	}
	directory, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	if resolved, err := filepath.EvalSymlinks(directory); err == nil {
		directory = resolved
	}
	if environment == nil {
		environment = os.Environ()
	}
	return &Context{directory: directory, environment: WithoutSecrets(environment), files: append([]*os.File{}, inheritedFiles...)}, nil
}

// The environment variables that carry a build's runtime capability: the
// worker process's own, and the one that the build's Lake passes to its
// stubs.
const (
	WorkerTokenVariable = "CUENCA_BUILD_TOKEN"
	StubTokenVariable   = "LAKE_DIST_TOKEN"
)

// SecretVariables are the variables of the capability. No command that a
// Context runs receives them, from the base environment or from a job's
// overrides.
var SecretVariables = []string{WorkerTokenVariable, StubTokenVariable}

func secretVariable(key string) bool {
	return slices.Contains(SecretVariables, key)
}

// WithoutSecrets returns a copy of env without SecretVariables. The result is
// never nil.
func WithoutSecrets(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if key, _, _ := strings.Cut(kv, "="); !secretVariable(key) {
			out = append(out, kv)
		}
	}
	return out
}

// withoutSecretOverrides returns overrides without SecretVariables. Lake's
// manifest carries explicit per-job variables, and a build must not pass its
// capability to the compiler through them.
func withoutSecretOverrides(overrides map[string]string) map[string]string {
	out := make(map[string]string, len(overrides))
	for key, value := range overrides {
		if !secretVariable(key) {
			out[key] = value
		}
	}
	return out
}

func (c *Context) Directory() string { return c.directory }

// ResolveDirectory treats omitted, empty and relative job directories as
// relative to the build workspace, never the service's launch directory.
func (c *Context) ResolveDirectory(directory string) string {
	if !filepath.IsAbs(directory) {
		directory = filepath.Join(c.directory, directory)
	}
	return filepath.Clean(directory)
}

func (c *Context) commandEnvironment(directory string, overrides map[string]string) []string {
	env := envutil.Overlay(c.environment, withoutSecretOverrides(overrides))
	return envutil.Overlay(env, map[string]string{"PWD": directory})
}
