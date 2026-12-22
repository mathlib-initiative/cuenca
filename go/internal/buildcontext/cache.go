package buildcontext

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/sys/unix"
)

// CacheProfile is operator configuration, never part of a captured source.
// The scope is a service-owned trust domain. It must not name an upstream
// project's writable cache. Upload credentials belong to a separate publisher.
type CacheProfile struct {
	// IsolateMappings shares persistent artifacts while importing mappings into a
	// private view for this build. Without it, the build imports mappings into
	// the shared store directly.
	IsolateMappings bool           `json:"isolate_mappings,omitempty"`
	CacheKey        string         `json:"cache_key"`
	Directory       string         `json:"directory"`
	Config          string         `json:"config"`
	ConfigSHA256    string         `json:"config_sha256"`
	Service         string         `json:"service"`
	Scope           string         `json:"scope"`
	Mappings        []CacheMapping `json:"mappings"`
	// MathlibCacheDirectory enables the pinned Mathlib cache executable before
	// native restoration. Only its downloaded archives persist between builds.
	MathlibCacheDirectory string `json:"mathlib_cache_directory,omitempty"`
	// CatalogGeneration identifies the project's catalog: 32 lowercase hex
	// digits that the control node gives a project when its catalog starts
	// (native_cache_config.py). A build uses only workspace templates of its
	// generation, and the cache service publishes only builds of the current
	// generation. Empty is the generation of a catalog that names none.
	CatalogGeneration string `json:"catalog_generation,omitempty"`

	// The fields below are build context from trusted configuration. They
	// are never serialized, so the recorded profile and its identity do not
	// depend on them.

	// Project is the controller project name. It selects
	// <Directory>/projects/<Project> for the warm mapping indices; artifacts
	// stay shared in <Directory>/artifacts.
	// Empty keeps the indices directly in Directory.
	Project string `json:"-"`
	// Sandbox runs every head Lake command in Bubblewrap with an overlay view
	// of the shared artifacts (lake_sandbox.go). Nil runs Lake unsandboxed.
	Sandbox *LakeSandbox `json:"-"`
	// Publishes is true for a build that the controller lets publish. The
	// sandboxed Lake of every other build runs sources that nobody accepted
	// for the project, so what it writes is kept apart (sharesWrites).
	Publishes bool `json:"-"`
	// Writable lists extra existing host paths that a sandboxed Lake may
	// write, bound at the same path: the build's TMPDIR and HOME and the
	// exact log files that Lake and the stubs append to.
	Writable []string `json:"-"`
	// RetryMap is the retry map of an infrastructure retry of a publishing
	// attempt (cache_retry.go). Nil imports none.
	RetryMap *RetryMap `json:"-"`
}

// projectName is attempt.ValidName's syntax. A project names a directory.
var projectName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

var catalogGeneration = regexp.MustCompile(`^[a-f0-9]{32}$`)

// CatalogGenerationValid reports whether s is empty or a catalog generation.
func CatalogGenerationValid(s string) bool { return s == "" || catalogGeneration.MatchString(s) }

// sharesWrites reports whether later publishing builds may read what this build
// writes to the shared stores. A sandboxed build that does not publish writes
// its artifacts and Mathlib archives below UnpublishedDirectoryName and seals no
// mapping index. An unsandboxed build is the operator's own.
func (p *CacheProfile) sharesWrites() bool { return p.Sandbox == nil || p.Publishes }

// mathlibDirectory is the Mathlib archive directory of this build. Its lock is
// the lock of MathlibCacheDirectory.
func (p *CacheProfile) mathlibDirectory() string {
	if p.sharesWrites() {
		return p.MathlibCacheDirectory
	}
	return filepath.Join(p.MathlibCacheDirectory, UnpublishedDirectoryName)
}

// InheritRuntime copies the build context (Project, Sandbox, Publishes, Writable,
// RetryMap) from another profile, for example to a frozen copy of it.
func (p *CacheProfile) InheritRuntime(from *CacheProfile) {
	if p == nil || from == nil {
		return
	}
	p.Project, p.Publishes = from.Project, from.Publishes
	p.Writable = append([]string(nil), from.Writable...)
	p.RetryMap = nil
	if from.RetryMap != nil {
		retry := *from.RetryMap
		p.RetryMap = &retry
	}
	p.Sandbox = nil
	if from.Sandbox != nil {
		sandbox := *from.Sandbox
		p.Sandbox = &sandbox
	}
}

// IndexDirectory holds the project's warm mapping indices and dependency
// builds and their staging and view directories. A profile without a
// project keeps them directly in Directory.
func (p *CacheProfile) IndexDirectory() string {
	if p.Project == "" {
		return p.Directory
	}
	return filepath.Join(p.Directory, "projects", p.Project)
}

// Cache package selectors use bounded ASCII Lean identifier segments.
var cachePackageName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_']*(\.[A-Za-z_][A-Za-z0-9_']*)*$`)

type CacheMapping struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	// Service and Scope override the profile route for this pinned map. Both
	// must be set together, for example for a read-only upstream baseline.
	Service string `json:"service,omitempty"`
	Scope   string `json:"scope,omitempty"`
	// Package selects the dependency package for stock lake cache add. Empty
	// selects the root package, as in the native Lake command.
	Package string `json:"package,omitempty"`
}

func (m CacheMapping) route(profile *CacheProfile) (service, scope string) {
	if m.Service != "" {
		return m.Service, m.Scope
	}
	return profile.Service, profile.Scope
}

func (m CacheMapping) addArguments(path string, profile *CacheProfile) []string {
	service, scope := m.route(profile)
	args := []string{"cache", "add", path, "--service=" + service, "--scope=" + scope}
	if m.Package != "" {
		args = append(args, "--package="+m.Package)
	}
	return args
}

func LoadCacheProfile(path string) (*CacheProfile, error) {
	data, err := readCacheFile(path, 1<<20)
	if err != nil {
		return nil, err
	}
	var p CacheProfile
	if err := Decode(bytes.NewReader(data), &p); err != nil {
		return nil, err
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return &p, nil
}

func readCacheFile(path string, limit int64) ([]byte, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > limit {
		return nil, fmt.Errorf("invalid or oversized Lake cache file: %s", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("Lake cache file exceeds limit: %s", path)
	}
	return data, nil
}

// Cache routing comes from the pinned profile, not ambient host variables.
func withoutCacheOverrides(env []string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "LAKE_NO_CACHE", "LAKE_CACHE_SERVICE", "LAKE_CACHE_ARTIFACT_ENDPOINT", "LAKE_CACHE_REVISION_ENDPOINT":
		default:
			out = append(out, entry)
		}
	}
	return out
}

func validCacheScope(scope string) bool {
	if scope == "" || strings.HasPrefix(scope, "-") || strings.ContainsAny(scope, "\x00\r\n") {
		return false
	}
	for segment := range strings.SplitSeq(scope, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

func (p *CacheProfile) Validate() error {
	if p == nil {
		return nil
	}
	if !CacheKeyValid(p.CacheKey) {
		return fmt.Errorf("Lake cache profile requires an cache identity")
	}
	for _, path := range []string{p.Directory, p.Config} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return fmt.Errorf("Lake cache paths must be absolute and clean")
		}
	}
	if p.MathlibCacheDirectory != "" && (!filepath.IsAbs(p.MathlibCacheDirectory) || filepath.Clean(p.MathlibCacheDirectory) != p.MathlibCacheDirectory || strings.ContainsAny(p.MathlibCacheDirectory, "\x00\r\n")) {
		return fmt.Errorf("Mathlib cache directory must be absolute and clean")
	}
	if p.Service == "" || !validCacheScope(p.Scope) || strings.HasPrefix(p.Service, "-") || strings.ContainsAny(p.Service+p.Scope, "\x00\r\n") {
		return fmt.Errorf("Lake cache requires an explicit service and scope")
	}
	if len(p.Mappings) > 256 {
		return fmt.Errorf("too many Lake cache input maps")
	}
	if !CatalogGenerationValid(p.CatalogGeneration) {
		return fmt.Errorf("invalid Lake cache catalog generation")
	}
	if p.Project != "" && !projectName.MatchString(p.Project) {
		return fmt.Errorf("invalid Lake cache project name")
	}
	if len(p.Writable) > 64 {
		return fmt.Errorf("too many writable Lake sandbox paths")
	}
	for _, path := range p.Writable {
		if !cleanAbsolute(path) {
			return fmt.Errorf("writable Lake sandbox paths must be absolute, clean and not the root")
		}
	}
	if p.Sandbox != nil && (!cleanAbsolute(p.Sandbox.Bubblewrap) || !cleanAbsolute(p.Sandbox.RootFS)) {
		return fmt.Errorf("Lake sandbox paths must be absolute, clean and not the root")
	}
	if !DigestValid(p.ConfigSHA256) {
		return fmt.Errorf("Lake cache system configuration requires a SHA-256 digest")
	}
	privateSeen := false
	for _, m := range p.Mappings {
		if m.Package != "" && (len(m.Package) > 200 || !cachePackageName.MatchString(m.Package)) {
			return fmt.Errorf("invalid Lake cache package selector")
		}
		if (m.Service == "") != (m.Scope == "") || (m.Scope != "" && !validCacheScope(m.Scope)) || strings.HasPrefix(m.Service, "-") || strings.ContainsAny(m.Service+m.Scope, "\x00\r\n") {
			return fmt.Errorf("Lake cache mapping service and scope must be a valid pair")
		}
		if !filepath.IsAbs(m.Path) || filepath.Clean(m.Path) != m.Path || !DigestValid(m.SHA256) {
			return fmt.Errorf("Lake cache mappings require absolute paths and SHA-256 digests")
		}
		service, scope := m.route(p)
		if m.Package == "" && service == p.Service && scope == p.Scope {
			privateSeen = true
		} else if privateSeen {
			return fmt.Errorf("external Lake cache maps must precede private maps")
		}
	}
	return nil
}

// freezeCacheMappings checks the operator's pins and gives Lake private copies.
// A map can describe millions of artifacts, but no artifact tree is scanned.
func freezeCacheMappings(p *CacheProfile, dir string) ([]string, error) {
	var paths []string
	for i, m := range p.Mappings {
		data, err := readCacheFile(m.Path, 128<<20)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != m.SHA256 {
			return nil, fmt.Errorf("Lake cache mapping %d digest mismatch", i)
		}
		path := filepath.Join(dir, fmt.Sprintf("%03d.jsonl", i))
		if err := os.WriteFile(path, data, 0600); err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	return paths, nil
}

func freezeCacheConfig(p *CacheProfile, dir string) (string, error) {
	data, err := readCacheFile(p.Config, 1<<20)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != p.ConfigSHA256 {
		return "", fmt.Errorf("Lake cache configuration digest mismatch")
	}
	path := filepath.Join(dir, "config.toml")
	return path, os.WriteFile(path, data, 0600)
}
