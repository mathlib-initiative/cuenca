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
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/klauspost/compress/zstd"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
)

// A patch is a local change of a project against a base commit of its
// repository: the root package files that it adds or replaces, with their
// bytes, and the files that it deletes. Paths are relative to the project
// root. A patch cannot change the lock or directly edit a dependency. It can
// select another toolchain or change the inputs to offline preparation.
//
// The patch object is a zstd stream of a tar archive. Its first entry is
// patch.json (Patch); then file/<i> holds the bytes of Files[i], in order.
// Files and Deleted are sorted by path, so a patch has one encoding.
//
// DerivePatched applies a patch to the verified pinned source of its base
// commit. The result is a git-recipe-v2 archive: the base recipe whose
// changed files carry overlay content. MaterializeRecipe reads it as any
// other recipe.

// PatchVersion is the format version of patch.json.
const PatchVersion = 1

// The bounds of a patch.
const (
	// MaxPatchBytes bounds the compressed patch object.
	MaxPatchBytes = 8 << 20
	// MaxPatchFileBytes bounds the sum of the file sizes.
	MaxPatchFileBytes = 32 << 20
	// MaxPatchEntries bounds the changed and deleted files together.
	MaxPatchEntries  = 2000
	maxPatchMetadata = 1 << 20
	patchMetadata    = "patch.json"
)

// ErrPatch marks a refusal that the patch causes: its form, its bounds, or
// a change that does not apply to its base. Another try fails again.
var ErrPatch = errors.New("invalid patch")

// Patch is the content of patch.json.
type Patch struct {
	Version int `json:"version"`
	// Base is the full commit of the project repository that the patch
	// changes.
	Base    string      `json:"base"`
	Files   []PatchFile `json:"files"`
	Deleted []string    `json:"deleted"`
}

// PatchFile is one added or replaced regular file.
type PatchFile struct {
	Path   string `json:"path"`
	Mode   uint32 `json:"mode"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

func patchError(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrPatch, fmt.Sprintf(format, a...))
}

// PatchPath reports whether a patch may name path: a clean relative path
// outside Git, Lake and build state, and not the files that the pinned
// source fixes (lake-manifest.json).
func PatchPath(p string) bool {
	return safePath(p) && !excluded(p) && p != "lake-manifest.json"
}

// Validate checks the form and the bounds of a patch.
func (p Patch) Validate() error {
	if p.Version != PatchVersion {
		return patchError("unknown version")
	}
	if len(p.Base) != 40 || !objectID(p.Base) {
		return patchError("base must be a full lowercase Git commit SHA")
	}
	if p.Files == nil || p.Deleted == nil {
		return patchError("files and deleted must be lists")
	}
	if len(p.Files)+len(p.Deleted) > MaxPatchEntries {
		return patchError("more than %d entries", MaxPatchEntries)
	}
	if len(p.Files)+len(p.Deleted) == 0 {
		return patchError("the patch changes nothing")
	}
	var total int64
	for i, f := range p.Files {
		switch {
		case !PatchPath(f.Path):
			return patchError("path %q is not allowed", f.Path)
		case i > 0 && p.Files[i-1].Path >= f.Path:
			return patchError("files are not sorted and unique")
		case f.Mode != 0644 && f.Mode != 0755:
			return patchError("mode of %s must be 0644 or 0755", f.Path)
		case f.Size < 0 || f.Size > MaxPatchFileBytes-total:
			return patchError("files exceed %d bytes", MaxPatchFileBytes)
		case !buildcontext.DigestValid(f.SHA256):
			return patchError("invalid digest of %s", f.Path)
		}
		total += f.Size
	}
	for i, d := range p.Deleted {
		switch {
		case !PatchPath(d):
			return patchError("path %q is not allowed", d)
		case i > 0 && p.Deleted[i-1] >= d:
			return patchError("deleted paths are not sorted and unique")
		}
		if _, found := slices.BinarySearchFunc(p.Files, d, func(f PatchFile, d string) int { return strings.Compare(f.Path, d) }); found {
			return patchError("%s is both changed and deleted", d)
		}
	}
	return nil
}

// WritePatch writes a patch object. open returns the bytes of one file; the
// bytes must have the size and the digest that the patch states.
func WritePatch(w io.Writer, p Patch, open func(PatchFile) (io.ReadCloser, error)) error {
	if err := p.Validate(); err != nil {
		return err
	}
	meta, err := json.Marshal(p)
	if err != nil || len(meta) > maxPatchMetadata {
		return patchError("patch metadata exceeds its limit")
	}
	zw, err := zstd.NewWriter(w, zstd.WithEncoderConcurrency(1))
	if err != nil {
		return err
	}
	tw := tar.NewWriter(zw)
	if err := tw.WriteHeader(&tar.Header{Name: patchMetadata, Mode: 0600, Typeflag: tar.TypeReg, Size: int64(len(meta))}); err != nil {
		return err
	}
	if _, err := tw.Write(meta); err != nil {
		return err
	}
	for i, f := range p.Files {
		if err := tw.WriteHeader(&tar.Header{Name: "file/" + strconv.Itoa(i), Mode: 0600, Typeflag: tar.TypeReg, Size: f.Size}); err != nil {
			return err
		}
		r, err := open(f)
		if err != nil {
			return err
		}
		h := sha256.New()
		n, err := io.Copy(io.MultiWriter(tw, h), io.LimitReader(r, f.Size+1))
		r.Close()
		if err != nil {
			return err
		}
		if n != f.Size || hex.EncodeToString(h.Sum(nil)) != f.SHA256 {
			return fmt.Errorf("%s changed while the patch was written", f.Path)
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return zw.Close()
}

// ReadPatch reads and checks a patch object of at most MaxPatchBytes. visit,
// when not nil, receives each file with its bytes, in order; ReadPatch
// checks the size and the digest of the bytes after visit returns. Every
// refusal of the content wraps ErrPatch.
func ReadPatch(r io.Reader, visit func(PatchFile, io.Reader) error) (Patch, error) {
	var p Patch
	compressed, err := io.ReadAll(io.LimitReader(r, MaxPatchBytes+1))
	if err != nil {
		return p, err
	}
	if len(compressed) > MaxPatchBytes {
		return p, patchError("the patch exceeds %d bytes", MaxPatchBytes)
	}
	zr, err := zstd.NewReader(bytes.NewReader(compressed), zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(MaxPatchFileBytes+maxPatchMetadata+1<<20))
	if err != nil {
		return p, err
	}
	defer zr.Close()
	// The tar headers and padding add at most a few blocks per entry.
	limit := int64(MaxPatchFileBytes + maxPatchMetadata + (MaxPatchEntries+4)*1024)
	tr := tar.NewReader(io.LimitReader(zr, limit))
	header, err := tr.Next()
	if err != nil || header.Name != patchMetadata || header.Typeflag != tar.TypeReg || header.Size < 0 || header.Size > maxPatchMetadata {
		return p, patchError("missing or oversized patch metadata")
	}
	if err := buildcontext.Decode(tr, &p); err != nil {
		return p, patchError("patch metadata: %v", err)
	}
	if err := p.Validate(); err != nil {
		return p, err
	}
	for i, f := range p.Files {
		header, err := tr.Next()
		if err != nil || header.Name != "file/"+strconv.Itoa(i) || header.Typeflag != tar.TypeReg || header.Size != f.Size {
			return p, patchError("missing or invalid content of %s", f.Path)
		}
		h := sha256.New()
		body := io.TeeReader(tr, h)
		if visit != nil {
			if err := visit(f, body); err != nil {
				return p, err
			}
		}
		if _, err := io.Copy(io.Discard, body); err != nil {
			return p, patchError("content of %s: %v", f.Path, err)
		}
		if hex.EncodeToString(h.Sum(nil)) != f.SHA256 {
			return p, patchError("content of %s differs from its digest", f.Path)
		}
	}
	if _, err := tr.Next(); err != io.EOF {
		return p, patchError("unexpected patch entry")
	}
	return p, nil
}

// DerivePatched applies a patch object to a pinned recipe archive (a verified
// source without overlay content) and returns the patched recipe archive and
// the replacement toolchain pin, or an empty pin when unchanged. The same
// base and patch give the same bytes. Every refusal of the patch wraps
// ErrPatch.
func DerivePatched(base []byte, patch io.Reader) ([]byte, string, error) {
	var out bytes.Buffer
	pin, err := WritePatched(bytes.NewReader(base), patch, &out)
	if err != nil {
		return nil, "", err
	}
	return out.Bytes(), pin, nil
}

// WritePatched emits the new archive directly to host staging. Only the
// bounded patch payload and the recipe metadata need to fit in memory.
func WritePatched(base, patch io.Reader, out io.Writer) (string, error) {
	r, err := readPinnedRecipe(io.LimitReader(base, MaxPinnedArchive+1))
	if err != nil {
		return "", fmt.Errorf("base source: %w", err)
	}
	content := map[string][]byte{}
	p, err := ReadPatch(patch, func(f PatchFile, body io.Reader) error {
		b, err := io.ReadAll(body)
		content[pinnedRoot+"/"+f.Path] = b
		return err
	})
	if err != nil {
		return "", err
	}
	lock := path.Join(r.Bundle.PackageDir, "lake-manifest.json")
	if _, changed := content[pinnedRoot+"/"+lock]; changed || slices.Contains(p.Deleted, lock) {
		return "", patchError("cannot change lake-manifest.json")
	}
	if slices.Contains(p.Deleted, path.Join(r.Bundle.PackageDir, "lean-toolchain")) {
		return "", patchError("the patch removes lean-toolchain")
	}
	selected := ""
	if data, changed := content[r.Bundle.root()+"/lean-toolchain"]; changed {
		selected = strings.TrimSpace(string(data))
		if !pinnedToolchain.MatchString(selected) {
			return "", patchError("invalid lean-toolchain")
		}
	}
	for _, b := range r.Bases {
		if b.Prefix == pinnedRoot && b.Commit != p.Base {
			return "", patchError("the base commit %s is not the source's commit", p.Base)
		}
	}
	before := pathSet(r.Files)
	index := map[string]int{}
	for i, f := range r.Files {
		index[f.Path] = i
	}
	gone := map[string]bool{}
	for _, d := range p.Deleted {
		name := pinnedRoot + "/" + d
		if _, ok := index[name]; !ok {
			return "", patchError("%s is not in the base commit", d)
		}
		gone[name] = true
	}
	files := make([]RecipeFile, 0, len(r.Files)+len(p.Files))
	for _, f := range r.Files {
		if !gone[f.Path] {
			files = append(files, f)
		}
	}
	index = map[string]int{}
	for i, f := range files {
		index[f.Path] = i
	}
	for _, f := range p.Files {
		e := RecipeFile{Path: pinnedRoot + "/" + f.Path, Mode: f.Mode, Size: f.Size, SHA256: f.SHA256}
		if i, ok := index[e.Path]; ok {
			files[i] = e
		} else {
			files = append(files, e)
		}
	}
	after := pathSet(files)
	// A link that resolved in the base must still resolve: materialization
	// would refuse it later, inside the build.
	for _, f := range files {
		if f.Link == "" {
			continue
		}
		target := path.Clean(path.Join(path.Dir(f.Path), f.Link))
		if before.has(target) && !after.has(target) {
			return "", patchError("the patch removes %s, the target of the link %s", strings.TrimPrefix(target, pinnedRoot+"/"), strings.TrimPrefix(f.Path, pinnedRoot+"/"))
		}
	}
	if !after.has(r.Bundle.root()+"/lakefile.lean") && !after.has(r.Bundle.root()+"/lakefile.toml") {
		return "", patchError("the patch removes the root Lake configuration")
	}
	r.Files = files
	if err := r.validate(); err != nil {
		return "", patchError("patched source: %v", err)
	}
	meta, err := json.Marshal(r)
	if err != nil || len(meta) > maxRecipeMetadata {
		return "", patchError("patched recipe metadata exceeds its limit")
	}
	tw := tar.NewWriter(out)
	if err := tw.WriteHeader(&tar.Header{Name: recipeFile, Mode: 0600, Typeflag: tar.TypeReg, Size: int64(len(meta))}); err != nil {
		return "", err
	}
	if _, err := tw.Write(meta); err != nil {
		return "", err
	}
	for i, f := range r.Files {
		if f.Link != "" || f.GitBlob != "" {
			continue
		}
		if err := tw.WriteHeader(&tar.Header{Name: "overlay/" + strconv.Itoa(i), Mode: 0600, Typeflag: tar.TypeReg, Size: f.Size}); err != nil {
			return "", err
		}
		if _, err := tw.Write(content[f.Path]); err != nil {
			return "", err
		}
	}
	if err := tw.Close(); err != nil {
		return "", err
	}
	return selected, nil
}

// sortedPaths answers whether a path is a file or a directory of a recipe.
type sortedPaths []string

func pathSet(files []RecipeFile) sortedPaths {
	s := make(sortedPaths, 0, len(files))
	for _, f := range files {
		s = append(s, f.Path)
	}
	slices.Sort(s)
	return s
}

func (s sortedPaths) has(name string) bool {
	if _, found := slices.BinarySearch(s, name); found {
		return true
	}
	// "a/b" sorts after "a-b" and "a.b", so the directory is searched with
	// its separator.
	i, _ := slices.BinarySearch(s, name+"/")
	return i < len(s) && strings.HasPrefix(s[i], name+"/")
}
