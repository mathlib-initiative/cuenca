// Package buildcontext defines the handoff from a build preparer to execution.
// Workspace managers write the workspace description (workspace.json) only
// after all sources are ready. Execution trusts that description; it never
// downloads sources or evaluates package configs.
package buildcontext

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attemptid"
	"github.com/mathlib-initiative/cuenca/go/internal/envutil"
)

// FlexibleVersion is the format version of the workspace description.
const FlexibleVersion = 4
const Filename = "workspace.json"

// Toolchain identifies a compatible runtime. The manager must use the same
// immutable distribution on all participants; version strings are not hashes
// of the compiler installation or its external C toolchain.
type Toolchain struct {
	Platform string `json:"platform"`
	Lean     string `json:"lean"`
	Lake     string `json:"lake"`
}

type Description struct {
	Version         int               `json:"version"`
	AttemptID       string            `json:"attempt_id"`
	SourceSHA256    string            `json:"source_sha256"`
	Workspace       string            `json:"workspace"`
	LakeDir         string            `json:"lake_dir"`
	PackagesFile    string            `json:"packages_file"`
	ToolchainRoot   string            `json:"toolchain_root"`
	Toolchain       Toolchain         `json:"toolchain"`
	ParticipantID   string            `json:"participant_id,omitempty"`
	ToolchainSHA256 string            `json:"toolchain_sha256"`
	CacheKey        string            `json:"cache_key,omitempty"`
	EnvironmentVars map[string]string `json:"environment,omitempty"`
	UseLock         string            `json:"use_lock,omitempty"`
	// BuildDirectories lists the Lake build directory of every package that
	// the preparation declared (see BuildDirectory). A directory exists only
	// once a build has written to it.
	BuildDirectories []string `json:"build_directories,omitempty"`
	// DependencySourcesSHA256 identifies the verified sources and layout of
	// every dependency package, without the root package. It is a part of
	// the key of a workspace template; Lake still checks every trace. Empty
	// means that the materializer gives no identity, and no template is used.
	DependencySourcesSHA256 string `json:"dependency_sources_sha256,omitempty"`
	// RootConfigSHA256 identifies the inputs of the root package configuration for template reuse.
	RootConfigSHA256 string `json:"root_config_sha256,omitempty"`
}

// BuildDirectory is where Lake writes the outputs of the package at dir. A
// package configuration can name another directory; the prepared-workspace
// contract supports only this default.
func BuildDirectory(dir string) string { return filepath.Join(dir, ".lake", "build") }

// ValidateBuildDirectories checks relative build directories: each is a
// clean local path of the form <package>/.lake/build, none repeats, and none
// lies inside another.
func ValidateBuildDirectories(builds []string) error {
	for i, b := range builds {
		if !filepath.IsLocal(b) || filepath.Clean(b) != b || BuildDirectory(filepath.Dir(filepath.Dir(b))) != b {
			return fmt.Errorf("invalid build directory %q", b)
		}
		for j, other := range builds {
			if i != j && (b == other || strings.HasPrefix(b, other+string(filepath.Separator))) {
				return fmt.Errorf("build directory %q repeats or lies inside %q", b, other)
			}
		}
	}
	return nil
}

func DigestValid(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == 32 && strings.ToLower(s) == s
}

// Decode rejects fields from unknown contract versions and trailing JSON.
func Decode(r io.Reader, v any) error {
	d := json.NewDecoder(r)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return fmt.Errorf("expected one JSON value")
	}
	return nil
}

// DecodeVersion is Decode for a file of the format version want. It reads the
// version first and refuses another one with a message that names the file
// (name), its version and want, because the other fields of another version
// can differ. A file without a version field has version 0.
func DecodeVersion(r io.Reader, name string, want int, v any) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	var head struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(b, &head); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if head.Version != want {
		return fmt.Errorf("%s has format version %d; this program reads version %d", name, head.Version, want)
	}
	return Decode(bytes.NewReader(b), v)
}

func InspectToolchain(root string) (Toolchain, error) {
	var t Toolchain
	if !filepath.IsAbs(root) {
		return t, fmt.Errorf("toolchain root must be absolute")
	}
	t.Platform = runtime.GOOS + "/" + runtime.GOARCH
	for name, dest := range map[string]*string{"lean": &t.Lean, "lake": &t.Lake} {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		cmd := exec.CommandContext(ctx, filepath.Join(root, "bin", name), "--version")
		// Do not let the invoking shell redirect an otherwise explicit toolchain.
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "LEAN_") && !strings.HasPrefix(kv, "LAKE_") && !strings.HasPrefix(kv, "ELAN_") {
				cmd.Env = append(cmd.Env, kv)
			}
		}
		b, err := cmd.Output()
		cancel()
		if err != nil {
			return t, fmt.Errorf("check %s: %w", name, err)
		}
		*dest = strings.TrimSpace(string(b))
		if *dest == "" {
			return t, fmt.Errorf("empty %s version", name)
		}
	}
	return t, nil
}

// Load returns absolute canonical paths. Paths in the description are relative to
// its directory, except for the externally provisioned immutable toolchain.
func Load(filename string) (Description, error) {
	var c Description
	f, err := os.Open(filename)
	if err != nil {
		return c, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > 64<<10 {
		return c, fmt.Errorf("invalid or oversized workspace description")
	}
	if err := DecodeVersion(io.LimitReader(f, 64<<10), "workspace description "+filename, FlexibleVersion, &c); err != nil {
		return c, err
	}
	if c.Version != FlexibleVersion || c.AttemptID == "" || !DigestValid(c.SourceSHA256) {
		return c, fmt.Errorf("invalid workspace description identity/version")
	}
	if err := attemptid.Validate(c.AttemptID); err != nil {
		return c, err
	}
	if c.ParticipantID == "" || attemptid.Validate(c.ParticipantID) != nil || !CacheKeyValid(c.CacheKey) || !DigestValid(c.ToolchainSHA256) || !filepath.IsAbs(c.UseLock) {
		return c, fmt.Errorf("invalid participant, cache key, toolchain archive or use lock identity")
	}
	if err := ValidateEnvironment(c.EnvironmentVars); err != nil {
		return c, err
	}
	if c.DependencySourcesSHA256 != "" && !DigestValid(c.DependencySourcesSHA256) {
		return c, fmt.Errorf("invalid dependency source identity")
	}
	if c.RootConfigSHA256 != "" && !DigestValid(c.RootConfigSHA256) {
		return c, fmt.Errorf("invalid root configuration identity")
	}
	if len(c.BuildDirectories) == 0 {
		return c, fmt.Errorf("workspace description declares no build directories")
	}
	if err := ValidateBuildDirectories(c.BuildDirectories); err != nil {
		return c, err
	}
	base, err := filepath.Abs(filepath.Dir(filename))
	if err != nil {
		return c, err
	}
	base, err = filepath.EvalSymlinks(base)
	if err != nil {
		return c, err
	}
	for _, field := range []*string{&c.Workspace, &c.LakeDir, &c.PackagesFile} {
		if field == &c.PackagesFile && *field == "" {
			continue
		}
		if *field == "" || !filepath.IsLocal(*field) || filepath.Clean(*field) != *field {
			return c, fmt.Errorf("workspace description paths must be clean relative paths")
		}
		full := filepath.Join(base, *field)
		actual, err := filepath.EvalSymlinks(full)
		if err != nil || actual != full {
			return c, fmt.Errorf("missing or redirected workspace description path: %s", full)
		}
		*field = full
	}
	// A build directory need not exist yet, so it is not resolved here. Code
	// that writes into one checks the path for symbolic links itself.
	for i, b := range c.BuildDirectories {
		c.BuildDirectories[i] = filepath.Join(base, b)
	}
	if c.PackagesFile != "" {
		st, err = os.Stat(c.PackagesFile)
		if err != nil || !st.Mode().IsRegular() {
			return c, fmt.Errorf("package overrides must be a regular file")
		}
	} else if err := c.validateNativeLayout(); err != nil {
		return c, err
	}
	for _, dir := range []string{c.Workspace, c.LakeDir} {
		st, err := os.Stat(dir)
		if err != nil || !st.IsDir() {
			return c, fmt.Errorf("workspace description root is not a directory: %s", dir)
		}
		b, err := os.ReadFile(filepath.Join(dir, ".lake-cuenca-attempt"))
		if err != nil || string(b) != c.AttemptID+"\n" {
			return c, fmt.Errorf("workspace description ownership marker mismatch: %s", dir)
		}
	}
	actual, err := InspectToolchain(c.ToolchainRoot)
	if err != nil {
		return c, err
	}
	if actual != c.Toolchain {
		return c, fmt.Errorf("prepared toolchain changed")
	}
	return c, nil
}

// Environment applies the prepared toolchain policy to a host-local environment.
// Workspace managers supply compatible external tools and variables on each host.
func (c Description) Environment(base []string) []string {
	base = envutil.Overlay(base, c.EnvironmentVars)
	return envutil.Overlay(base, map[string]string{
		"LEAN_SYSROOT": c.ToolchainRoot,
		"PATH":         filepath.Join(c.ToolchainRoot, "bin") + string(os.PathListSeparator) + envutil.Value(base, "PATH"),
		"LEAN_PATH":    "", "LEAN_SRC_PATH": "", "LAKE_ARTIFACT_CACHE": "false",
		"LAKE_CACHE_DIR": "", "LAKE_RESTORE_ARTIFACTS": "true",
	})
}

// ValidateEnvironment keeps execution routing and the toolchain policy outside
// manager-supplied variables. Overrides do not change the cache key or the
// archive digest selected by the request.
func ValidateEnvironment(env map[string]string) error {
	for k, v := range env {
		if k == "" || strings.ContainsAny(k, "=\x00") || strings.ContainsRune(v, '\x00') || strings.HasPrefix(k, "LAKE_") || strings.HasPrefix(k, "LEAN_") || strings.HasPrefix(k, "ELAN_") || k == "PWD" {
			return fmt.Errorf("unsupported prepared environment variable %q", k)
		}
	}
	return nil
}

func (c Description) PackageRoot() string {
	if c.PackagesFile == "" && filepath.Base(c.LakeDir) == ".lake" {
		return filepath.Dir(c.LakeDir)
	}
	return c.Workspace
}

// Worker compilers see writable build directories in a read-only checkout.
// Restrict them to the selected package and one root per dependency.
func (c Description) validateNativeLayout() error {
	inside := func(base, dir string) (string, bool) {
		rel, err := filepath.Rel(base, dir)
		if err != nil || !filepath.IsLocal(rel) {
			return "", false
		}
		for part := range strings.SplitSeq(rel, string(filepath.Separator)) {
			if part == ".git" || part == ".lake" || part == ".lake-cuenca-attempt" {
				return "", false
			}
		}
		return rel, true
	}
	if _, ok := inside(c.Workspace, filepath.Dir(c.LakeDir)); !ok || filepath.Base(c.LakeDir) != ".lake" {
		return fmt.Errorf("invalid native Lake directory")
	}
	packages := filepath.Join(c.LakeDir, "packages")
	seen := make(map[string]bool)
	root := false
	for _, build := range c.BuildDirectories {
		if build == filepath.Join(c.LakeDir, "build") {
			root = true
			continue
		}
		rel, ok := inside(packages, filepath.Dir(filepath.Dir(build)))
		name, _, _ := strings.Cut(rel, string(filepath.Separator))
		if !ok || rel == "." || seen[name] {
			return fmt.Errorf("invalid native dependency build directory %q", build)
		}
		seen[name] = true
	}
	if !root {
		return fmt.Errorf("missing native root build directory")
	}
	return nil
}
