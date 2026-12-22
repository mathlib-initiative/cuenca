package prep

import (
	"archive/tar"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
)

const RecipeFormat = "git-recipe-v2"
const recipeFile = "recipe.json"
const maxRecipeMetadata = 256 << 20

// Recipe fixes both the Git bases and the complete selected source tree. Files
// absent from Files are deletions; new or changed contents travel in the archive.
// Plain packages have no Git base and carry all their contents as overlays.
type Recipe struct {
	Version int          `json:"version"`
	Bundle  Bundle       `json:"bundle"`
	Bases   []Repository `json:"bases"`
	Files   []RecipeFile `json:"files"`
}

type Repository struct {
	Prefix string `json:"prefix"`
	URL    string `json:"url,omitempty"`
	Commit string `json:"commit,omitempty"`
	Subdir string `json:"subdir,omitempty"`
}

type RecipeFile struct {
	Path    string `json:"path"`
	Mode    uint32 `json:"mode"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256,omitempty"`
	Link    string `json:"link,omitempty"`
	GitBlob string `json:"git_blob,omitempty"`
}

type treeBlob struct{ mode, oid string }

func objectID(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && (len(b) == 20 || len(b) == 32) && strings.ToLower(s) == s
}

func repositoryURL(s string) (string, error) {
	// Convert Git's usual scp notation into an explicit SSH URL.
	if !strings.Contains(s, "://") && strings.Contains(s, "@") {
		if i := strings.Index(s, ":"); i > 0 {
			s = "ssh://" + s[:i] + "/" + s[i+1:]
		}
	}
	u, err := url.Parse(s)
	if err != nil || strings.ContainsAny(s, "\x00\r\n\t") {
		return "", fmt.Errorf("invalid repository URL")
	}
	switch u.Scheme {
	case "https", "ssh":
		if u.Host == "" || u.Path == "" || u.RawQuery != "" || u.Fragment != "" {
			return "", fmt.Errorf("repository URL requires a host and path")
		}
		if u.User != nil {
			if _, password := u.User.Password(); password || u.Scheme == "https" {
				return "", fmt.Errorf("repository credentials must stay outside the recipe")
			}
		}
	case "file":
		if u.Host != "" || !filepath.IsAbs(u.Path) || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return "", fmt.Errorf("file repository URL requires an absolute local path")
		}
	default:
		return "", fmt.Errorf("repository URL must use https, ssh or file")
	}
	return u.String(), nil
}

func repository(ctx context.Context, src source) (Repository, string, map[string]treeBlob, error) {
	r := Repository{Prefix: src.prefix}
	top, err := git(ctx, src.disk, "rev-parse", "--show-toplevel")
	if err != nil {
		return r, "", nil, nil
	}
	root, err := filepath.EvalSymlinks(strings.TrimSpace(string(top)))
	if err != nil {
		return r, "", nil, err
	}
	if src.copied && root != src.disk {
		return r, "", nil, nil
	}
	commit, err := git(ctx, root, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return r, "", nil, nil // A new project need not have its first commit.
	}
	origin, err := git(ctx, root, "config", "--get", "remote.origin.url")
	if err != nil {
		return r, "", nil, nil // Explicit full-content fallback for a local-only repository.
	}
	r.URL, err = repositoryURL(strings.TrimSpace(string(origin)))
	if err != nil {
		return r, "", nil, err
	}
	r.Commit = strings.TrimSpace(string(commit))
	if !objectID(r.Commit) {
		return r, "", nil, fmt.Errorf("invalid repository commit")
	}
	rel, err := filepath.Rel(root, src.disk)
	if err != nil || (rel != "." && !safePath(filepath.ToSlash(rel))) {
		return r, "", nil, fmt.Errorf("package is outside its repository")
	}
	if rel != "." {
		r.Subdir = filepath.ToSlash(rel)
	}
	tree, err := repositoryTree(ctx, root, r)
	return r, root, tree, err
}

func repositoryTree(ctx context.Context, root string, r Repository) (map[string]treeBlob, error) {
	args := []string{"ls-tree", "-r", "-z", "--full-tree", r.Commit}
	if r.Subdir != "" {
		args = append(args, "--", r.Subdir+"/")
	}
	tree := map[string]treeBlob{}
	err := gitRecords(ctx, root, args, func(entry string) error {
		header, name, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(header)
		if !ok || len(fields) != 3 || !objectID(fields[2]) {
			return fmt.Errorf("invalid Git tree entry")
		}
		if r.Subdir != "" {
			if !strings.HasPrefix(name, r.Subdir+"/") {
				return fmt.Errorf("tree entry is outside the package subdirectory")
			}
			name = strings.TrimPrefix(name, r.Subdir+"/")
		}
		if fields[1] == "blob" {
			tree[name] = treeBlob{fields[0], fields[2]}
		}
		return nil
	})
	return tree, err
}

// CaptureRecipe selects the sources of every package (see names) and captures
// them twice (see captureUsing). Only changed regular-file bytes enter the
// archive; modes and links enter the manifest. Git filters and archive
// attributes cannot alter inputs.
func CaptureRecipe(ctx context.Context, sourceDir, output string) (string, error) {
	return captureUsing(ctx, sourceDir, output, nil, captureRecipePass)
}

func captureRecipePass(ctx context.Context, base string, out io.Writer) error {
	b, sources, err := discover(base)
	if err != nil {
		return err
	}
	return writeCapture(ctx, b, sources, out)
}
func writeCapture(ctx context.Context, b Bundle, sources []source, out io.Writer) error {
	r := Recipe{Version: 2, Bundle: b, Bases: []Repository{}, Files: []RecipeFile{}}
	spool, err := os.CreateTemp("", ".dist-overlay-*")
	if err != nil {
		return err
	}
	defer os.Remove(spool.Name())
	defer spool.Close()
	offsets := map[int]int64{}
	var total, offset int64
	for _, src := range sources {
		repo, _, tree, err := repository(ctx, src)
		if err != nil {
			return err
		}
		r.Bases = append(r.Bases, repo)
		selected, err := names(ctx, src, sources)
		if err != nil {
			return err
		}
		root, err := os.OpenRoot(src.disk)
		if err != nil {
			return err
		}
		err = func() error {
			defer root.Close()
			for _, name := range selected {
				if len(r.Files) >= MaxEntries {
					return fmt.Errorf("too many source entries")
				}
				st, err := root.Lstat(name)
				if err != nil {
					return ErrChanged
				}
				f := RecipeFile{Path: path.Join(src.prefix, name), Mode: uint32(st.Mode().Perm())}
				switch {
				case st.Mode()&os.ModeSymlink != 0:
					if b.Native && toolLink(name) {
						continue
					}
					f.Link, err = root.Readlink(name)
					if err != nil || !safeLink(name, f.Link) {
						return fmt.Errorf("invalid source link %s", name)
					}
				case st.Mode().IsRegular():
					f.Size = st.Size()
					total += f.Size
					if f.Size < 0 || total > MaxArchive {
						return fmt.Errorf("expanded sources exceed the size limit")
					}
					file, err := root.Open(name)
					if err != nil {
						return err
					}
					opened, err := file.Stat()
					if err != nil || !sameFile(st, opened) {
						file.Close()
						return ErrChanged
					}
					h := sha256.New()
					var object hash.Hash = sha1.New()
					if len(repo.Commit) == 64 {
						object = sha256.New()
					}
					_, _ = fmt.Fprintf(object, "blob %d\x00", f.Size)
					// Spool one file until its Git identity is known. Unchanged bytes
					// are discarded immediately instead of retained.
					n, copyErr := io.Copy(&limitWriter{w: io.MultiWriter(h, object, spool), remaining: MaxArchive, ctx: ctx}, file)
					after, statErr := file.Stat()
					file.Close()
					if copyErr != nil {
						return copyErr
					}
					if statErr != nil || n != f.Size || !sameFile(st, after) {
						return ErrChanged
					}
					f.SHA256 = hex.EncodeToString(h.Sum(nil))
					blob := tree[name]
					if (blob.mode == "100644" || blob.mode == "100755") && hex.EncodeToString(object.Sum(nil)) == blob.oid {
						f.GitBlob = blob.oid
						if err := spool.Truncate(offset); err != nil {
							return err
						}
						if _, err := spool.Seek(offset, io.SeekStart); err != nil {
							return err
						}
					} else {
						offsets[len(r.Files)] = offset
						offset += n
					}
				default:
					return fmt.Errorf("unsupported source file %s", name)
				}
				after, err := root.Lstat(name)
				if err != nil || !sameFile(st, after) {
					return ErrChanged
				}
				r.Files = append(r.Files, f)
			}
			return nil
		}()
		if err != nil {
			return err
		}
	}
	meta, err := json.Marshal(r)
	if err != nil || len(meta) > maxRecipeMetadata {
		return fmt.Errorf("recipe metadata exceeds its limit")
	}
	tw := tar.NewWriter(&limitWriter{w: out, remaining: MaxArchive, ctx: ctx})
	if err := tw.WriteHeader(&tar.Header{Name: recipeFile, Mode: 0600, Typeflag: tar.TypeReg, Size: int64(len(meta))}); err != nil {
		return err
	}
	if _, err := tw.Write(meta); err != nil {
		return err
	}
	for i, f := range r.Files {
		if f.Link != "" || f.GitBlob != "" {
			continue
		}
		if err := tw.WriteHeader(&tar.Header{Name: "overlay/" + strconv.Itoa(i), Mode: 0600, Typeflag: tar.TypeReg, Size: f.Size}); err != nil {
			return err
		}
		if _, err := io.Copy(tw, io.NewSectionReader(spool, offsets[i], f.Size)); err != nil {
			return err
		}
	}
	return tw.Close()
}

func (r Recipe) validate() error {
	if r.Version != 2 || validBundle(r.Bundle) != nil || len(r.Bases) != len(r.Bundle.Packages)+1 || len(r.Files) > MaxEntries {
		return fmt.Errorf("invalid recipe metadata")
	}
	declared := map[string]bool{pinnedRoot: true}
	for _, p := range r.Bundle.Packages {
		declared[r.Bundle.checkout(p)] = true
	}
	bases := map[string]Repository{}
	for _, base := range r.Bases {
		prefix, _, ok := packagePath(base.Prefix+"/source", r.Bundle)
		if !ok || !declared[prefix] || prefix != base.Prefix {
			return fmt.Errorf("invalid recipe package prefix")
		}
		if _, exists := bases[base.Prefix]; exists {
			return fmt.Errorf("duplicate recipe base")
		}
		if r.Bundle.Native {
			if _, err := PublicRepositoryURL(base.URL); err != nil || base.Subdir != "" || !sha1ObjectID(base.Commit) {
				return fmt.Errorf("invalid native Git base")
			}
		}
		if base.URL != "" {
			if _, err := repositoryURL(base.URL); err != nil || !objectID(base.Commit) || (base.Subdir != "" && (!safePath(base.Subdir) || excluded(base.Subdir))) {
				return fmt.Errorf("invalid recipe repository")
			}
		} else if base.Commit != "" || base.Subdir != "" {
			return fmt.Errorf("recipe base has no repository URL")
		}
		bases[base.Prefix] = base
	}
	seen := map[string]bool{}
	var total int64
	for _, f := range r.Files {
		prefix, rel, ok := packagePath(f.Path, r.Bundle)
		if !ok || seen[f.Path] || f.Mode&^0777 != 0 || f.Size < 0 || f.Size > MaxArchive-total {
			return fmt.Errorf("invalid recipe source entry %q", f.Path)
		}
		base, ok := bases[prefix]
		if !ok {
			return fmt.Errorf("source has no recipe base")
		}
		if f.Link != "" {
			if !safeLink(rel, f.Link) || f.Size != 0 || f.SHA256 != "" || f.GitBlob != "" {
				return fmt.Errorf("invalid recipe source link")
			}
		} else if !buildcontext.DigestValid(f.SHA256) || (f.GitBlob != "" && (!objectID(f.GitBlob) || base.URL == "")) {
			return fmt.Errorf("invalid recipe content identity")
		}
		total += f.Size
		seen[f.Path] = true
	}
	// Requiring a file below every native package root also proves that
	// none of its ancestors is a symlink (checked below).
	if r.Bundle.Native {
		for _, pkg := range r.Bundle.Packages {
			if !seen[path.Join(r.Bundle.packageRoot(pkg), pkg.Config)] {
				return fmt.Errorf("missing configuration for native package %s", pkg.Name)
			}
		}
		if !seen[r.Bundle.root()+"/lake-manifest.json"] || !seen[r.Bundle.root()+"/lean-toolchain"] {
			return fmt.Errorf("missing native root inputs")
		}
	}
	for name := range seen {
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if seen[parent] {
				return fmt.Errorf("source entry is an ancestor of another entry")
			}
		}
	}
	return nil
}
