package workspace

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
)

// The preparation declares the packages of a workspace: the root package is
// the workspace directory, and the packages file names the directory of every
// dependency. Lake writes the outputs of a package under <package>/.lake/build.
// A package configuration can name another directory; this manager does not
// support that. Every part of the manager that moves, clones, hashes or seals
// build outputs works from this one list, not from a search of the file tree.

// declaredBuilds returns the build directory of every declared package,
// relative to destination and sorted. c holds the relative paths that the
// materializer returned.
func declaredBuilds(destination string, c buildcontext.Description) ([]string, error) {
	if c.PackagesFile == "" {
		return c.BuildDirectories, buildcontext.ValidateBuildDirectories(c.BuildDirectories)
	}
	f, err := os.Open(filepath.Join(destination, c.PackagesFile))
	if err != nil {
		return nil, fmt.Errorf("packages file: %w", err)
	}
	defer f.Close()
	var file struct {
		Packages []struct {
			Name string `json:"name"`
			Type string `json:"type"`
			Dir  string `json:"dir"`
		} `json:"packages"`
	}
	if err := json.NewDecoder(io.LimitReader(f, 16<<20)).Decode(&file); err != nil {
		return nil, fmt.Errorf("packages file: %w", err)
	}
	seen := map[string]bool{}
	add := func(pkg string) error {
		if pkg == "" || !filepath.IsLocal(pkg) || filepath.Clean(pkg) != pkg {
			return fmt.Errorf("package directory is outside the workspace: %q", pkg)
		}
		seen[buildcontext.BuildDirectory(pkg)] = true
		return nil
	}
	if err := add(c.Workspace); err != nil {
		return nil, err
	}
	for _, p := range file.Packages {
		if p.Type != "path" || p.Dir == "" {
			return nil, fmt.Errorf("package %q is not a prepared directory (type %q)", p.Name, p.Type)
		}
		dir := p.Dir
		if filepath.IsAbs(dir) {
			if dir, err = filepath.Rel(destination, dir); err != nil {
				return nil, err
			}
		} else {
			// Lake reads a relative directory from the workspace root.
			dir = filepath.Join(c.Workspace, dir)
		}
		if err := add(dir); err != nil {
			return nil, fmt.Errorf("package %q: %w", p.Name, err)
		}
	}
	builds := make([]string, 0, len(seen))
	for b := range seen {
		builds = append(builds, b)
	}
	sort.Strings(builds)
	return builds, buildcontext.ValidateBuildDirectories(builds)
}

// absolute joins every relative build directory to root.
func absolute(root string, builds []string) []string {
	out := make([]string, len(builds))
	for i, b := range builds {
		out[i] = filepath.Join(root, b)
	}
	return out
}
