package prep

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
)

// A pinned source is the exact content of one requested commit of a
// configured repository plus the dependency commits that its committed
// lake-manifest.json locks. CapturePinned produces it inside the preparation
// sandbox; VerifyPinned checks it outside, in the trusted host service.
//
// The check outside the sandbox does not trust the sandbox, its Git mirror or
// its log. The sandbox writes the raw Git commit and tree objects of every
// base next to the recipe (PinnedEvidence). VerifyPinned hashes each object
// it reads, so the requested commit ID fixes the root tree and the manifest
// blob, the manifest fixes every dependency commit, and every tree fixes its
// paths with their blob IDs, executable bits and symlink targets. The recipe
// must list exactly those entries and carry no overlay content.
//
// The source is each commit without its excluded paths (.git, .lake,
// .lake-cuenca-attempt and everything below them): Git, Lake and build
// state, which capture and materialization never take from a commit. The
// requested commit must not track a top-level .lake; see pinnedTree.
//
// Mirror boundary. VerifyPinned hashes no file content. MaterializeRecipe
// later copies each blob by ID from a mirror and checks the size and SHA-256
// that the recipe states, but those values come from the sandbox too. Git does
// not check an object's hash when it reads the object, so the blob IDs bind
// the content only because the materializing mirror holds objects that the
// trusted host fetched itself. The sandbox's capture mirror (PinnedCapture.
// Mirrors) MUST therefore be a separate directory from every mirror that a
// head or worker materializes from, and the capture sandbox MUST NOT mount
// those mirrors. Never materialize from a directory that the sandbox could
// write. Do not add a Git-ID hash pass to materialization instead: keeping
// the mirrors apart is the boundary, and it keeps file bytes hashed once.
//
// Refusals. An error that wraps ErrUnpinned means that the requested commit
// is not a pinned source; capturing it again fails again. Any other error
// (fetch, Git process, disk, cancellation) may pass on another try. Callers
// decide with errors.Is, never with the error text.

// PinnedArchive and PinnedEvidence are the output files of CapturePinned.
const (
	PinnedArchive  = "source.tar"
	PinnedEvidence = "pinned.json"
)

const (
	// MaxPinnedDependencies bounds the manifest packages of a pinned source.
	MaxPinnedDependencies = 256
	// maxPinnedEvidence bounds the Git objects of one pinned source.
	maxPinnedEvidence = 128 << 20
	// maxPinnedArchive bounds a recipe archive without overlay content.
	maxPinnedArchive   = maxRecipeMetadata + 1<<20
	pinnedRoot         = "workspace"
	MaxPinnedArchive   = maxPinnedArchive
	MaxEncodedEvidence = maxPinnedEvidence * 2
)

// ErrUnpinned marks a refusal that the request or the requested commit
// causes: it is not a pinned source under the fixed source policy (request
// form, toolchain, manifest, dependency form, submodules, a top-level .lake,
// symlinks that leave their package, sizes and tree work, Git attributes that
// change checkout bytes), or the capture output does not match the commit.
// Capturing the same commit again fails again. Other errors (fetches, Git
// processes, disk, cancellation) can pass on another try.
var ErrUnpinned = errors.New("not a pinned source")

// unpinned marks err as caused by the requested commit.
func unpinned(err error) error {
	if err == nil || errors.Is(err, ErrUnpinned) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrUnpinned, err)
}

// PinnedSource is one preparation request after project policy resolved it:
// the configured repository, the requested commit and the project toolchain
// (the exact content of lean-toolchain, without surrounding white space).
type PinnedSource struct {
	PackageDir string `json:"package_dir"`
	Repository string `json:"repository"`
	Commit     string `json:"commit"`
	Toolchain  string `json:"toolchain"`
}

// PinnedDependency is one locked package of the root manifest.
type PinnedDependency struct {
	SubDir string `json:"subDir,omitempty"`
	Name   string `json:"name"`
	URL    string `json:"url"`
	Commit string `json:"commit"`
}

// VerifiedSource is the identity of a pinned source that VerifyPinned
// accepted. SHA256 and Bytes identify the recipe archive, which is the source
// object that the controller and the head use.
type VerifiedSource struct {
	FixedToolchain bool               `json:"fixed_toolchain,omitempty"`
	SHA256         string             `json:"sha256"`
	Bytes          int64              `json:"bytes"`
	Repository     string             `json:"repository"`
	Commit         string             `json:"commit"`
	Toolchain      string             `json:"toolchain"`
	Dependencies   []PinnedDependency `json:"dependencies"`
	Files          int                `json:"files"`
}

// pinnedEvidence is the content of PinnedEvidence: raw Git objects by ID.
type pinnedEvidence struct {
	Version int               `json:"version"`
	Objects map[string][]byte `json:"objects"`
}

var (
	pinnedToolchain = regexp.MustCompile(`^[\x21-\x7e]{1,256}$`)
)

// PublicRepositoryURL returns the normalized form of a public HTTPS
// repository URL without credentials, query or fragment. It is the only
// repository form that pinned sources accept, for the root and every
// dependency.
func PublicRepositoryURL(s string) (string, error) {
	for _, c := range s {
		if c < 0x21 || c > 0x7e || c == '\\' {
			return "", fmt.Errorf("repositories must be public HTTPS URLs")
		}
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Path == "" || u.Path == "/" {
		return "", fmt.Errorf("repositories must be public HTTPS URLs")
	}
	return repositoryURL(s)
}

func (s PinnedSource) normalized() (PinnedSource, error) {
	repository, err := PublicRepositoryURL(s.Repository)
	if err != nil {
		return s, err
	}
	if !sha1ObjectID(s.Commit) {
		return s, fmt.Errorf("commit must be a full lowercase Git commit SHA")
	}
	if s.Toolchain != "" && !pinnedToolchain.MatchString(s.Toolchain) {
		return s, fmt.Errorf("invalid toolchain")
	}
	if s.PackageDir == "" {
		s.PackageDir = "."
	}
	if s.PackageDir != "." && !cleanDir(s.PackageDir) {
		return s, fmt.Errorf("invalid package directory")
	}
	s.Repository = repository
	return s, nil
}

// pinnedManifest applies the fixed dependency policy to the bytes of the
// root lake-manifest.json: a supported version, the standard Lake
// directories, and only Git packages with a full commit, a public HTTPS URL,
// an optional subdirectory and a unique Lake name.
func pinnedManifest(data []byte) ([]PinnedDependency, map[string]Package, error) {
	var m struct {
		Version     string  `json:"version"`
		LakeDir     *string `json:"lakeDir"`
		PackagesDir *string `json:"packagesDir"`
		Packages    []struct {
			Name     string  `json:"name"`
			Type     string  `json:"type"`
			URL      string  `json:"url"`
			Rev      string  `json:"rev"`
			SubDir   *string `json:"subDir"`
			Config   string  `json:"configFile"`
			Manifest string  `json:"manifestFile"`
		} `json:"packages"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, nil, fmt.Errorf("invalid lake-manifest.json: %w", err)
	}
	if (m.Version != "1.1.0" && m.Version != "1.2.0" && m.Version != "1.3.0") || m.Packages == nil {
		return nil, nil, fmt.Errorf("unsupported Lake manifest")
	}
	if (m.LakeDir != nil && *m.LakeDir != "" && *m.LakeDir != ".lake") || (m.PackagesDir != nil && *m.PackagesDir != "" && *m.PackagesDir != ".lake/packages") {
		return nil, nil, fmt.Errorf("pinned sources must use the standard Lake directories")
	}
	if len(m.Packages) > MaxPinnedDependencies {
		return nil, nil, fmt.Errorf("too many dependencies")
	}
	deps := []PinnedDependency{}
	packages := map[string]Package{}
	seen := map[string]bool{}
	for _, p := range m.Packages {
		directory, key, err := lakePackageName(p.Name)
		if err != nil || !cleanDir(directory) || strings.Contains(directory, "/") || seen["dir:"+directory] || seen["name:"+key] {
			return nil, nil, fmt.Errorf("invalid or duplicate dependency name %q", p.Name)
		}
		seen["dir:"+directory], seen["name:"+key] = true, true
		sub := ""
		if p.SubDir != nil {
			sub = *p.SubDir
		}
		if p.Type != "git" || !sha1ObjectID(p.Rev) || (p.SubDir != nil && !cleanDir(sub)) {
			return nil, nil, fmt.Errorf("dependency %s must be a locked Git package with a safe optional subdirectory", p.Name)
		}
		u, err := PublicRepositoryURL(p.URL)
		if err != nil {
			return nil, nil, fmt.Errorf("dependency %s: %w", p.Name, err)
		}
		if p.Manifest == "" {
			p.Manifest = "lake-manifest.json"
		}
		if (p.Config != "" && !cleanDir(p.Config)) || !cleanDir(p.Manifest) {
			return nil, nil, fmt.Errorf("invalid dependency metadata path")
		}
		deps = append(deps, PinnedDependency{SubDir: sub, Name: p.Name, URL: u, Commit: p.Rev})
		packages[p.Name] = Package{SubDir: sub, Name: p.Name, Config: p.Config, Manifest: p.Manifest}
	}
	return deps, packages, nil
}

// pinnedToolchainFile checks the committed lean-toolchain against the request.
func pinnedToolchainFile(data []byte, want string) error {
	if !pinnedToolchain.MatchString(strings.TrimSpace(string(data))) {
		return fmt.Errorf("invalid lean-toolchain")
	}
	if want != "" && strings.TrimSpace(string(data)) != want {
		return fmt.Errorf("the commit's lean-toolchain differs from the project toolchain %s", want)
	}
	return nil
}

// regularBlob returns the blob ID of a regular file entry of a tree.
func regularBlob(tree map[string]gitEntry, name string) (string, error) {
	e, ok := tree[name]
	if !ok || (e.mode != gitRegular && e.mode != gitExecutable) {
		return "", fmt.Errorf("the commit must contain a regular %s", name)
	}
	return e.oid, nil
}

// pinnedConfig applies discover's rule to a dependency tree: the manifest's
// configFile, where lakefile.lean (or none) falls back to lakefile.toml when
// the tree lacks lakefile.lean. The tree must contain the file.
func pinnedConfig(tree map[string]gitEntry, sub, config string) (string, error) {
	if config == "" || config == "lakefile.lean" {
		config = "lakefile.lean"
		if _, ok := tree[path.Join(sub, config)]; !ok {
			config = "lakefile.toml"
		}
	}
	if _, ok := tree[path.Join(sub, config)]; !ok {
		return "", fmt.Errorf("the commit has no Lake configuration %s", config)
	}
	return config, nil
}

// pinnedDependencies reads the tree of every locked dependency from
// hash-checked objects into trees, under its recipe base prefix, and resolves
// each package's configuration file in packages.
func pinnedDependencies(layout Bundle, objects map[string][]byte, deps []PinnedDependency, packages map[string]Package, trees map[string]map[string]gitEntry, work *pinnedWork) error {
	for _, d := range deps {
		tree, err := pinnedTree(objects, d.Commit, false, work)
		if err != nil {
			return fmt.Errorf("dependency %s: %w", d.Name, err)
		}
		p := packages[d.Name]
		if p.Config, err = pinnedConfig(tree, p.SubDir, p.Config); err != nil {
			return fmt.Errorf("dependency %s: %w", d.Name, err)
		}
		packages[d.Name] = p
		trees[layout.checkout(p)] = tree
	}
	return nil
}

// VerifyPinnedOutput opens the PinnedArchive and PinnedEvidence files in dir
// as bounded regular files, without following links, and verifies them. A
// missing or non-regular output file is not a source refusal. An oversized
// one is: capture bounds the evidence itself, so only overlay content, that
// is checkout bytes that differ from their blobs, makes a file too large.
func VerifyPinnedOutput(dir string, want PinnedSource) (VerifiedSource, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return VerifiedSource{}, err
	}
	defer root.Close()
	archive, err := openRegular(root, PinnedArchive, maxPinnedArchive)
	if err != nil {
		return VerifiedSource{}, err
	}
	defer archive.Close()
	evidence, err := openRegular(root, PinnedEvidence, maxPinnedEvidence*2)
	if err != nil {
		return VerifiedSource{}, err
	}
	defer evidence.Close()
	return VerifyPinned(archive, evidence, want)
}

func openRegular(root *os.Root, name string, limit int64) (*os.File, error) {
	before, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, fmt.Errorf("%s must be a regular file", name)
	}
	if before.Size() > limit {
		return nil, fmt.Errorf("%w: %s exceeds its limit", ErrUnpinned, name)
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	after, err := f.Stat()
	if err != nil || !os.SameFile(before, after) {
		f.Close()
		return nil, fmt.Errorf("%s changed while it was opened", name)
	}
	return f, nil
}

// VerifyPinned checks a recipe archive and its Git evidence against a
// pinned request. It reads at most the bounded archive and evidence and runs
// no Git and no project code. On success the archive is exactly the requested
// commit and its locked dependencies; see the comment at the top of this file.
// Every refusal wraps ErrUnpinned; only an error of a reader does not.
func VerifyPinned(archive, evidence io.Reader, want PinnedSource) (VerifiedSource, error) {
	h := sha256.New()
	source := &io.LimitedReader{R: archive, N: MaxPinnedArchive + 1}
	proof := &io.LimitedReader{R: evidence, N: MaxEncodedEvidence + 1}
	v, err := verifyPinned(io.TeeReader(source, h), proof, want)
	if err != nil {
		return VerifiedSource{}, unpinned(err)
	}
	if source.N == 0 || proof.N == 0 {
		return VerifiedSource{}, unpinned(fmt.Errorf("oversized pinned source or evidence"))
	}
	v.Bytes = MaxPinnedArchive + 1 - source.N
	v.SHA256 = hex.EncodeToString(h.Sum(nil))
	return v, nil
}

func verifyPinned(archive, evidence io.Reader, want PinnedSource) (VerifiedSource, error) {
	var v VerifiedSource
	want, err := want.normalized()
	if err != nil {
		return v, err
	}
	r, err := readPinnedRecipe(archive)
	if err != nil {
		return v, err
	}
	var e pinnedEvidence
	if buildcontext.Decode(evidence, &e) != nil || e.Version != 1 || e.Objects == nil {
		return v, fmt.Errorf("invalid pinned source evidence")
	}
	left := maxPinnedEvidence
	for id, obj := range e.Objects {
		left -= len(obj)
		if left < 0 || len(obj) > maxGitObject || !sha1ObjectID(id) {
			return v, fmt.Errorf("invalid or excessive pinned evidence")
		}
	}
	if !r.Bundle.Native || r.Bundle.PackageDir != want.PackageDir {
		return v, fmt.Errorf("wrong Lake package directory")
	}
	work := pinnedWork{packageDir: want.PackageDir}
	root, err := pinnedTree(e.Objects, want.Commit, true, &work)
	if err != nil {
		return v, err
	}
	toolchain, err := regularBlob(root, path.Join(want.PackageDir, "lean-toolchain"))
	if err != nil {
		return v, err
	}
	body, err := verifiedObject(e.Objects, toolchain, "blob")
	if err != nil {
		return v, err
	}
	if err := pinnedToolchainFile(body, want.Toolchain); err != nil {
		return v, err
	}
	selectedToolchain := strings.TrimSpace(string(body))
	manifest, err := regularBlob(root, path.Join(want.PackageDir, "lake-manifest.json"))
	if err != nil {
		return v, err
	}
	if body, err = verifiedObject(e.Objects, manifest, "blob"); err != nil {
		return v, err
	}
	if _, err := pinnedConfig(root, want.PackageDir, ""); err != nil {
		return v, err
	}
	var route struct {
		FixedToolchain bool `json:"fixedToolchain"`
	}
	if err := json.Unmarshal(body, &route); err != nil {
		return v, err
	}
	deps, packages, err := pinnedManifest(body)
	if err != nil {
		return v, err
	}

	trees := map[string]map[string]gitEntry{pinnedRoot: root}
	if err := pinnedDependencies(r.Bundle, e.Objects, deps, packages, trees, &work); err != nil {
		return v, err
	}

	// The bases are exactly the requested commit and the locked packages.
	expected := map[string]PinnedDependency{pinnedRoot: {URL: want.Repository, Commit: want.Commit}}
	for _, d := range deps {
		expected[r.Bundle.checkout(packages[d.Name])] = d
	}
	if len(r.Bases) != len(expected) {
		return v, fmt.Errorf("recipe bases differ from the locked inputs")
	}
	for _, base := range r.Bases {
		d, ok := expected[base.Prefix]
		if !ok || base.URL != d.URL || base.Commit != d.Commit || base.Subdir != "" {
			return v, fmt.Errorf("recipe base %s differs from the locked inputs", base.Prefix)
		}
	}

	// Lake reads each dependency through the bundle's package entries.
	if len(r.Bundle.Packages) != len(packages) {
		return v, fmt.Errorf("recipe packages differ from the manifest")
	}
	for _, p := range r.Bundle.Packages {
		if expect, ok := packages[p.Name]; !ok || p != expect {
			return v, fmt.Errorf("recipe package %s differs from the manifest", p.Name)
		}
	}

	// Every path of every pinned tree, and nothing else, with its blob, its
	// executable bit or its symlink target.
	listed := map[string]map[string]RecipeFile{}
	for _, f := range r.Files {
		prefix, rel, _ := packagePath(f.Path, r.Bundle)
		if listed[prefix] == nil {
			listed[prefix] = map[string]RecipeFile{}
		}
		listed[prefix][rel] = f
	}
	for prefix, tree := range trees {
		if err := samePinnedFiles(prefix, tree, listed[prefix]); err != nil {
			return v, err
		}
	}

	v = VerifiedSource{FixedToolchain: route.FixedToolchain, Repository: want.Repository, Commit: want.Commit, Toolchain: selectedToolchain, Dependencies: deps, Files: len(r.Files)}
	sort.Slice(v.Dependencies, func(i, j int) bool { return v.Dependencies[i].Name < v.Dependencies[j].Name })
	return v, nil
}

// pinnedRecipe decodes a recipe archive that holds only recipe.json.
func pinnedRecipe(data []byte) (Recipe, error) {
	return readPinnedRecipe(bytes.NewReader(data))
}
func readPinnedRecipe(input io.Reader) (Recipe, error) {
	var r Recipe
	tr := tar.NewReader(input)
	meta, err := tr.Next()
	if err != nil || meta.Name != recipeFile || meta.Typeflag != tar.TypeReg || meta.Size < 0 || meta.Size > maxRecipeMetadata {
		return r, fmt.Errorf("missing or oversized recipe metadata")
	}
	if err := buildcontext.Decode(tr, &r); err != nil {
		return r, err
	}
	if err := r.validate(); err != nil {
		return r, err
	}
	if _, err := tr.Next(); !errors.Is(err, io.EOF) {
		return r, fmt.Errorf("pinned recipe carries file content")
	}
	var buf [4096]byte
	for {
		n, err := input.Read(buf[:])
		for _, x := range buf[:n] {
			if x != 0 {
				return r, fmt.Errorf("trailing recipe data")
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return r, err
		}
	}

	return r, nil
}

// samePinnedFiles compares one base's recipe entries with its pinned tree.
func samePinnedFiles(prefix string, tree map[string]gitEntry, files map[string]RecipeFile) error {
	for rel, e := range tree {
		f, ok := files[rel]
		name := prefix + "/" + rel
		if !ok {
			return fmt.Errorf("recipe omits pinned source %s", name)
		}
		switch e.mode {
		case gitSymlink:
			if f.Link == "" || gitObjectID("blob", []byte(f.Link)) != e.oid {
				return fmt.Errorf("recipe symlink %s differs from the pinned commit", name)
			}
		default:
			mode := uint32(0644)
			if e.mode == gitExecutable {
				mode = 0755
			}
			if f.Link != "" || f.GitBlob != e.oid {
				return fmt.Errorf("recipe source %s differs from the pinned commit", name)
			}
			if f.Mode != mode {
				return fmt.Errorf("recipe mode of %s differs from the pinned commit", name)
			}
		}
	}
	if len(files) != len(tree) {
		extra := []string{}
		for rel := range files {
			if _, ok := tree[rel]; !ok {
				extra = append(extra, rel)
			}
		}
		sort.Strings(extra)
		return fmt.Errorf("recipe adds %s, which is not in the pinned commit", filepath.ToSlash(prefix+"/"+extra[0]))
	}
	return nil
}
