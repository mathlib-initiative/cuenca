package policy

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Each restricted view is what one service needs and nothing more. None of
// them carries principals, workflow identities, GitHub users, the client ID
// or the audience: a service that reads a view learns no access policy.

// The file names that WriteViews creates.
const (
	HostViewFile     = "host-projects.json"
	CacheViewFile    = "cache-projects.json"
	ObserverViewFile = "observer-projects.json"
)

// HostView is the preparation view: the root launcher and the host service
// resolve a project name to its repository, Lake directory and preparation
// mode, and nothing else.
type HostView struct {
	Version  int                    `json:"version"`
	Projects map[string]HostProject `json:"projects"`
}

// HostProject is one project of the host view.
type HostProject struct {
	Repository string `json:"repository"`
	PackageDir string `json:"package_dir"`
	Prepare    string `json:"prepare"`
}

// CacheView is the cache service view. A project entry has the shape of the
// cache service's own project configuration.
type CacheView struct {
	Version  int                     `json:"version"`
	Projects map[string]CacheProject `json:"projects"`
}

// CacheProject is one project's native cache scope and revision publication.
type CacheProject struct {
	Scope               string `json:"scope"`
	RevisionMaps        bool   `json:"revision_maps,omitempty"`
	PlatformIndependent bool   `json:"platform_independent,omitempty"`
}

// ObserverView lists the projects that observation may show.
type ObserverView struct {
	Version  int      `json:"version"`
	Projects []string `json:"projects"`
}

// HostView returns the preparation view.
func (p Policy) HostView() HostView {
	v := HostView{Version: Version, Projects: map[string]HostProject{}}
	for name, project := range p.Projects {
		v.Projects[name] = HostProject{Repository: project.Repository, PackageDir: project.PackageDir, Prepare: project.Prepare}
	}
	return v
}

// CacheView returns the cache service view.
func (p Policy) CacheView() CacheView {
	v := CacheView{Version: Version, Projects: map[string]CacheProject{}}
	for name, project := range p.Projects {
		v.Projects[name] = CacheProject{Scope: project.Scope(), RevisionMaps: project.Cache.RevisionMaps, PlatformIndependent: project.Cache.PlatformIndependent}
	}
	return v
}

// ObserverView returns the observed projects, sorted; empty without an
// observer configuration.
func (p Policy) ObserverView() ObserverView {
	v := ObserverView{Version: Version, Projects: []string{}}
	if p.Access.Observer != nil {
		v.Projects = append(v.Projects, p.Access.Observer.Projects...)
		slices.Sort(v.Projects)
	}
	return v
}

// WriteViews writes every restricted view to dir, each file atomically.
func (p Policy) WriteViews(dir string) error {
	for name, value := range map[string]any{
		HostViewFile:     p.HostView(),
		CacheViewFile:    p.CacheView(),
		ObserverViewFile: p.ObserverView(),
	} {
		data, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			return err
		}
		if err := writeAtomic(filepath.Join(dir, name), append(data, '\n')); err != nil {
			return err
		}
	}
	return nil
}

func writeAtomic(name string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(name), ".policy-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(0644)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), name)
}

// LoadHostView reads and validates a host view.
func LoadHostView(path string) (HostView, error) {
	var v HostView
	if err := loadView(path, &v); err != nil {
		return v, err
	}
	if v.Version != Version || len(v.Projects) == 0 {
		return v, fmt.Errorf("%s: invalid host project view", path)
	}
	for name, project := range v.Projects {
		if !ValidName(name) || validSource(project.Repository) != nil || !validLayout(project.PackageDir, project.Prepare) {
			return v, fmt.Errorf("%s: invalid project %q", path, name)
		}
	}
	return v, nil
}

// LoadCacheView reads and validates a cache view.
func LoadCacheView(path string) (CacheView, error) {
	var v CacheView
	if err := loadView(path, &v); err != nil {
		return v, err
	}
	if v.Version != Version || len(v.Projects) == 0 {
		return v, fmt.Errorf("%s: invalid cache project view", path)
	}
	scopes := map[string]CacheProject{}
	for name, project := range v.Projects {
		cache := Cache{RevisionMaps: project.RevisionMaps, PlatformIndependent: project.PlatformIndependent}
		scope := strings.ToLower(project.Scope)
		prior, seen := scopes[scope]
		if !ValidName(name) || !validScope(project.Scope) || validCache(cache) != nil || (seen && prior != project) {
			return v, fmt.Errorf("%s: invalid project %q", path, name)
		}
		scopes[scope] = project
	}
	return v, nil
}

func loadView(path string, v any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := readBounded(f, maxPolicyBytes)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if err := Decode(data, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}
