// Package prep captures repository recipes and materializes them as private
// build workspaces. It has no dependency on worker RPCs or the coordinator.
package prep

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
)

const MaxArchive = int64(8 << 30)
const MaxEntries = 1_000_000
const maxMetadata = 1 << 20

var ErrChanged = errors.New("sources changed during capture; capture again")

type Package struct {
	SubDir   string `json:"subDir,omitempty"`
	Name     string `json:"name"`
	Config   string `json:"config"`
	Manifest string `json:"manifest"`
}
type Bundle struct {
	Native     bool      `json:"native,omitempty"`
	PackageDir string    `json:"package_dir"`
	Version    int       `json:"version"`
	Packages   []Package `json:"packages"`
}
type lakeManifest struct {
	Version     string `json:"version"`
	LakeDir     string `json:"lakeDir"`
	PackagesDir string `json:"packagesDir"`
	Packages    []struct {
		Name     string `json:"name"`
		Type     string `json:"type"`
		Copy     bool   `json:"copy"`
		Dir      string `json:"dir"`
		SubDir   string `json:"subDir"`
		Config   string `json:"configFile"`
		Manifest string `json:"manifestFile"`
	} `json:"packages"`
}
type source struct {
	disk, prefix string
	copied       bool
}

func safePath(s string) bool {
	return !strings.Contains(s, ":") && sourcePath(s)
}

// Git snapshots may contain timestamps. Only layout and user patch paths forbid colons.
func sourcePath(s string) bool {
	return s != "" && s != "." && fs.ValidPath(s) && !strings.ContainsAny(s, "\\\x00\r\n\t")
}
func cleanDir(s string) bool {
	return safePath(s) && !excluded(s) && strings.IndexFunc(s, unicode.IsControl) < 0
}
func (b Bundle) root() string                 { return path.Join("workspace", b.PackageDir) }
func (b Bundle) deps() string                 { return b.root() + "/.lake/packages/" }
func diskName(name string) string             { d, _, _ := lakePackageName(name); return d }
func (b Bundle) checkout(p Package) string    { return b.deps() + diskName(p.Name) }
func (b Bundle) packageRoot(p Package) string { return path.Join(b.checkout(p), p.SubDir) }

func excluded(name string) bool {
	for p := range strings.SplitSeq(name, "/") {
		if p == ".git" || p == ".lake" || p == ".lake-cuenca-attempt" {
			return true
		}
	}
	return false
}

func readLimited(filename string) ([]byte, error) {
	f, err := os.Open(filename)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxMetadata+1))
	if len(b) > maxMetadata {
		return nil, fmt.Errorf("metadata too large: %s", filename)
	}
	return b, err
}

func discover(base string) (Bundle, []source, error) {
	b := Bundle{PackageDir: ".", Version: 1, Packages: []Package{}}
	data, err := readLimited(filepath.Join(base, "lake-manifest.json"))
	if err != nil {
		return b, nil, fmt.Errorf("read resolved lake-manifest.json (run lake update first): %w", err)
	}
	var m lakeManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return b, nil, err
	}
	if (m.Version != "1.1.0" && m.Version != "1.2.0" && m.Version != "1.3.0") || m.Packages == nil {
		return b, nil, fmt.Errorf("unsupported Lake manifest")
	}
	if m.LakeDir != "" && m.LakeDir != ".lake" {
		return b, nil, fmt.Errorf("custom lakeDir requires an artifact-root adapter")
	}
	if m.PackagesDir == "" {
		m.PackagesDir = ".lake/packages"
	}
	if !safePath(m.PackagesDir) {
		return b, nil, fmt.Errorf("invalid packagesDir")
	}
	sources := []source{{disk: base, prefix: "workspace"}}
	seen, directories := map[string]bool{}, map[string]bool{}
	for _, e := range m.Packages {
		directory, identity, err := lakePackageName(e.Name)
		if err != nil || !safePath(e.Name) || strings.Contains(e.Name, "/") || seen[identity] {
			return b, nil, fmt.Errorf("invalid/duplicate package name %q", e.Name)
		}
		seen[identity] = true
		copied := e.Type == "path" && e.Copy
		if e.Type == "git" || copied {
			if !safePath(directory) || strings.Contains(directory, "/") || directories[directory] {
				return b, nil, fmt.Errorf("unsafe/colliding dependency directory for %q", e.Name)
			}
			directories[directory] = true
		}
		location := e.Dir
		switch e.Type {
		case "git":
			if e.SubDir != "" && !safePath(e.SubDir) {
				return b, nil, fmt.Errorf("invalid package subDir")
			}
			location = filepath.Join(base, m.PackagesDir, directory, e.SubDir)
		case "path":
			if location == "" {
				return b, nil, fmt.Errorf("missing path dependency directory")
			}
			if !filepath.IsAbs(location) {
				location = filepath.Join(base, location)
			}
			if e.Copy {
				location = filepath.Join(base, m.PackagesDir, directory)
			}
		default:
			return b, nil, fmt.Errorf("unsupported dependency type %q", e.Type)
		}
		location, err = filepath.EvalSymlinks(location)
		if err != nil {
			return b, nil, fmt.Errorf("unresolved dependency %s: %w", e.Name, err)
		}
		if location == base {
			return b, nil, fmt.Errorf("dependency %s is the root package", e.Name)
		}
		if e.Config == "" {
			e.Config = "lakefile.lean"
		}
		if e.Config == "lakefile.lean" {
			if _, err := os.Stat(filepath.Join(location, e.Config)); errors.Is(err, fs.ErrNotExist) {
				e.Config = "lakefile.toml"
			}
		}
		if e.Manifest == "" {
			e.Manifest = "lake-manifest.json"
		}
		if !safePath(e.Config) || !safePath(e.Manifest) {
			return b, nil, fmt.Errorf("invalid dependency metadata path")
		}
		if st, err := os.Stat(filepath.Join(location, e.Config)); err != nil || !st.Mode().IsRegular() {
			return b, nil, fmt.Errorf("dependency %s has no config %s", e.Name, e.Config)
		}
		b.Packages = append(b.Packages, Package{Name: e.Name, Config: e.Config, Manifest: e.Manifest})
		sources = append(sources, source{disk: location, prefix: "workspace/.lake/packages/" + directory, copied: copied})
	}
	sort.Slice(b.Packages, func(i, j int) bool { return b.Packages[i].Name < b.Packages[j].Name })
	sort.Slice(sources, func(i, j int) bool { return sources[i].prefix < sources[j].prefix })
	return b, sources, nil
}

func git(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := gitCommand(ctx, dir, args...)
	var buf bytes.Buffer
	cmd.Stdout = &limitWriter{w: &buf, remaining: 32 << 20, ctx: ctx}
	err := cmd.Run()
	return buf.Bytes(), err
}

func gitCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "-C", dir}, args...)...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0")
	return cmd
}

// Git selects tracked and non-ignored untracked files. Plain directories select
// every file. Neither mode copies generated Lake state or follows directory links.
func names(ctx context.Context, src source, sources []source) ([]string, error) {
	var names []string
	top, gitErr := git(ctx, src.disk, "rev-parse", "--show-toplevel")
	gitRoot := strings.TrimSpace(string(top))
	if gitErr == nil {
		gitRoot, gitErr = filepath.EvalSymlinks(gitRoot)
	}
	// An explicit resolved copy remains an input even when its parent ignores
	// .lake. Apply ignore rules only from the copy's own repository in that case.
	if gitErr == nil && (!src.copied || gitRoot == src.disk) {
		err := gitRecords(ctx, src.disk, []string{"ls-files", "--cached", "--others", "--exclude-standard", "-z", "--", "."}, func(n string) error {
			names = append(names, n)
			return nil
		})
		if err != nil {
			return nil, err
		}
	} else {
		err := filepath.WalkDir(src.disk, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(src.disk, p)
			if err != nil {
				return err
			}
			if rel == "." {
				return nil
			}
			if excluded(filepath.ToSlash(rel)) {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if !d.IsDir() {
				names = append(names, filepath.ToSlash(rel))
			}
			if len(names) > MaxEntries {
				return fmt.Errorf("too many source entries")
			}
			return ctx.Err()
		})
		if err != nil {
			return nil, err
		}
	}
	filtered := names[:0]
	seen := map[string]bool{}
	for _, n := range names {
		if excluded(n) || seen[n] {
			continue
		}
		if !sourcePath(n) {
			return nil, fmt.Errorf("invalid source path %q", n)
		}
		full := filepath.Join(src.disk, filepath.FromSlash(n))
		nested := false
		for _, other := range sources {
			if other.disk != src.disk && strings.HasPrefix(other.disk, src.disk+string(filepath.Separator)) && (full == other.disk || strings.HasPrefix(full, other.disk+string(filepath.Separator))) {
				nested = true
				break
			}
		}
		if nested {
			continue
		}
		st, err := os.Lstat(full)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		} // A tracked deletion is part of the snapshot.
		if err != nil {
			return nil, err
		}
		if st.IsDir() {
			return nil, fmt.Errorf("unsupported Git submodule/directory entry %s", full)
		}
		seen[n] = true
		filtered = append(filtered, n)
	}
	if len(filtered) > MaxEntries {
		return nil, fmt.Errorf("too many source entries")
	}
	sort.Strings(filtered)
	return filtered, nil
}

type limitWriter struct {
	w         io.Writer
	remaining int64
	ctx       context.Context
}

func (w *limitWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	if int64(len(p)) > w.remaining {
		return 0, fmt.Errorf("source bundle exceeds size limit")
	}
	n, err := w.w.Write(p)
	w.remaining -= int64(n)
	return n, err
}

func sameFile(a, b fs.FileInfo) bool {
	return os.SameFile(a, b) && a.Mode() == b.Mode() && a.Size() == b.Size() && a.ModTime() == b.ModTime()
}
func safeLink(name, target string) bool {
	if target == "" || path.IsAbs(target) || strings.ContainsAny(target, "\\:\x00\r\n\t") {
		return false
	}
	resolved := path.Clean(path.Join(path.Dir(name), target))
	return resolved == "." || safePath(resolved)
}

func validBundle(b Bundle) error {
	if (b.PackageDir != "." && !cleanDir(b.PackageDir)) || b.Version != 1 || b.Packages == nil {
		return fmt.Errorf("unsupported source bundle")
	}
	seen := map[string]bool{}
	for _, p := range b.Packages {
		d, key, err := lakePackageName(p.Name)
		if err != nil || !cleanDir(d) || strings.Contains(d, "/") || seen["name:"+key] || seen["dir:"+d] || !cleanDir(p.Config) || !cleanDir(p.Manifest) || (p.SubDir != "" && !cleanDir(p.SubDir)) {
			return fmt.Errorf("invalid package metadata")
		}
		seen["name:"+key], seen["dir:"+d] = true, true
	}
	return nil
}

// packagePath splits a source at the checkout boundary. Recipe.validate checks membership.
func packagePath(name string, b Bundle) (prefix, rel string, ok bool) {
	if !sourcePath(name) {
		return "", "", false
	}
	if tail, dep := strings.CutPrefix(name, b.deps()); dep {
		dir, rel, found := strings.Cut(tail, "/")
		return b.deps() + dir, rel, found && sourcePath(rel) && !excluded(rel)
	}
	prefix = "workspace/"
	if !strings.HasPrefix(name, prefix) {
		return "", "", false
	}
	rel = strings.TrimPrefix(name, prefix)
	return "workspace", rel, sourcePath(rel) && !excluded(rel)
}

// captureUsing makes two complete captures with pass and accepts only
// identical archives. It spools to disk, never publishes a partially captured
// file, and does not overwrite an existing archive. The output must be outside
// the selected sources.
func captureUsing(ctx context.Context, sourceDir, output string, between func(), pass func(context.Context, string, io.Writer) error) (string, error) {
	base, err := filepath.Abs(sourceDir)
	if err != nil {
		return "", err
	}
	base, err = filepath.EvalSymlinks(base)
	if err != nil {
		return "", err
	}
	_, sources, err := discover(base)
	if err != nil {
		return "", err
	}
	return captureSources(ctx, base, sources, output, between, pass)
}

// captureSources takes an explicit layout so a pinned checkout can retain
// the entire repository when its manifest is in a subdirectory.
func captureSources(ctx context.Context, base string, sources []source, output string, between func(), pass func(context.Context, string, io.Writer) error) (string, error) {
	parent, err := filepath.EvalSymlinks(filepath.Dir(output))
	if err != nil {
		return "", err
	}
	parent, err = filepath.Abs(parent)
	if err != nil {
		return "", err
	}
	for _, s := range sources {
		if parent == s.disk || strings.HasPrefix(parent, s.disk+string(filepath.Separator)) {
			return "", fmt.Errorf("bundle output must be outside sources")
		}
	}
	f, err := os.CreateTemp(parent, ".dist-capture-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	first := sha256.New()
	if err := pass(ctx, base, io.MultiWriter(f, first)); err != nil {
		return "", err
	}
	if between != nil {
		between()
	}
	second := sha256.New()
	if err := pass(ctx, base, second); err != nil {
		return "", err
	}
	if !bytes.Equal(first.Sum(nil), second.Sum(nil)) {
		return "", ErrChanged
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if err := os.Link(f.Name(), output); err != nil {
		return "", err
	}
	return hex.EncodeToString(first.Sum(nil)), nil
}

func gitRecords(ctx context.Context, dir string, args []string, visit func(string) error) error {
	cmd := gitCommand(ctx, dir, args...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	input := bufio.NewReaderSize(out, 1<<20)
	budget := maxRecipeMetadata
	for n := 0; ; n++ {
		data, err := input.ReadSlice(0)
		if err == io.EOF && len(data) == 0 {
			return cmd.Wait()
		}
		budget -= len(data)
		if err != nil || n >= MaxEntries || budget < 0 {
			return fmt.Errorf("invalid or excessive Git listing")
		}
		if err := visit(string(data[:len(data)-1])); err != nil {
			return err
		}
	}
}
