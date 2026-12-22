package execution

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// SandboxToolchainRoot is the compiler path in every head and worker sandbox.
const SandboxToolchainRoot = "/opt/lean"

// Profile is operator configuration, never a property of a submitted command.
// Offline isolates compiler and pack children. Lake configuration and cache
// preparation remain trusted operations outside this boundary.
type Profile struct {
	Mode       string
	RootFS     string
	Bubblewrap string
}

func (p *Profile) Flags(f *flag.FlagSet) {
	f.StringVar(&p.Mode, "executor-mode", "trusted", "trusted execution or offline compiler/pack isolation (Linux native supervisors only)")
	f.StringVar(&p.RootFS, "executor-rootfs", "", "immutable root filesystem of the pinned runtime for offline execution")
	f.StringVar(&p.Bubblewrap, "executor-bubblewrap", "", "operator-installed non-setuid bubblewrap for offline execution")
}

func (p Profile) Arguments() []string {
	if p.Mode == "" || p.Mode == "trusted" {
		return nil
	}
	return []string{"--executor-mode", p.Mode, "--executor-rootfs", p.RootFS, "--executor-bubblewrap", p.Bubblewrap}
}

func (p Profile) Validate() error {
	if p.Mode == "" || p.Mode == "trusted" {
		if p.RootFS != "" || p.Bubblewrap != "" {
			return fmt.Errorf("offline executor paths require offline mode")
		}
		return nil
	}
	if p.Mode != "offline" || runtime.GOOS != "linux" {
		return fmt.Errorf("offline execution requires Linux and an explicit offline profile")
	}
	for _, path := range []string{p.RootFS, p.Bubblewrap} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
			return fmt.Errorf("offline executor paths must be absolute clean non-root paths")
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil || resolved != path {
			return fmt.Errorf("offline executor path is missing or contains a symlink: %s", path)
		}
		st, err := os.Stat(path)
		if err != nil {
			return err
		}
		if st.Mode()&(os.ModeSetuid|os.ModeSetgid|0022) != 0 {
			return fmt.Errorf("offline executor path has unsafe permissions: %s", path)
		}
		if path == p.RootFS && !st.IsDir() || path == p.Bubblewrap && (!st.Mode().IsRegular() || st.Mode()&0111 == 0) {
			return fmt.Errorf("invalid offline executor path type: %s", path)
		}
	}
	return nil
}

func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// SetOffline fixes mounts from the trusted workspace description. The caller
// holds the workspace use lock throughout the context's lifetime. No command
// can extend the writable roots or change the execution profile.
func (c *Context) SetOffline(p Profile, toolchain string, builds []string) error {
	if err := p.Validate(); err != nil {
		return err
	}
	if p.Mode != "offline" {
		return nil
	}
	if len(builds) == 0 || !filepath.IsAbs(toolchain) {
		return fmt.Errorf("offline execution requires a described toolchain and build directories")
	}
	if toolchain == "/" || within(toolchain, c.directory) || within(c.directory, toolchain) {
		return fmt.Errorf("offline toolchain must be separate from the source workspace and host root")
	}
	if !(c.directory != "/state" && within("/state", c.directory) || c.directory != "/tmp" && within("/tmp", c.directory)) {
		return fmt.Errorf("offline workspaces must be below /state (or /tmp for isolated fixtures)")
	}
	for _, path := range []string{"proc", "dev", "tmp", "state", "opt/lean"} {
		info, err := os.Stat(filepath.Join(p.RootFS, path))
		if err != nil || !info.IsDir() {
			return fmt.Errorf("offline root filesystem lacks mount point %s", path)
		}
	}
	if within(c.directory, p.RootFS) || within(p.RootFS, c.directory) {
		return fmt.Errorf("offline root filesystem overlaps the workspace")
	}
	for _, path := range append([]string{c.directory, toolchain}, builds...) {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return fmt.Errorf("offline mount path must be absolute and clean")
		}
		if path != toolchain && !within(c.directory, path) {
			return fmt.Errorf("offline build directory is outside the source workspace")
		}
		if path != c.directory && path != toolchain {
			if path == c.directory || within(path, toolchain) || within(toolchain, path) {
				return fmt.Errorf("offline build directory overlaps the source or toolchain")
			}
			// Build roots can be absent in a fresh source checkout. Resolve the
			// creation beneath the source root, without following escaping links.
			r, err := os.OpenRoot(c.directory)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(c.directory, path)
			err = r.MkdirAll(rel, 0755)
			r.Close()
			if err != nil {
				return err
			}
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil || resolved != path {
			return fmt.Errorf("offline mount path contains a symlink: %s", path)
		}
	}
	for i, path := range builds {
		if path == c.directory {
			return fmt.Errorf("the source workspace cannot be a writable build root")
		}
		for j, other := range builds {
			if i != j && within(path, other) {
				return fmt.Errorf("offline build roots overlap")
			}
		}
	}
	c.offline = &offlineContext{profile: p, toolchain: toolchain, builds: append([]string(nil), builds...)}
	return nil
}

type offlineContext struct {
	profile   Profile
	toolchain string
	builds    []string
}
