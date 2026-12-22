package buildcontext

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/BurntSushi/toml"
	"github.com/mathlib-initiative/cuenca/go/internal/btrfs"
)

const (
	publicIndexName  = "public-index"
	publicIndexStage = ".public-index-stage"
	publicIndexWork  = ".public-index-work"
)

// mappingIndexKey identifies the stock Lake index of the public prefix. The
// root TOML fixes the package namespace. The pinned system configuration fixes
// service resolution. A source revision or a change to the private tail does
// not change the index. A profile whose first map is a map of its own route
// has an empty prefix (prefix 0): it has a key, no public generation, and a
// private generation of its own maps.
func mappingIndexKey(c Description, p *CacheProfile, config string) (key string, prefix int) {
	if !p.IsolateMappings || len(p.Mappings) == 0 {
		return "", 0
	}
	if _, err := os.Lstat(filepath.Join(c.PackageRoot(), "lakefile.lean")); !errors.Is(err, os.ErrNotExist) {
		return "", 0
	}
	root, err := readCacheFile(filepath.Join(c.PackageRoot(), "lakefile.toml"), 1<<20)
	if err != nil {
		return "", 0
	}
	system, err := readCacheFile(config, 1<<20)
	if err != nil {
		return "", 0
	}
	var settings map[string]any
	if err := toml.Unmarshal(system, &settings); err != nil {
		return "", 0
	}
	cacheSettings, _ := settings["cache"].(map[string]any)
	var entries []map[string]any
	switch configured := cacheSettings["service"].(type) {
	case []map[string]any:
		entries = configured
	case []any:
		for _, value := range configured {
			entry, ok := value.(map[string]any)
			if !ok {
				return "", 0
			}
			entries = append(entries, entry)
		}
	}
	services := make(map[string]bool, len(entries))
	for _, service := range entries {
		name, _ := service["name"].(string)
		if name == "" || services[name] {
			return "", 0
		}
		services[name] = true
	}

	type route struct{ SHA256, Service, Scope string }
	var maps []route
	for _, mapping := range p.Mappings {
		service, scope := mapping.route(p)
		if mapping.Package == "" && service == p.Service && scope == p.Scope {
			break
		}
		if mapping.Package != "" || !services[service] {
			return "", 0
		}
		maps = append(maps, route{mapping.SHA256, service, scope})
	}
	data, err := json.Marshal(struct {
		Version                  int
		RootSHA256, ConfigSHA256 string
		CacheKey                 string
		Toolchain                Toolchain
		Mappings                 []route
	}{1, digestBytes(root), p.ConfigSHA256, c.CacheKey, c.Toolchain, maps})
	if err != nil {
		return "", 0
	}
	return digestBytes(data), len(maps)
}

func digestBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// The public and private generations (this file and cache_tail.go, except
// tailMapDelta) serve only builds without a usable record of their workspace
// maps, such as builds that start without a template. A build with a usable
// record (cache_template.go) reads and publishes no index generation.

type publicMappingIndex struct {
	// shared is the project's index directory (CacheProfile.IndexDirectory).
	shared, view, key string
	prefix            int
	hit               bool
	// tail describes the private generation: the sealed public prefix plus
	// the private tail maps of the profile route.
	tail privateTail
}

// preparePublicMappingIndex is called with the existing Lake cache lock held.
// The writable view lives on the same filesystem as the generation. Its fixed
// path also lets a subsequent lock holder reclaim an interrupted build's view.
// A nil index leaves the caller on the ordinary mapping import path. The maps
// are the frozen, verified copies; dir is the build's private input directory.
// Generations, stages and the view live in the project's index directory, so
// a build of one project never replaces another project's index. Artifacts
// stay in the shared store.
func preparePublicMappingIndex(c Description, p *CacheProfile, config string, maps []string, dir string) (_ *publicMappingIndex, err error) {
	if !p.IsolateMappings || !btrfs.Supported(p.Directory) {
		return nil, nil
	}
	shared := p.IndexDirectory()
	if err := os.MkdirAll(shared, 0700); err != nil {
		return nil, err
	}
	view := filepath.Join(shared, publicIndexWork)
	if err := removeMappingIndexTree(view); err != nil {
		return nil, err
	}
	for _, stage := range []string{publicIndexStage, privateIndexStage} {
		if err := removeMappingIndexTree(filepath.Join(shared, stage)); err != nil {
			return nil, err
		}
	}
	key, prefix := mappingIndexKey(c, p, config)
	if key == "" || len(maps) != len(p.Mappings) {
		return nil, nil
	}
	if err := os.Mkdir(view, 0700); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, removeMappingIndexTree(view))
		}
	}()
	if err := os.MkdirAll(filepath.Join(p.Directory, "artifacts"), 0700); err != nil {
		return nil, err
	}
	if err := cacheViewArtifacts(view, p.Directory, p.Sandbox != nil); err != nil {
		return nil, err
	}
	index := &publicMappingIndex{shared: shared, view: view, key: key, prefix: prefix}
	index.tail = preparePrivateTail(p, key, prefix, maps, dir)
	generation := filepath.Join(shared, publicIndexName)
	outputs := filepath.Join(view, "outputs")
	if index.tail.mode != "" {
		if err := btrfs.Snapshot(filepath.Join(shared, privateIndexName, "outputs"), outputs); err != nil {
			return nil, err
		}
	} else if prefix > 0 && reusableMappingIndex(generation, key) {
		if err := btrfs.Snapshot(filepath.Join(generation, "outputs"), outputs); err != nil {
			return nil, err
		}
		index.hit = true
	} else if err := btrfs.Create(outputs); err != nil {
		return nil, err
	}
	return index, nil
}

func reusableMappingIndex(directory, key string) bool {
	info, err := os.Lstat(directory)
	if err != nil || !info.IsDir() {
		return false
	}
	marker, err := readCacheFile(filepath.Join(directory, "key"), int64(len(key)))
	if err != nil || string(marker) != key {
		return false
	}
	outputs := filepath.Join(directory, "outputs")
	if !btrfs.IsSubvolume(outputs) {
		return false
	}
	sealed, err := btrfs.ReadOnly(outputs)
	return err == nil && sealed
}

// publish seals the public prefix before anything can import a private map.
func (index *publicMappingIndex) publish() error {
	return publishMappingGeneration(index.shared, index.view, publicIndexName, publicIndexStage, index.key, nil)
}

// publishMappingGeneration seals the view's outputs as a named generation.
// The previous generation is removed only after the replacement is ready.
// An interruption leaves an unusable staging directory for the next owner.
// The optional extra function adds files to the stage before it is renamed.
func publishMappingGeneration(shared, view, name, stageName, key string, extra func(stage string) error) (err error) {
	stage := filepath.Join(shared, stageName)
	if err := os.Mkdir(stage, 0700); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, removeMappingIndexTree(stage))
		}
	}()
	sealed := filepath.Join(stage, "outputs")
	if err := btrfs.Snapshot(filepath.Join(view, "outputs"), sealed); err != nil {
		return err
	}
	if err := btrfs.SetReadOnly(sealed, true); err != nil {
		return err
	}
	if extra != nil {
		if err := extra(stage); err != nil {
			return err
		}
	}
	marker := filepath.Join(stage, "key")
	if err := os.WriteFile(marker, []byte(key), 0600); err != nil {
		return err
	}
	if err := syncIndexPath(marker); err != nil {
		return err
	}
	if err := syncIndexPath(stage); err != nil {
		return err
	}
	generation := filepath.Join(shared, name)
	if err := removeMappingIndexTree(generation); err != nil {
		return err
	}
	if err := os.Rename(stage, generation); err != nil {
		return err
	}
	return syncIndexPath(shared)
}

func syncIndexPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// The view, generation and staging directory each contain at most one known
// subvolume. Destroy it explicitly before removing the surrounding directory.
func removeMappingIndexTree(directory string) error {
	info, err := os.Lstat(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		outputs := filepath.Join(directory, "outputs")
		if btrfs.IsSubvolume(outputs) {
			if err := btrfs.Destroy(outputs); err != nil {
				return err
			}
		}
	}
	return os.RemoveAll(directory)
}

func cacheIndexLog(stderr io.Writer, format string, args ...any) {
	if stderr != nil {
		fmt.Fprintf(stderr, "cuenca: "+format+"\n", args...)
	}
}
