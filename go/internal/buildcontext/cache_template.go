package buildcontext

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// A head build that succeeds records the maps that it had imported, in the
// directory TemplateMaps beside the workspace description. A sealed template
// is a snapshot of the workspace, so it carries the record, and the
// materializer keeps the directory when it brings the snapshot to a new
// source. The Lake state of such a workspace already holds the outputs that
// the build restored through those maps. The next build in the workspace, or
// in a snapshot of it, then imports only the entries that its own maps add or
// change (templateDelta), into an empty private view.
//
// The record only removes imports. An entry that is left out and that the
// workspace does not hold makes Lake compile the module; Lake checks every
// module in every case. A record that does not fit the profile, or a delta
// that is not certain, gives the ordinary import.
//
// The directory is outside the mounts of a sandboxed Lake. Only a successful
// build of the default targets replaces the record; a failed or partial build
// keeps the one before it. Such a build can only have removed or replaced
// outputs that the record covers, and Lake compiles those modules again: an
// older record gives a larger delta, never a wrong one. So the build after a
// compile error in a session imports only the new entries.
const (
	TemplateMaps = ".cuenca-template-maps"

	templateMapsRecord  = "maps.json"
	templateMapsStage   = TemplateMaps + ".stage"
	templateMapsVersion = 1
	templateDeltaFile   = "template-delta.jsonl"

	templateDelta = "template-delta"
)

type templateMapRoute struct {
	SHA256  string `json:"sha256"`
	Service string `json:"service"`
	Scope   string `json:"scope"`
	Package string `json:"package"`
}

// workspaceMaps is the record. The tail maps are the root-package maps of the
// profile route; the directory holds a copy of each (tailMapName). The maps
// before them are named by digest and route only.
type workspaceMaps struct {
	Version      int                `json:"version"`
	CacheKey     string             `json:"cache_key"`
	ConfigSHA256 string             `json:"config_sha256"`
	Service      string             `json:"service"`
	Scope        string             `json:"scope"`
	Prefix       []templateMapRoute `json:"prefix"`
	Tail         []string           `json:"tail"`
}

// workspaceMapsOf describes the maps of a profile. It refuses a profile whose
// maps of its own route are not one run at the end, as Validate requires.
func workspaceMapsOf(c Description, p *CacheProfile) (workspaceMaps, bool) {
	w := workspaceMaps{Version: templateMapsVersion, CacheKey: c.CacheKey, ConfigSHA256: p.ConfigSHA256, Service: p.Service, Scope: p.Scope, Prefix: []templateMapRoute{}, Tail: []string{}}
	for _, m := range p.Mappings {
		service, scope := m.route(p)
		own := m.Package == "" && service == p.Service && scope == p.Scope
		switch {
		case own:
			w.Tail = append(w.Tail, m.SHA256)
		case len(w.Tail) > 0:
			return w, false
		default:
			w.Prefix = append(w.Prefix, templateMapRoute{m.SHA256, service, scope, m.Package})
		}
	}
	return w, true
}

// workspaceMapDelta is what a build imports in place of its maps.
type workspaceMapDelta struct {
	// ok means that the workspace has a usable record: the build imports
	// only delta, or nothing when entries is 0.
	ok      bool
	prefix  int
	delta   string
	entries int
	// reason says why an existing record is not used.
	reason string
}

// prepareWorkspaceMapDelta compares the record at recorded with the build's
// profile. maps are the build's frozen maps, and dir is its private input
// directory, which receives the delta.
func prepareWorkspaceMapDelta(recorded string, c Description, p *CacheProfile, maps []string, dir string) (d workspaceMapDelta) {
	if info, err := os.Lstat(recorded); errors.Is(err, os.ErrNotExist) {
		return d
	} else if err != nil || !info.IsDir() {
		d.reason = "unreadable record"
		return d
	}
	var old workspaceMaps
	data, err := readCacheFile(filepath.Join(recorded, templateMapsRecord), 1<<20)
	if err == nil {
		err = DecodeVersion(bytes.NewReader(data), "workspace map record", templateMapsVersion, &old)
	}
	if err != nil {
		d.reason = "unreadable record"
		return d
	}
	current, ok := workspaceMapsOf(c, p)
	if !ok || !p.IsolateMappings || len(maps) != len(p.Mappings) {
		d.reason = "profile shape"
		return d
	}
	if old.CacheKey != current.CacheKey || old.ConfigSHA256 != current.ConfigSHA256 || old.Service != current.Service || old.Scope != current.Scope {
		d.reason = "different environment, configuration or route"
		return d
	}
	if !slices.Equal(old.Prefix, current.Prefix) {
		d.reason = "different maps before the profile route"
		return d
	}
	d.prefix = len(current.Prefix)
	if slices.Equal(old.Tail, current.Tail) {
		d.ok = true
		return d
	}
	before, err := readTailMaps(recorded, old.Tail)
	if err != nil {
		d.reason = "recorded maps: " + err.Error()
		return d
	}
	var after [][]byte
	for _, path := range maps[d.prefix:] {
		data, err := readCacheFile(path, 128<<20)
		if err != nil {
			d.reason = "frozen map: " + err.Error()
			return d
		}
		after = append(after, data)
	}
	delta, entries, reason := tailMapDelta(before, after)
	if reason != "" {
		d.reason = reason
		return d
	}
	if entries > 0 {
		d.delta = filepath.Join(dir, templateDeltaFile)
		if err := os.WriteFile(d.delta, delta, 0600); err != nil {
			d.reason = "write delta: " + err.Error()
			return d
		}
	}
	d.ok, d.entries = true, entries
	return d
}

// recordWorkspaceMaps writes the record of the build's maps at recorded. The
// rename publishes it; a stage that an interruption leaves is never read.
func recordWorkspaceMaps(recorded string, c Description, p *CacheProfile, maps []string) (err error) {
	w, ok := workspaceMapsOf(c, p)
	if !ok || len(maps) != len(p.Mappings) {
		return nil
	}
	stage := filepath.Join(filepath.Dir(recorded), templateMapsStage)
	if err := os.RemoveAll(stage); err != nil {
		return err
	}
	if err := os.Mkdir(stage, 0700); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(stage))
		}
	}()
	write := func(name string, data []byte) error {
		path := filepath.Join(stage, name)
		if err := os.WriteFile(path, data, 0600); err != nil {
			return err
		}
		return syncIndexPath(path)
	}
	for i, path := range maps[len(w.Prefix):] {
		data, err := readCacheFile(path, 128<<20)
		if err != nil {
			return err
		}
		if digestBytes(data) != w.Tail[i] {
			return fmt.Errorf("frozen map %d changed", i)
		}
		if err := write(tailMapName(i), data); err != nil {
			return err
		}
	}
	record, err := json.Marshal(w)
	if err != nil {
		return err
	}
	if err := write(templateMapsRecord, append(record, '\n')); err != nil {
		return err
	}
	if err := syncIndexPath(stage); err != nil {
		return err
	}
	// A rename does not replace a directory. Between the removal and the
	// rename no record exists, which costs a full import at most.
	if err := os.RemoveAll(recorded); err != nil {
		return err
	}
	return os.Rename(stage, recorded)
}

// FullBuild reports whether Lake's arguments build the default targets: no
// positional target and no --no-build. Only such a build leaves every module
// of the workspace up to date, so only it records the workspace maps. A
// template does not need it (hostservice sealScope): its key names the root
// configuration.
func FullBuild(args []string) bool {
	for _, a := range args {
		if a == "--no-build" || !strings.HasPrefix(a, "-") {
			return false
		}
	}
	return true
}
