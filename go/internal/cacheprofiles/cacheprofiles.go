// Package cacheprofiles selects the installed native Lake cache profile of a
// project. The operator installs one profile for each controller project
// as DIR/<project>/profile.json within a selected cache-key directory.
// A caller names only the project; no path
// comes from a request.
package cacheprofiles

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
)

// ProfileName is the name of a project's profile in its directory.
const ProfileName = "profile.json"

// ErrUnknownProject: the directory holds no profile for the project.
var ErrUnknownProject = errors.New("no native cache profile is installed for the project")

// projectName is the grammar of controller project and attempt names
// (attempt.ValidName). This package does not import attempt.
var projectName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// ValidDirectory checks the operator's profile directory: an absolute,
// clean path. It need not exist yet.
func ValidDirectory(dir string) error {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
		return fmt.Errorf("the native cache profile directory must be an absolute clean path")
	}
	return nil
}

// Load reads and validates the profile of project from dir. The project's
// directory must be a real directory, not a link; buildcontext.LoadCacheProfile
// opens profile.json without following a link. A missing project, and a
// project name outside the grammar, give an error that wraps ErrUnknownProject.
func Load(dir, project string) (*buildcontext.CacheProfile, error) {
	if err := ValidDirectory(dir); err != nil {
		return nil, err
	}
	if !projectName.MatchString(project) {
		return nil, fmt.Errorf("%w: invalid project name %q", ErrUnknownProject, project)
	}
	projectDir := filepath.Join(dir, project)
	info, err := os.Lstat(projectDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrUnknownProject, project)
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("the native cache profile directory of %s is not a directory", project)
	}
	p, err := buildcontext.LoadCacheProfile(filepath.Join(projectDir, ProfileName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrUnknownProject, project)
	}
	if err != nil {
		return nil, fmt.Errorf("native cache profile of %s: %w", project, err)
	}
	return p, nil
}

// Projects reads the valid profiles of dir by project. Names that start
// with "." (locks, temporary files) are skipped; every other entry that is
// not a valid project is reported in err, beside the valid ones.
func Projects(dir string) (profiles map[string]*buildcontext.CacheProfile, err error) {
	if err := ValidDirectory(dir); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	profiles = map[string]*buildcontext.CacheProfile{}
	var failed error
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		if !projectName.MatchString(entry.Name()) {
			failed = errors.Join(failed, fmt.Errorf("the native cache profile directory has an entry that names no project: %q", entry.Name()))
			continue
		}
		p, e := Load(dir, entry.Name())
		if e != nil {
			failed = errors.Join(failed, e)
			continue
		}
		profiles[entry.Name()] = p
	}
	return profiles, failed
}

// Stores gives the distinct cache directories of profiles, sorted. A host
// uses them for recovery at start.
func Stores(profiles map[string]*buildcontext.CacheProfile) []string {
	var stores []string
	for _, p := range profiles {
		stores = append(stores, p.Directory)
	}
	slices.Sort(stores)
	return slices.Compact(stores)
}
