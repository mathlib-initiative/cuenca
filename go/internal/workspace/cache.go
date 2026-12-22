package workspace

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"golang.org/x/sys/unix"
)

const CachePreparationFormat = "native-lake-cache-v1"

// CachePreparationLimit bounds the encoded transport, not artifact contents.
const CachePreparationLimit = 256 << 20

type cacheFile struct {
	SHA256  string `json:"sha256"`
	Data    []byte `json:"data"`
	Service string `json:"service,omitempty"`
	Scope   string `json:"scope,omitempty"`
	Package string `json:"package,omitempty"`
}

type cacheBundle struct {
	MathlibCacheDirectory string      `json:"mathlib_cache_directory,omitempty"`
	Version               int         `json:"version"`
	CacheKey              string      `json:"cache_key"`
	Service               string      `json:"service"`
	Scope                 string      `json:"scope"`
	Targets               []string    `json:"targets"`
	Config                cacheFile   `json:"config"`
	Mappings              []cacheFile `json:"mappings"`
}

func cacheDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func readCacheInput(path string, limit int64) ([]byte, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > limit {
		return nil, fmt.Errorf("invalid or oversized cache input")
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("cache input exceeds size limit")
	}
	return data, nil
}

func pinnedCacheInput(path, digest string, limit int64) (cacheFile, error) {
	data, err := readCacheInput(path, limit)
	if err != nil {
		return cacheFile{}, err
	}
	if !buildcontext.DigestValid(digest) || cacheDigest(data) != digest {
		return cacheFile{}, fmt.Errorf("cache input digest mismatch")
	}
	return cacheFile{SHA256: digest, Data: data}, nil
}

func (b cacheBundle) validate() error {
	if b.Version != 1 || len(b.Mappings) > 256 || len(b.Config.Data) > 1<<20 || len(b.Targets) > 256 || b.Config.Service != "" || b.Config.Scope != "" || b.Config.Package != "" {
		return fmt.Errorf("invalid native cache preparation bundle")
	}
	total := len(b.Config.Data)
	for _, f := range append([]cacheFile{b.Config}, b.Mappings...) {
		if len(f.Data) > 128<<20 || !buildcontext.DigestValid(f.SHA256) || cacheDigest(f.Data) != f.SHA256 {
			return fmt.Errorf("native cache preparation file digest or size differs")
		}
	}
	for _, f := range b.Mappings {
		total += len(f.Data)
	}
	if total > CachePreparationLimit/2 {
		return fmt.Errorf("native cache preparation maps exceed aggregate limit")
	}
	p := buildcontext.CacheProfile{CacheKey: b.CacheKey, Directory: "/cache", Config: "/config.toml", ConfigSHA256: b.Config.SHA256, Service: b.Service, Scope: b.Scope, MathlibCacheDirectory: b.MathlibCacheDirectory}
	for _, f := range b.Mappings {
		p.Mappings = append(p.Mappings, buildcontext.CacheMapping{Path: "/map.jsonl", SHA256: f.SHA256, Service: f.Service, Scope: f.Scope, Package: f.Package})
	}
	return p.Validate()
}

// writeInputs installs only the pinned configuration and maps. The shared
// content-addressed artifact directory belongs to the host, never the bundle.
func (b cacheBundle) writeInputs(dir, cacheDirectory string) (*buildcontext.CacheProfile, error) {
	if err := b.validate(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	p := &buildcontext.CacheProfile{CacheKey: b.CacheKey, Directory: cacheDirectory, Config: filepath.Join(dir, "config.toml"), ConfigSHA256: b.Config.SHA256, Service: b.Service, Scope: b.Scope, IsolateMappings: true, MathlibCacheDirectory: b.MathlibCacheDirectory}
	if err := os.WriteFile(p.Config, b.Config.Data, 0600); err != nil {
		return nil, err
	}
	for i, f := range b.Mappings {
		path := filepath.Join(dir, fmt.Sprintf("%03d.jsonl", i))
		if err := os.WriteFile(path, f.Data, 0600); err != nil {
			return nil, err
		}
		p.Mappings = append(p.Mappings, buildcontext.CacheMapping{Path: path, SHA256: f.SHA256, Service: f.Service, Scope: f.Scope, Package: f.Package})
	}
	return p, p.Validate()
}

// FreezeCachePreparation freezes the accepted native map set once for the
// head and all workers. Only this bounded object crosses hosts; native
// artifacts remain in persistent local caches or arrive from the service.
func FreezeCachePreparation(p *buildcontext.CacheProfile, targets []string, dir string) (*buildcontext.CacheProfile, Source, error) {
	if p == nil {
		return nil, Source{}, fmt.Errorf("native worker cache needs a cache profile")
	}
	if err := p.Validate(); err != nil {
		return nil, Source{}, err
	}
	b := cacheBundle{Version: 1, MathlibCacheDirectory: p.MathlibCacheDirectory, CacheKey: p.CacheKey, Service: p.Service, Scope: p.Scope, Targets: append([]string(nil), targets...)}
	var err error
	if b.Config, err = pinnedCacheInput(p.Config, p.ConfigSHA256, 1<<20); err != nil {
		return nil, Source{}, err
	}
	total := len(b.Config.Data)
	for _, m := range p.Mappings {
		f, err := pinnedCacheInput(m.Path, m.SHA256, int64(CachePreparationLimit/2-total))
		if err != nil {
			return nil, Source{}, err
		}
		total += len(f.Data)
		f.Service, f.Scope, f.Package = m.Service, m.Scope, m.Package
		b.Mappings = append(b.Mappings, f)
	}
	frozen, err := b.writeInputs(dir, p.Directory)
	if err != nil {
		return nil, Source{}, err
	}
	// The head's project, sandbox and writable paths are build context; the
	// bundle for the workers carries none of them.
	frozen.InheritRuntime(p)
	// The head's evidence for the cache service names the catalog generation
	// of its own profile. The workers do not need it.
	frozen.CatalogGeneration = p.CatalogGeneration
	data, err := json.Marshal(b)
	if err != nil {
		return nil, Source{}, fmt.Errorf("encode native cache bundle: %w", err)
	}
	if len(data) > CachePreparationLimit {
		return nil, Source{}, fmt.Errorf("native cache bundle exceeds encoded size limit")
	}
	path := filepath.Join(dir, "bundle.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		return nil, Source{}, err
	}
	return frozen, Source{Format: CachePreparationFormat, Location: path, SHA256: cacheDigest(data)}, nil
}

func (p *Local) cachePreparation(spec Spec, dataDir string) (*buildcontext.CacheProfile, []string, error) {
	if spec.CachePreparation == nil {
		return nil, nil, nil
	}
	input := spec.CachePreparation
	data, err := readCacheInput(input.Location, CachePreparationLimit)
	if err != nil {
		return nil, nil, err
	}
	if cacheDigest(data) != input.SHA256 {
		return nil, nil, fmt.Errorf("native cache preparation bundle digest differs")
	}
	var b cacheBundle
	if err := buildcontext.Decode(bytes.NewReader(data), &b); err != nil {
		return nil, nil, err
	}
	if b.CacheKey != spec.CacheKey {
		return nil, nil, fmt.Errorf("native cache preparation environment differs")
	}
	profile, err := b.writeInputs(filepath.Join(dataDir, "cache-inputs"), p.NativeCacheDirectory(spec.CacheKey))
	return profile, b.Targets, err
}

// NativeCacheDirectory is this host's shared native Lake cache of one build
// environment for worker-cache builds. Its artifacts are re-downloadable;
// the free-space loop of the host removes its oldest files under its
// cuenca.lock.
func (p *Local) NativeCacheDirectory(environment string) string {
	return filepath.Join(p.root, "native-cache", environment)
}
