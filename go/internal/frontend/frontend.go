// Package frontend selects the command that evaluates a prepared build.
// Only the operator's project policy can select a frontend. The selection
// never supplies an executable path.
package frontend

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
)

// Name identifies a build frontend across the controller and the attempt.
type Name string

// Default is the required installation in every toolchain bundle.
const Default Name = "default"

var validName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

func (n Name) Effective() Name {
	if n == "" {
		return Default
	}
	return n
}

func (n Name) Validate() error {
	if !validName.MatchString(string(n.Effective())) {
		return fmt.Errorf("invalid build frontend %q", n)
	}
	return nil
}

// UnmarshalJSON distinguishes an omitted field from an explicit empty or
// null value. A typo in a policy must never silently select a frontend.
func (n *Name) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil || value == "" {
		return fmt.Errorf("frontend must be a nonempty name")
	}
	if err := Name(value).Validate(); err != nil {
		return err
	}
	*n = Name(value)
	return nil
}

// Command runs under the toolchain's bin directory. The head runner owns
// the workspace, process lifetime, environment and sandbox.
type Command struct {
	tool string
	Args []string
}

// Path locates the executable inside the host or sandbox toolchain.
func (c Command) Path(root string) string { return filepath.Join(root, "bin", c.tool) }

// Lake constructs a Lake command with the workspace's package overrides.
func Lake(packages string, args []string) Command {
	if packages != "" {
		args = append([]string{"--packages=" + packages}, args...)
	}
	return Command{tool: "lake", Args: args}
}

// Build invokes protocol v1. Keep both positional arguments even when
// empty. The remaining arguments are the original target list and flags.
func Build(packages string, args []string, outputMap string) Command {
	return Command{tool: "cuenca-build-driver", Args: append([]string{packages, outputMap, "--"}, args...)}
}

// Root selects one sysroot in the digest-verified bundle. Invalid names
// cannot become paths, even before the caller validates the request.
func (n Name) Root(bundle string) (string, error) {
	if err := n.Validate(); err != nil {
		return "", err
	}
	if !filepath.IsAbs(bundle) {
		return "", fmt.Errorf("driver bundle must be an absolute path")
	}
	return filepath.Join(bundle, string(n.Effective())), nil
}

// CheckInstallation rejects missing drivers before preparing a workspace.
// The installer also checks the compiler and all common tools.
func CheckInstallation(root string) error {
	if !filepath.IsAbs(root) {
		return fmt.Errorf("invalid frontend root")
	}
	for _, dir := range []string{root, filepath.Join(root, "bin"), filepath.Join(root, "share"), filepath.Join(root, "share/cuenca")} {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() {
			return fmt.Errorf("invalid driver installation directory %s", dir)
		}
	}
	marker := filepath.Join(root, "share/cuenca/driver-v1")
	if st, err := os.Lstat(marker); err != nil || !st.Mode().IsRegular() || st.Size() != 2 {
		return fmt.Errorf("toolchain lacks driver-v1")
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "1\n" {
		return fmt.Errorf("invalid driver-v1 marker")
	}
	exe := filepath.Join(root, "bin/cuenca-build-driver")
	if st, err := os.Lstat(exe); err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0111 == 0 {
		return fmt.Errorf("toolchain lacks executable %s", exe)
	}
	return nil
}
