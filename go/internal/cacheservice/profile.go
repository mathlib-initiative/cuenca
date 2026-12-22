package cacheservice

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"syscall"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/lakemap"
)

// The installed catalog holds one directory <cache key>/<project> for each
// project of each cache key: profile.json, its reader configuration and
// content-addressed maps <sha256>.jsonl. This service owns only the advance of
// the accepted private map. The operator's baseline tool takes the same file
// lock (<catalog>/<cache key>/.<project>-advance.lock) and compares the same
// digest.
const maxProfile = 1 << 20

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// readPlain reads a regular file of at most limit bytes without following a link.
func readPlain(path string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, fmt.Errorf("%s is not a bounded regular file", filepath.Base(path))
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, fmt.Errorf("%s unavailable", filepath.Base(path))
	}
	return data, nil
}

// pinned reads a file whose SHA-256 must equal sha.
func pinned(path, sha string, limit int64) ([]byte, error) {
	data, err := readPlain(path, limit)
	if err != nil {
		return nil, err
	}
	if digest(data) != sha {
		return nil, fmt.Errorf("%s differs from its pin", filepath.Base(path))
	}
	return data, nil
}

// external reports a read-only upstream mapping: another route or a package.
func external(p *buildcontext.CacheProfile, m buildcontext.CacheMapping) bool {
	service, scope := p.Service, p.Scope
	if m.Service != "" {
		service, scope = m.Service, m.Scope
	}
	return m.Package != "" || service != p.Service || scope != p.Scope
}

func splitMappings(p *buildcontext.CacheProfile) (externals, privates []buildcontext.CacheMapping) {
	for _, m := range p.Mappings {
		if external(p, m) {
			externals = append(externals, m)
		} else {
			privates = append(privates, m)
		}
	}
	return externals, privates
}

// readerPolicy is what a build's readers depend on, apart from the private
// accepted map selection, which advances while requests wait
// (native_cache_config.profile_identity of the external mappings).
type readerPolicy struct {
	CacheKey              string          `json:"cache_key"`
	Directory             string          `json:"directory"`
	ConfigSHA256          string          `json:"config_sha256"`
	Service               string          `json:"service"`
	Scope                 string          `json:"scope"`
	MathlibCacheDirectory string          `json:"mathlib_cache_directory"`
	CatalogGeneration     string          `json:"catalog_generation"`
	Mappings              []policyMapping `json:"mappings"`
}

type policyMapping struct {
	SHA256  string `json:"sha256"`
	Package string `json:"package"`
	Service string `json:"service"`
	Scope   string `json:"scope"`
}

func policyOf(p *buildcontext.CacheProfile) readerPolicy {
	externals, _ := splitMappings(p)
	r := readerPolicy{CacheKey: p.CacheKey, Directory: p.Directory, ConfigSHA256: p.ConfigSHA256, Service: p.Service,
		Scope: p.Scope, MathlibCacheDirectory: p.MathlibCacheDirectory, CatalogGeneration: p.CatalogGeneration, Mappings: []policyMapping{}}
	for _, m := range externals {
		service, scope := p.Service, p.Scope
		if m.Service != "" {
			service, scope = m.Service, m.Scope
		}
		r.Mappings = append(r.Mappings, policyMapping{SHA256: m.SHA256, Package: m.Package, Service: service, Scope: scope})
	}
	return r
}

// installed is one project's installed profile.
type installed struct {
	dir     string
	raw     []byte
	sha     string
	profile *buildcontext.CacheProfile
	fields  map[string]json.RawMessage
}

// loadInstalled reads <catalog>/<key>/<project>/profile.json and checks it
// against the cache key and the project's scope.
func (s *Service) loadInstalled(project, key string) (*installed, error) {
	dir := filepath.Join(s.config.Profiles, key, project)
	raw, err := readPlain(filepath.Join(dir, "profile.json"), maxProfile)
	if err != nil {
		return nil, fmt.Errorf("installed profile of %s: %w", project, err)
	}
	var p buildcontext.CacheProfile
	if err := buildcontext.Decode(bytes.NewReader(raw), &p); err != nil {
		return nil, fmt.Errorf("installed profile of %s: %w", project, err)
	}
	if err := p.Validate(); err != nil {
		return nil, fmt.Errorf("installed profile of %s: %w", project, err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	if p.CacheKey != key || p.Directory != "/state/native-lake-cache/"+p.CacheKey {
		return nil, fmt.Errorf("installed profile of %s belongs to another environment", project)
	}
	if p.Scope != s.config.Projects[project].Scope {
		return nil, fmt.Errorf("installed profile of %s differs from its project scope", project)
	}
	if filepath.Dir(p.Config) != dir {
		return nil, fmt.Errorf("installed profile of %s names another directory", project)
	}
	for _, m := range p.Mappings {
		if m.Path != filepath.Join(dir, m.SHA256+".jsonl") {
			return nil, fmt.Errorf("installed profile of %s names a map outside its directory", project)
		}
	}
	return &installed{dir: dir, raw: raw, sha: digest(raw), profile: &p, fields: fields}, nil
}

// errReaders: the build's readers differ from the installed ones.
var errReaders = errors.New("installed profile differs from the accepted build profile")

// samePolicy compares the readers of a build with the installed ones. Another
// catalog generation is errOtherGeneration: the build can never publish.
func samePolicy(build, installed readerPolicy) error {
	if build.CatalogGeneration != installed.CatalogGeneration {
		return errOtherGeneration
	}
	if !reflect.DeepEqual(build, installed) {
		return errReaders
	}
	return nil
}

// matchesBuild checks that the build's recorded profile has the installed
// readers (samePolicy). A clean project build imports no project map.
func matchesBuild(evidence, current *buildcontext.CacheProfile, clean bool) error {
	want := policyOf(current)
	if clean {
		if !evidence.IsolateMappings || len(evidence.Mappings) != 0 {
			return errReaders
		}
		want.Mappings = []policyMapping{}
	}
	return samePolicy(policyOf(evidence), want)
}

// readMaps reads the pinned private maps of a profile directory and merges
// them in order; their total size is bounded like one map.
func readMaps(dir string, mappings []buildcontext.CacheMapping) (lakemap.Map, error) {
	merged := lakemap.New()
	var total int
	for _, m := range mappings {
		data, err := pinned(filepath.Join(dir, m.SHA256+".jsonl"), m.SHA256, lakemap.MaxBytes)
		if err != nil {
			return lakemap.Map{}, err
		}
		if total += len(data); total > lakemap.MaxBytes {
			return lakemap.Map{}, fmt.Errorf("selected native maps exceed their combined bound")
		}
		parsed, err := lakemap.Parse(data)
		if err != nil {
			return lakemap.Map{}, err
		}
		merged = lakemap.Merge(merged, parsed)
	}
	return merged, nil
}

// lockAdvance takes the project's advance lock, which the operator's baseline
// tool shares.
func (s *Service) lockAdvance(project string) (func(), error) {
	path := filepath.Join(s.config.Profiles, filepath.Dir(project), "."+filepath.Base(project)+"-advance.lock")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if errors.Is(err, os.ErrPermission) {
		f, err = os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	}
	if err != nil {
		return nil, fmt.Errorf("profile advance lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

// advance selects Merge(current private maps, delta) as the project's one
// private map. It changes nothing when the profile already selects it. A
// reader policy that changed since the plan is an error; a later pass
// recomputes from the current profile.
func (s *Service) advance(project string, policy readerPolicy, delta lakemap.Map) (string, error) {
	unlock, err := s.lockAdvance(filepath.Join(policy.CacheKey, project))
	if err != nil {
		return "", err
	}
	defer unlock()
	current, err := s.loadInstalled(project, policy.CacheKey)
	if err != nil {
		return "", err
	}
	if err := samePolicy(policy, policyOf(current.profile)); errors.Is(err, errOtherGeneration) {
		return "", err
	} else if err != nil {
		return "", fmt.Errorf("the native read configuration of %s changed before publication", project)
	}
	externals, privates := splitMappings(current.profile)
	selected, err := readMaps(current.dir, privates)
	if err != nil {
		return "", err
	}
	encoded := lakemap.Merge(selected, delta).Encode()
	if err := checkMapSize("selected native map", len(encoded)); err != nil {
		return "", err
	}
	sha := digest(encoded)
	desired := append(append([]buildcontext.CacheMapping{}, externals...),
		buildcontext.CacheMapping{Path: filepath.Join(current.dir, sha+".jsonl"), SHA256: sha})
	if reflect.DeepEqual(current.profile.Mappings, desired) {
		return current.sha, nil
	}
	if err := writeOnce(filepath.Join(current.dir, sha+".jsonl"), encoded, sha); err != nil {
		return "", err
	}
	// The modification time of a map that no profile selects is the time
	// when its selection ended (pruneCatalog).
	now := time.Now()
	for _, m := range privates {
		if m.SHA256 != sha {
			if err := os.Chtimes(filepath.Join(current.dir, m.SHA256+".jsonl"), now, now); err != nil {
				return "", err
			}
		}
	}
	// Keep every other field of the installed profile as it is.
	var mappings []json.RawMessage
	var originals []json.RawMessage
	if err := json.Unmarshal(current.fields["mappings"], &originals); err != nil || len(originals) != len(current.profile.Mappings) {
		return "", fmt.Errorf("installed profile mappings are not a list")
	}
	for i, m := range current.profile.Mappings {
		if external(current.profile, m) {
			mappings = append(mappings, originals[i])
		}
	}
	private, _ := json.Marshal(map[string]string{"path": filepath.Join(current.dir, sha+".jsonl"), "sha256": sha})
	mappings = append(mappings, private)
	list, _ := json.Marshal(mappings)
	fields := map[string]json.RawMessage{}
	maps.Copy(fields, current.fields)
	fields["mappings"] = list
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(fields); err != nil {
		return "", err
	}
	if buf.Len() > maxProfile {
		return "", fmt.Errorf("the native profile exceeds its bound")
	}
	if err := writeAtomic(filepath.Join(current.dir, "profile.json"), buf.Bytes(), 0o644); err != nil {
		return "", err
	}
	return digest(buf.Bytes()), nil
}

// writeOnce creates a content-addressed file without replacing an existing
// one; an existing file must have the same digest.
func writeOnce(path string, data []byte, sha string) error {
	if _, err := pinned(path, sha, int64(len(data))); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".native-map-")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	_, werr := f.Write(data)
	if werr == nil {
		werr = f.Chmod(0o644)
	}
	if werr == nil {
		werr = f.Sync()
	}
	if err := f.Close(); werr == nil {
		werr = err
	}
	if werr != nil {
		return werr
	}
	if err := os.Link(name, path); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if _, err := pinned(path, sha, int64(len(data))); err != nil {
		return err
	}
	return syncDirectory(dir)
}
